package direct

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// relay is the usual way.
type relay struct{ away atomic.Bool }

func (u *relay) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
	}
	if u.away.Load() {
		return nil, errors.New("the relay is away")
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("usual")), Request: r}, nil
}

// keep has our app look for a straight line until the test is over.
func keep(t *testing.T, u *relay, say Say, from *side) *Line {
	l := NewLine(u, say)
	l.net = from
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.Keep(ctx, names(lookups)) }()
	t.Cleanup(func() { stop(); <-done })
	return l
}

func (l *Line) straightWithin(t *testing.T, most time.Duration) {
	t.Helper()
	for began := time.Now(); !l.Straight(); time.Sleep(10 * time.Millisecond) {
		if time.Since(began) > most {
			t.Fatalf("not straight within %v", most)
		}
	}
}

func (l *Line) asks(ctx context.Context, method string, body []byte) (string, error) {
	r, _ := http.NewRequestWithContext(ctx, method, "https://box/x", nil)
	if body != nil {
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	}
	a, err := l.RoundTrip(r)
	if err != nil {
		return "", err
	}
	defer a.Body.Close()
	b, err := io.ReadAll(a.Body)
	return string(b), err
}

// TestBreakWhileSending has the straight line die while it is full of what goes
// out. What is asked then does not wait behind that.
func TestBreakWhileSending(t *testing.T) {
	t.Parallel()
	w := newWorld()
	w.delay, w.rate, w.queue = 20*time.Millisecond, 20e6/8, 100*time.Millisecond
	h, _ := begin(t, w, "H-", "", http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		io.WriteString(rw, "straight")
	}))
	time.Sleep(60 * time.Millisecond)
	l := keep(t, &relay{}, through(h), w.add("H-", ""))
	l.straightWithin(t, 5*time.Second)
	ctx, stop := context.WithCancel(context.Background())
	var all sync.WaitGroup
	defer all.Wait()
	defer stop()
	for range 6 {
		all.Go(func() {
			for ctx.Err() == nil {
				if _, err := l.asks(ctx, "PUT", make([]byte, 1<<20)); err != nil {
					time.Sleep(400 * time.Millisecond)
				}
			}
		})
	}
	time.Sleep(1500 * time.Millisecond)
	if s, err := l.asks(ctx, "GET", nil); s != "straight" {
		t.Errorf("before the break: %q %v", s, err)
	}
	w.mu.Lock()
	w.lost = 1
	w.mu.Unlock()
	broke := time.Now()
	var asked sync.WaitGroup
	for _, after := range []time.Duration{0, 200 * time.Millisecond, 1500 * time.Millisecond, 2500 * time.Millisecond, 5 * time.Second} {
		for _, limit := range []time.Duration{0, time.Second} {
			asked.Go(func() {
				time.Sleep(time.Until(broke.Add(after)))
				ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
				if limit > 0 {
					cancel()
					ctx, cancel = context.WithTimeout(context.Background(), limit)
				}
				defer cancel()
				began := time.Now()
				s, err := l.asks(ctx, "GET", nil)
				took := time.Since(began).Round(10 * time.Millisecond)
				t.Logf("asked %v after the break, with a limit of %v: %q %v after %v", after, limit, s, err, took)
				if limit == 0 && (s != "usual" || took > 5*time.Second) || limit > 0 && took > limit+200*time.Millisecond {
					t.Error("that is wrong or too late")
				}
			})
		}
	}
	asked.Wait()
}

// TestLostQuestion has the relay lose what our app says about many ports. That
// does not count as a try. But where many ports do not help, it is not tried
// again and again.
func TestLostQuestion(t *testing.T) {
	for _, helps := range []bool{true, false} {
		t.Run(fmt.Sprintf("helps %v", helps), func(t *testing.T) {
			t.Parallel()
			w := newWorld()
			h, _ := begin(t, w, "H-S", "", hello)
			time.Sleep(60 * time.Millisecond)
			asked := atomic.Int32{}
			l := keep(t, &relay{}, func(ctx context.Context, id, offer string, part Part) (string, error) {
				if part == Opens {
					switch n := asked.Add(1); {
					case !helps:
						part = Usual
					case n == 1:
						return "", errors.New("the relay was away for a moment")
					}
				}
				return through(h)(ctx, id, offer, part)
			}, w.add("C", ""))
			if helps {
				l.straightWithin(t, 12*time.Second)
				return
			}
			time.Sleep(20 * time.Second)
			if n := asked.Load(); n != mostRounds || l.Straight() {
				t.Errorf("asked %d times for many ports, want %d", n, mostRounds)
			}
		})
	}
}

