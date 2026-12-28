package direct

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	m.Run()
}

func names(all []netip.AddrPort) func() []string {
	return func() []string {
		var s []string
		for _, a := range all {
			s = append(s, a.String())
		}
		return s
	}
}

// begin has a host at home behind these routers.
func begin(t testing.TB, w *world, four, six_ string, serve http.Handler, kinds ...kind) (*Host, *side) {
	home := w.add(four, six_)
	h, err := newHost(home, serve, names(lookups))
	if err != nil {
		t.Fatal(err)
	}
	if len(kinds) > 0 {
		h.kinds = kinds
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.Run(ctx); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	return h, home
}

// browser is a visitor as standard WebRTC makes it.
type browser struct {
	pc  *webrtc.PeerConnection
	c   io.ReadWriteCloser
	raw interface {
		ReadDataChannel([]byte) (int, bool, error)
		WriteDataChannel([]byte, bool) (int, error)
	}
	mu   sync.Mutex
	next uint32
	all  map[uint32]*got
}

type got struct {
	status int
	head   map[string]string
	body   bytes.Buffer
	err    error
	done   chan struct{}
	each   func(int)
}

func visit(h *Host, from *side, wait time.Duration) (*browser, error) {
	return visitIn(h, func(e *webrtc.SettingEngine) { e.SetNet(pionNet{s: from}) }, wait, "stun:"+lookups[0].String(), "stun:"+lookups[1].String())
}

func visitIn(h *Host, place func(*webrtc.SettingEngine), wait time.Duration, ask ...string) (*browser, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait+2*time.Second)
	defer cancel()
	return come(ctx, h, place, random(12), Usual, ask...)
}

// visitMany does what page/direct.js does when nothing else helps.
func visitMany(h *Host, from *side) (*browser, error) {
	id := random(12)
	for round := range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		came := make(chan *browser)
		var all sync.WaitGroup
		for i := range 24 {
			all.Go(func() {
				b, err := come(ctx, h, func(e *webrtc.SettingEngine) { e.SetNet(pionNet{s: from}) }, fmt.Sprintf("%s-%d", id, 24*round+i), Opens, "stun:"+lookups[0].String(), "stun:"+lookups[1].String())
				if err != nil {
					return
				}
				select {
				case came <- b:
				case <-ctx.Done():
					b.close()
				}
			})
		}
		go func() { all.Wait(); close(came) }()
		b := <-came
		cancel()
		if b != nil {
			return b, nil
		}
	}
	return nil, errors.New("no way was found")
}

func come(ctx context.Context, h *Host, place func(*webrtc.SettingEngine), id string, part Part, ask ...string) (*browser, error) {
	var e webrtc.SettingEngine
	place(&e)
	e.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	e.LoggerFactory = quietly
	e.DetachDataChannels()
	var servers []webrtc.ICEServer
	if len(ask) > 0 {
		servers = append(servers, webrtc.ICEServer{URLs: ask})
	}
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(e)).NewPeerConnection(webrtc.Configuration{ICEServers: servers})
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			pc.Close()
		}
	}()
	yes, zero := true, uint16(0)
	ch, err := pc.CreateDataChannel("piccolo", &webrtc.DataChannelInit{Negotiated: &yes, ID: &zero})
	if err != nil {
		return nil, err
	}
	open := make(chan struct{})
	ch.OnOpen(func() { close(open) })
	o, err := pc.CreateOffer(nil)
	if err != nil {
		return nil, err
	}
	all := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(o); err != nil {
		return nil, err
	}
	select {
	case <-all:
	case <-time.After(time.Second):
	}
	time.Sleep(25 * time.Millisecond) // through the relay
	a, err := h.Offer(ctx, id, "visitor test", pc.LocalDescription().SDP, part)
	if err != nil {
		return nil, err
	}
	time.Sleep(25 * time.Millisecond)
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: a}); err != nil {
		return nil, err
	}
	select {
	case <-open:
	case <-ctx.Done():
		return nil, errors.New("no way was found")
	}
	raw, err := ch.Detach()
	if err != nil {
		return nil, err
	}
	b := &browser{pc: pc, c: raw, raw: raw, all: map[uint32]*got{}}
	go b.listen()
	ok = true
	return b, nil
}

func (b *browser) close() { b.pc.Close() }

