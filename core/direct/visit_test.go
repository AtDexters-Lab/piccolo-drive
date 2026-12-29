package direct

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// through is the relay: it takes our app's words to the box and back.
func through(h *Host) Say {
	return func(ctx context.Context, id, offer string, part Part) (string, error) {
		time.Sleep(25 * time.Millisecond)
		defer time.Sleep(25 * time.Millisecond)
		return h.Offer(ctx, id, "", offer, part)
	}
}

// app has our app come to a host.
func app(h *Host, from *side) (*Straight, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	return reach(ctx, from, names(lookups)(), through(h), &vain{})
}

func get(l *Straight, path string) (string, error) {
	r, err := (&http.Client{Transport: l, Timeout: 20 * time.Second}).Get("https://box/" + path)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	return string(b), err
}

// TestPacked is about long lists: the box sends them compressed, as on a usual
// connection. Parts of a file come as they are.
func TestPacked(t *testing.T) {
	list := strings.Repeat("frame_00001.tif ", 20000)
	w := newWorld()
	h, _ := begin(t, w, "H-A", "", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "gzip" {
			io.WriteString(w, "as it is")
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		io.WriteString(z, list)
		z.Close()
	}))
	time.Sleep(60 * time.Millisecond)
	l, err := app(h, w.add("H-A", ""))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if s, err := get(l, "list"); err != nil || s != list {
		t.Errorf("%d letters instead of %d: %v", len(s), len(list), err)
	}
	for _, x := range []struct{ head, value, want string }{{"Range", "bytes=0-7", "as it is"}, {"Accept-Encoding", "gzip", "\x1f\x8b"}} {
		q, _ := http.NewRequest("GET", "https://box/list", nil)
		q.Header.Set(x.head, x.value)
		r, err := l.RoundTrip(q)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(r.Body); err != nil || !strings.HasPrefix(string(b), x.want) {
			t.Errorf("with %s: %.20q (%v)", x.head, b, err)
		}
		r.Body.Close()
	}
}

// TestAppEveryNetwork is TestEveryNetwork for our app, which also tries many
// ports, in both directions.
func TestAppEveryNetwork(t *testing.T) {
	visitors := append(visitors[:len(visitors):len(visitors)], struct{ is, name string }{"HQ-A", "like our test home"}, struct{ is, name string }{"H-P", "router+blocks"})
	type cell struct{ y, x int }
	got := map[cell]string{}
	var mu sync.Mutex
	var all sync.WaitGroup
	for y, home := range homes {
		for x, v := range visitors {
			all.Go(func() {
				w := newWorld()
				h, _ := begin(t, w, home.is, "", hello)
				time.Sleep(60 * time.Millisecond)
				said := "no"
				if l, err := app(h, w.add(v.is, "")); err == nil {
					defer l.Close()
					if s, err := get(l, "x?y=z"); err != nil || s != "hello /x" {
						t.Errorf("%s and %s: a wrong answer: %v %q", home.name, v.name, err, s)
					}
					said = fmt.Sprintf("%.1f %s", l.Took.Seconds(), strings.TrimSuffix(strings.TrimPrefix(h.usedBy(), "the "), " door"))
				} else if !(home.is == "H-C" && strings.ContainsAny(v.is, "CP")) {
					t.Errorf("%s, visitor behind %s: %v", home.name, v.name, err)
				}
				mu.Lock()
				got[cell{y, x}] = said
				mu.Unlock()
			})
		}
	}
	all.Wait()
	line := fmt.Sprintf("\n%-42s", "disk at home behind:")
	for _, v := range visitors {
		line += fmt.Sprintf("%-16s", v.name)
	}
	for y, h := range homes {
		line += fmt.Sprintf("\n%-42s", h.name)
		for x := range visitors {
			line += fmt.Sprintf("%-16s", got[cell{y, x}])
		}
	}
	t.Log(line)
}