// TestBackWhileLooking has the box come back while our app is still looking
// for it in vain.
func TestBackWhileLooking(t *testing.T) {
	t.Parallel()
	w := newWorld()
	h, _ := begin(t, w, "H-", "", hello)
	u, looking := &relay{}, make(chan struct{}, 9)
	u.away.Store(true)
	n := 0
	l := keep(t, u, func(ctx context.Context, id, offer string, part Part) (string, error) {
		if n++; n <= 2 {
			looking <- struct{}{}
			time.Sleep(2 * time.Second)
			return "", errors.New("the box is away")
		}
		return through(h)(ctx, id, offer, part)
	}, w.add("H-", ""))
	l.asks(context.Background(), "GET", nil)
	<-looking
	<-looking
	time.Sleep(time.Second)
	u.away.Store(false)
	l.asks(context.Background(), "GET", nil)
	l.straightWithin(t, 5*time.Second)
}

// TestFull has an office full of browsers that try many ports in vain. There
// is still room for everybody else.
func TestFull(t *testing.T) {
	t.Parallel()
	w := newWorld()
	h, _ := begin(t, w, "H-S", "", hello)
	time.Sleep(60 * time.Millisecond)
	e, err := newEnd(w.add("C", ""), names(lookups), first)
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	e.stand()
	e.find(context.Background())
	e.known(context.Background())
	var all sync.WaitGroup
	in, full := atomic.Int32{}, atomic.Int32{}
	for i := range 500 {
		all.Go(func() {
			p := e.newPeer(fmt.Sprintf("%s-%d", random(12), i))
			switch _, err := h.Offer(context.Background(), p.id, "", p.words("0", p.mine()), Opens); {
			case err == nil:
				in.Add(1)
			case errors.Is(err, ErrFull):
				full.Add(1)
			default:
				t.Error(err)
			}
		})
	}
	all.Wait()
	t.Logf("%d are trying, %d were refused", in.Load(), full.Load())
	if full.Load() == 0 {
		t.Error("there is no limit")
	}
	if b, err := visit(h, w.add("H-", ""), 5*time.Second); err != nil {
		t.Errorf("a browser from elsewhere: %v", err)
	} else {
		b.close()
	}
	if l, err := app(h, w.add("H-", "")); err != nil {
		t.Errorf("our app from elsewhere: %v", err)
	} else {
		l.Close()
	}
}

// TestLateTries has our app ask the box to try many ports although it has
// found a way meanwhile.
func TestLateTries(t *testing.T) {
	t.Parallel()
	w := newWorld()
	h, home := begin(t, w, "H-C", "", hello)
	time.Sleep(60 * time.Millisecond)
	l, err := app(h, w.add("-", ""))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	socks := func() int { w.mu.Lock(); defer w.mu.Unlock(); return len(home.socks) }
	get(l, "x")
	was := socks()
	for range 2 {
		if _, err := through(h)(context.Background(), l.p.id, l.p.words("0", l.p.mine()), Tries); err != nil {
			t.Fatal(err)
		}
	}
	if is := socks(); is != was {
		t.Errorf("the box has %d doors now instead of %d", is, was)
	}
	if s, err := get(l, "x"); s != "hello /x" {
		t.Errorf("then: %q %v", s, err)
	}
}