func (b *browser) listen() {
	buf := make([]byte, 1<<20)
	for {
		n, text, err := b.raw.ReadDataChannel(buf)
		if err != nil {
			b.mu.Lock()
			for _, g := range b.all {
				g.err = err
				close(g.done)
			}
			b.all = nil
			b.mu.Unlock()
			return
		}
		b.mu.Lock()
		if text {
			var a answer
			json.Unmarshal(buf[:n], &a)
			if g := b.all[a.ID]; g != nil {
				if g.status, g.head = a.Status, a.Header; a.Broken {
					g.err = errBroken
					delete(b.all, a.ID)
					close(g.done)
				}
			}
		} else if n >= 4 {
			id := binary.BigEndian.Uint32(buf)
			if g := b.all[id&^lastBit]; g != nil {
				g.body.Write(buf[4:n])
				if g.each != nil {
					g.each(g.body.Len())
				}
				if id&lastBit != 0 {
					delete(b.all, id&^lastBit)
					close(g.done)
				}
			}
		}
		b.mu.Unlock()
	}
}

func (b *browser) send(q question) {
	j, _ := json.Marshal(q)
	b.raw.WriteDataChannel(j, true)
}

func (b *browser) begin(method, path string, body []byte, head map[string]string, each func(int)) (uint32, *got) {
	g := &got{done: make(chan struct{}), each: each}
	b.mu.Lock()
	b.next++
	id := b.next
	if b.all == nil {
		g.err = io.EOF
		close(g.done)
	} else {
		b.all[id] = g
	}
	b.mu.Unlock()
	b.send(question{ID: id, Method: method, Path: path, Header: head, Size: int64(len(body))})
	for len(body) > 0 {
		n := min(len(body), 60<<10)
		b.raw.WriteDataChannel(append(binary.BigEndian.AppendUint32(nil, id), body[:n]...), false)
		body = body[n:]
	}
	return id, g
}

func (b *browser) ask(method, path string, body []byte) *got {
	_, g := b.begin(method, path, body, nil, nil)
	select {
	case <-g.done:
	case <-time.After(20 * time.Second):
		g.err = errors.New("no answer")
	}
	return g
}

func (h *Host) usedBy() string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, v := range h.ids {
		if p := v.now.Load(); p != nil {
			return p.d.kind.String()
		}
	}
	return ""
}

var hello = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hello "+r.URL.Path) })

// meet has a visitor come to a host, and says through which door.
func meet(t testing.TB, home, visitor string, kinds ...kind) string {
	w := newWorld()
	h, _ := begin(t, w, home, "", hello, kinds...)
	time.Sleep(60 * time.Millisecond)
	b, err := visit(h, w.add(visitor, ""), 5*time.Second)
	if err != nil {
		return ""
	}
	defer b.close()
	if g := b.ask("GET", "x", nil); g.err != nil || g.body.String() != "hello /x" {
		t.Errorf("%s and %s: a wrong answer: %v %q", home, visitor, g.err, g.body.String())
	}
	return h.usedBy()
}

var homes = []struct{ is, name string }{
	{"H-", "one router, its own address"},
	{"HQ-A", "our test home: two routers and Airtel"},
	{"H-A", "one router and Airtel"},
	{"H-O", "one router, an open provider"},
	{"H-S", "one router, a strict provider"},
	{"H-C", "one router, a provider that changes ports"},
}

var visitors = []struct{ is, name string }{
	{"-", "open"}, {"H-", "router"}, {"Q-", "router (Q)"}, {"H-A", "router+Airtel"}, {"-A", "Airtel only"},
	{"H-S", "router+strict"}, {"-S", "strict only"}, {"-O", "open mobile"}, {"H-C", "router+changing"}, {"-C", "changing only"},
}