// TestManyTries is for browsers on networks that the usual way does not bring
// to the box.
func TestManyTries(t *testing.T) {
	for _, home := range homes {
		for _, v := range []string{"HQ-A", "H-A", "H-C", "C", "H-P"} {
			t.Run(home.is+" "+v, func(t *testing.T) {
				t.Parallel()
				w := newWorld()
				h, _ := begin(t, w, home.is, "", hello)
				time.Sleep(60 * time.Millisecond)
				from := w.add(v, "")
				began := time.Now()
				b, err := visitMany(h, from)
				if home.is == "H-C" { // a browser cannot open many ports
					if err == nil {
						b.close()
						t.Log("by luck")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				defer b.close()
				if g := b.ask("GET", "x", nil); g.err != nil || g.body.String() != "hello /x" {
					t.Errorf("a wrong answer: %v %q", g.err, g.body.String())
				}
				t.Logf("after %.1f s through %s", time.Since(began).Seconds(), h.usedBy())
			})
		}
	}
}

// TestOneAfterAnother has colleagues behind the same company router come one by
// one, for longer than the routers at home remember what was opened for the
// first of them. All stay.
func TestOneAfterAnother(t *testing.T) {
	t.Parallel()
	w := newWorld()
	w.memory = 7 * time.Second
	h, _ := begin(t, w, "HQ-A", "", hello)
	h.mu.Lock()
	h.openTime = 4 * time.Second
	h.mu.Unlock()
	time.Sleep(60 * time.Millisecond)
	office := w.add("C", "")
	var all []*Straight
	for i := range 5 {
		l, err := app(h, office)
		if err != nil {
			t.Errorf("number %d: %v", i+1, err)
			continue
		}
		defer l.Close()
		all = append(all, l)
		h.tidy()
	}
	for i, l := range all {
		if s, err := get(l, "x"); err != nil || s != "hello /x" {
			t.Errorf("number %d at the end: %v %q", i+1, err, s)
		}
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	t.Logf("%d doors are open for %d colleagues", len(h.spares), len(all))
}

// TestForStrangers is about a link that everybody can have. The usual way is
// open, and neither end opens many ports.
func TestForStrangers(t *testing.T) {
	t.Parallel()
	w := newWorld()
	h, _ := begin(t, w, "HQ-A", "", hello)
	h.Strangers()
	time.Sleep(60 * time.Millisecond)
	var mu sync.Mutex
	asked := map[Part]int{}
	come := func(from string, wait time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		l, err := reach(ctx, w.add(from, ""), names(lookups)(), func(ctx context.Context, id, offer string, part Part) (string, error) {
			mu.Lock()
			asked[part]++
			mu.Unlock()
			return through(h)(ctx, id, offer, part)
		}, &vain{})
		if err == nil {
			l.Close()
		}
		return err
	}
	if err := come("H-", 10*time.Second); err != nil {
		t.Errorf("the usual way: %v", err)
	}
	if err := come("H-A", 6*time.Second); err == nil {
		t.Error("this network needs many ports")
	}
	mu.Lock()
	if asked[Usual] == 0 || asked[Opens] > 0 || asked[Tries] > 0 {
		t.Errorf("%v", asked)
	}
	mu.Unlock()

	e, err := newEnd(w.add("C", ""), names(lookups), first)
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	e.stand()
	e.find(context.Background())
	e.known(context.Background())
	offer := func(part Part) error {
		p := e.newPeer(random(12))
		_, err := h.Offer(context.Background(), p.id, "", p.words("0", p.mine()), part)
		return err
	}
	for _, part := range []Part{Opens, Tries} {
		if err := offer(part); err != errUsual {
			t.Errorf("%s: %v", part, err)
		}
	}
	in := 0
	for range 3 * mostStrangers {
		switch err := offer(Usual); err {
		case nil:
			in++
		case ErrFull:
		default:
			t.Fatal(err)
		}
	}
	if in == 0 || in > mostStrangers {
		t.Errorf("%d are trying at the same time", in)
	}
}