// TestGoodbye has each end leave in good order. The other one knows at once.
func TestGoodbye(t *testing.T) {
	t.Parallel()
	for _, boxLeaves := range []bool{false, true} {
		w := newWorld()
		ended := make(chan struct{}, 1)
		h, err := newHost(w.add("H-", ""), http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/long" {
				<-r.Context().Done()
				ended <- struct{}{}
				return
			}
			hello(rw, r)
		}), names(lookups))
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { h.Run(ctx); close(done) }()
		time.Sleep(60 * time.Millisecond)
		l, err := app(h, w.add("H-", ""))
		if err != nil {
			t.Fatal(err)
		}
		get(l, "x")
		broke := make(chan error, 1)
		go func() { _, err := get(l, "long"); broke <- err }()
		time.Sleep(200 * time.Millisecond)
		began, over := time.Now(), time.After(time.Second)
		if boxLeaves {
			go stop()
			select {
			case <-l.Done():
				if err := <-broke; !errors.Is(err, ErrBroken) {
					t.Errorf("what was asked ended with %v", err)
				}
			case <-over:
				t.Error("our app has not noticed that the box has left")
			}
		} else {
			go l.Close()
			select {
			case <-ended:
				for h.mu.RLock(); len(h.ids) > 0; h.mu.RLock() {
					h.mu.RUnlock()
					time.Sleep(5 * time.Millisecond)
				}
				h.mu.RUnlock()
			case <-over:
				t.Error("the box has not noticed that our app has left")
			}
		}
		t.Logf("the box leaves %v: noticed after %v", boxLeaves, time.Since(began).Round(time.Millisecond))
		l.Close()
		stop()
		<-done
	}
}

func TestAtHome(t *testing.T) {
	ours := &door{kind: six, at: netip.MustParseAddr("2001:db8:1:2::5")}
	for to, want := range map[string]bool{
		"192.168.0.7": true, "10.1.2.3": true, "172.20.0.1": true, "203.0.113.7": false, "100.70.1.2": false,
		"2001:db8:1:2:aaaa::9": true, "2001:db8:1:3::9": false,
	} {
		x := &path{way: way{d: &door{kind: first}, to: netip.AddrPortFrom(netip.MustParseAddr(to), 5000)}}
		if x.to.Addr().Is6() {
			x.d = ours
		}
		p := &peer{home: true} // it has the same address in the internet, as many customers of one provider do
		ctx := context.WithValue(t.Context(), visitor{}, p)
		if AtHome(ctx) {
			t.Error("without a way")
		}
		if p.now.Store(x); AtHome(ctx) != want {
			t.Errorf("%s: %v", to, !want)
		}
	}
	if AtHome(t.Context()) {
		t.Error("nobody has come straight")
	}
}

// TestTakesOne has a browser try with many lines, of which several open. It
// says which one it takes, and the others end.
func TestTakesOne(t *testing.T) {
	t.Parallel()
	w := newWorld()
	h, _ := begin(t, w, "-", "", hello) // everybody gets in there
	time.Sleep(60 * time.Millisecond)
	from, id := w.add("H-", ""), random(12)
	line := func(n int) *browser {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		b, err := come(ctx, h, func(e *webrtc.SettingEngine) { e.SetNet(pionNet{s: from}) }, fmt.Sprintf("%s-%d", id, n), Opens, "stun:"+lookups[0].String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(b.close)
		return b
	}
	there := func() int { h.mu.RLock(); defer h.mu.RUnlock(); return len(h.ids) }
	good := func(b *browser) {
		t.Helper()
		if g := b.ask("GET", "x", nil); g.err != nil || g.body.String() != "hello /x" {
			t.Errorf("the line it has taken does not work: %v %q", g.err, g.body.String())
		}
	}
	line(0)
	b := line(1)
	line(2)
	if n := there(); n != 3 {
		t.Errorf("%d lines are open instead of 3", n)
	}
	b.send(question{Only: true})
	good(b)
	for end := time.Now().Add(2 * time.Second); there() > 1 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}
	if n := there(); n != 1 {
		t.Errorf("%d lines are left", n)
	}
	good(b)

	// It leaves without anybody hearing that, and comes again.
	w.mu.Lock()
	w.lost = 1
	w.mu.Unlock()
	b.close()
	w.mu.Lock()
	w.lost = 0
	w.mu.Unlock()
	began := time.Now()
	good(line(24))
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("in again after %v", took)
	}
}