// TestEveryNetwork lets every kind of visitor come to every kind of home.
func TestEveryNetwork(t *testing.T) {
	want := map[string]string{ // what the plan promises
		"H-":   "yyyyyyyynn",
		"HQ-A": "yyynyyyynn",
		"H-A":  "yyynyyyynn",
		"H-O":  "yyyyyyyynn",
		"H-S":  "yyyyyyyynn",
		"H-C":  "ynnnynnynn",
	}
	type cell struct{ y, x int }
	got := map[cell]string{}
	var mu sync.Mutex
	var all sync.WaitGroup
	for y, h := range homes {
		for x, v := range visitors {
			all.Go(func() {
				s := meet(t, h.is, v.is)
				mu.Lock()
				got[cell{y, x}] = s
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
		for x, v := range visitors {
			s := got[cell{y, x}]
			line += fmt.Sprintf("%-16s", map[string]string{"": "no"}[s]+strings.TrimPrefix(strings.TrimSuffix(s, " door"), "the "))
			if want[h.is][x] == 'y' && s == "" {
				t.Errorf("%s, visitor behind %s: no way was found", h.name, v.name)
			}
		}
	}
	t.Log(line)
}

// TestUsualWay shows why there are three doors: standard WebRTC has only the
// first one, and from our test home it reaches nobody behind a router.
func TestUsualWay(t *testing.T) {
	var all sync.WaitGroup
	for _, v := range []struct {
		is   string
		want bool
	}{{"-", true}, {"H-", false}, {"Q-", false}, {"-A", true}, {"H-S", false}} {
		all.Go(func() {
			if s := meet(t, "HQ-A", v.is, first); (s != "") != v.want {
				t.Errorf("visitor behind %s: %q", v.is, s)
			}
		})
	}
	all.Wait()
}

func TestIPv6First(t *testing.T) {
	w := newWorld()
	h, _ := begin(t, w, "HQ-A", "F-", hello)
	time.Sleep(60 * time.Millisecond)
	var all sync.WaitGroup
	for _, four := range []string{"H-", "-A", "H-C", "C-C"} { // the last ones cannot come with IPv4
		from := w.add(four, "F-F")
		all.Go(func() {
			b, err := visit(h, from, 6*time.Second)
			if err != nil {
				t.Errorf("%s: %v", four, err)
				return
			}
			defer b.close()
			if g := b.ask("GET", "x", nil); g.err != nil {
				t.Errorf("%s: %v", four, g.err)
			}
		})
	}
	all.Wait()
	b, err := visit(h, w.add("H-", "F-F"), 6*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	for range 30 {
		if b.ask("GET", "x", nil); h.usedBy() == "IPv6" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("a visitor with both came through %s", h.usedBy())
}

// disk answers as the real one does: with files, parts of files, and uploads.
func disk(file []byte, stopped chan<- struct{}) http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /film", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "film.mp4", time.Time{}, bytes.NewReader(file))
	})
	m.HandleFunc("PUT /new", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%d %v %t", len(b), err, bytes.Equal(b, file[:len(b)]))
	})
	m.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Is", "slow")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		stopped <- struct{}{}
	})
	m.HandleFunc("GET /endless", func(w http.ResponseWriter, r *http.Request) {
		for {
			if _, err := w.Write(file[:1<<16]); err != nil {
				stopped <- struct{}{}
				return
			}
		}
	})
	m.HandleFunc("GET /breaks", func(w http.ResponseWriter, r *http.Request) {
		w.Write(file[:100])
		panic(http.ErrAbortHandler)
	})
	m.HandleFunc("GET /short", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "200")
		w.Write(file[:100])
	})
	m.HandleFunc("PUT /no", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) })
	return m
}

func TestTalk(t *testing.T) {
	file := make([]byte, 3<<20)
	for i := range file {
		file[i] = byte(rand.Uint32())
	}
	stopped := make(chan struct{}, 10)
	w := newWorld()
	w.delay, w.lost = 2*time.Millisecond, 0.005
	h, _ := begin(t, w, "HQ-A", "", disk(file, stopped))
	time.Sleep(60 * time.Millisecond)
	b, err := visit(h, w.add("H-", ""), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	var all sync.WaitGroup
	for i := range 6 {
		all.Go(func() {
			if g := b.ask("GET", "film", nil); g.err != nil || g.status != 200 || !bytes.Equal(g.body.Bytes(), file) {
				t.Errorf("film: %v, %d, %d bytes", g.err, g.status, g.body.Len())
			}
		})
		all.Go(func() {
			from := 1000 + i*400_000
			_, g := b.begin("GET", "film", nil, map[string]string{"range": fmt.Sprintf("bytes=%d-%d", from, from+99_999)}, nil)
			<-g.done
			if g.err != nil || g.status != 206 || !bytes.Equal(g.body.Bytes(), file[from:from+100_000]) || g.head["Content-Range"] != fmt.Sprintf("bytes %d-%d/%d", from, from+99_999, len(file)) {
				t.Errorf("part: %v, %d, %d bytes, %v", g.err, g.status, g.body.Len(), g.head)
			}
		})
		all.Go(func() {
			if g := b.ask("PUT", "new", file[:1<<20]); g.body.String() != fmt.Sprintf("%d <nil> true", 1<<20) {
				t.Errorf("new: %v, %d, %q", g.err, g.status, g.body.String())
			}
		})
		all.Go(func() {
			if g := b.ask("PUT", "no", file[:1<<20]); g.err != nil || g.status != 403 {
				t.Errorf("no: %v, %d", g.err, g.status)
			}
		})
	}
	all.Wait()
	for _, p := range []string{"breaks", "short"} {
		if g := b.ask("GET", p, nil); g.err != errBroken {
			t.Errorf("a broken answer looks whole: %v, %d bytes", g.err, g.body.Len())
		}
	}
	if g := b.ask("GET", "nothing", nil); g.status != 404 {
		t.Errorf("nothing: %d", g.status)
	}
	for _, p := range []string{"slow", "endless"} {
		id, _ := b.begin("GET", p, nil, nil, nil)
		time.Sleep(100 * time.Millisecond)
		b.send(question{ID: id, Stop: true})
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s goes on although nobody listens", p)
		}
	}
	// Whoever leaves is gone at once.
	b.begin("GET", "slow", nil, nil, nil)
	time.Sleep(100 * time.Millisecond)
	b.close()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the visitor is gone, and we go on")
	}
	for i := 0; ; i++ {
		h.mu.RLock()
		n := len(h.ids) + len(h.names) + len(h.ways)
		h.mu.RUnlock()
		if n == 0 {
			return
		} else if i > 50 {
			t.Fatalf("%d things are left of a visitor who is gone", n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestBadLine has a visitor on a mobile network that loses packets. The film
// needs 2.5 Mbit/s.
func TestBadLine(t *testing.T) {
	w := newWorld()
	w.delay = 30 * time.Millisecond
	piece := make([]byte, 1<<16)
	h, _ := begin(t, w, "HQ-A", "", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for t := time.Now(); time.Since(t) < 5*time.Second; {
			if _, err := w.Write(piece); err != nil {
				return
			}
		}
	}))
	time.Sleep(150 * time.Millisecond)
	b, err := visit(h, w.add("H-", ""), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	w.mu.Lock()
	w.lost, w.rate, w.queue = 0.01, 20e6/8, 100*time.Millisecond
	w.mu.Unlock()
	since := time.Now()
	g := b.ask("GET", "x", nil)
	if speed := float64(g.body.Len()) * 8 / 1e6 / time.Since(since).Seconds(); g.err != nil || speed < 4 {
		t.Errorf("%.1f Mbit/s, %v", speed, g.err)
	} else {
		t.Logf("%.1f Mbit/s", speed)
	}
}

func TestStrangers(t *testing.T) {
	w := newWorld()
	h, _ := begin(t, w, "HQ-A", "", hello)
	for _, s := range []string{"", "v=0", "a=ice-ufrag:abcd\r\na=ice-pwd:0123456789012345678901\r\na=fingerprint:sha-256 AB", strings.Repeat("a", 1<<16)} {
		if _, err := h.Offer(context.Background(), "x", "", s, Usual); err != errOffer {
			t.Errorf("%.40q is taken: %v", s, err)
		}
	}
	for v, want := range map[string]bool{
		"1 1 udp 1 203.0.113.5 5000 typ srflx raddr 0.0.0.0 rport 0": true,
		"1 1 UDP 1 2401:4900::5 5000 typ host":                       true,
		"1 1 udp 1 b9a3.local 5000 typ host":                         false,
		"1 1 tcp 1 203.0.113.5 9 typ host tcptype active":            false,
		"1 2 udp 1 203.0.113.5 5000 typ host":                        false,
		"1 1 udp 1 224.0.0.1 5000 typ host":                          false,
		"1 1 udp 1 127.0.0.1 5000 typ host":                          false,
		"1 1 udp 1 255.255.255.255 5000 typ host":                    false,
		"1 1 udp 1 fe80::1 5000 typ host":                            false,
		"1 1 udp 1 203.0.113.5 0 typ host":                           false,
		"1 1 udp 1":                                                  false,
	} {
		if _, ok := candidate(v); ok != want {
			t.Errorf("%s: %v", v, ok)
		}
	}
}
