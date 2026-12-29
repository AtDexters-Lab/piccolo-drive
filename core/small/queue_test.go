package small

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/films"
	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/share"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
	"github.com/AtDexters-Lab/piccolo-drive/internal/slowline"
)

// play says what our program is to make of a film of these tests.
type play struct {
	Kind   string
	Len    float64 // seconds
	Sounds []string
	Slow   float64 // how many seconds it takes to make the small copy
	After  string  // it goes on only when this file is there
	Of     string  // tells one film from another
	Big    int     // how many megabytes the small copy has
}

// TestMain is also our program: the queue starts this test once more for that.
func TestMain(m *testing.M) {
	if os.Getenv("ACT_AS_FFMPEG") == "" {
		quiet, again, gone = 60*time.Millisecond, 200*time.Millisecond, 200*time.Millisecond
		share.Pace.Quiet, share.Pace.Empty = 25*time.Millisecond, 100*time.Millisecond
		os.Exit(m.Run())
	}
	b, _ := io.ReadAll(os.Stdin)
	if i := bytes.Index(b, []byte("mdat")); i >= 0 {
		b = b[i+4:]
	}
	var x play
	if json.NewDecoder(bytes.NewReader(b)).Decode(&x) != nil {
		fmt.Fprintln(os.Stderr, "[in#0 @ 0x55d0] Error opening input: Invalid data found when processing input")
		os.Exit(1)
	}
	if !slices.Contains(os.Args, "-progress") {
		fmt.Fprintf(os.Stderr, "Input #0, mov,mp4,m4a,3gp,3g2,mj2, from 'fd:':\n  Duration: 00:00:%05.2f, start: 0.000000, bitrate: 1 kb/s\n", x.Len)
		fmt.Fprintf(os.Stderr, "  Stream #0:0[0x1](und): Video: %s (High) (avc1 / 0x31637661), yuv420p(progressive), 3840x2160 [SAR 1:1 DAR 16:9], 25 fps, 25 tbr, 12800 tbn (default)\n", x.Kind)
		for i, s := range x.Sounds {
			fmt.Fprintf(os.Stderr, "  Stream #0:%d[0x2](und): Audio: %s (mp4a / 0x6134706D), 48000 Hz, stereo, fltp, 69 kb/s (default)\n", i+1, s)
		}
		os.Exit(1)
	}
	if f, err := os.OpenFile(os.Getenv("ACT_AS_FFMPEG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintf(f, "%s ", x.Of)
		f.Close()
	}
	arg := func(name string) string { return os.Args[slices.Index(os.Args, name)+1] }
	for i := range 20 {
		fmt.Printf("out_time_us=%d\nprogress=continue\n", int(x.Len*float64(i)/20*1e6))
		time.Sleep(time.Duration(x.Slow / 20 * float64(time.Second)))
		for end := time.Now().Add(time.Minute); i == 2 && x.After != "" && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(x.After); err == nil {
				break
			}
		}
	}
	if x.Of == "broken" {
		fmt.Fprintln(os.Stderr, "Conversion failed!")
		os.Exit(1)
	}
	box := func(kind string, b []byte) []byte {
		return append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(b))), kind...), b...)
	}
	spoilt := x.Of == "spoilt"
	x.Of = "small " + x.Of
	in, _ := json.Marshal(x)
	if spoilt {
		in = in[1:]
	}
	all := slices.Concat(box("ftyp", []byte("qt  ")), box("moov", slices.Concat(box("mvhd", make([]byte, 100)), box("udta", box("\xa9cmt", []byte("\x00\x40\x00\x00"+arg("-metadata")))))), box("free", make([]byte, x.Big<<20)), box("mdat", in))
	if os.WriteFile(strings.TrimPrefix(os.Args[len(os.Args)-1], "file:"), all, 0o600) != nil {
		os.Exit(1)
	}
}

// bench is a box with a disk, on a line that can be cut.
type bench struct {
	t    *testing.T
	dir  string
	line *slowline.Line
	link string

	tool  string                                                   // our program, on computers that sit down after this was set
	power func() bool                                              // of the same
	first func(w http.ResponseWriter, r *http.Request) (done bool) // sees every question to the box, and can answer it
	says  atomic.Bool                                              // the box says that it looks after small copies, unlike an older one

	mu      sync.Mutex
	deletes []string // what our app has asked the box to delete
	fetched []string // the parts of films that it has fetched to make small copies for others, and of which version
}

func newBench(t *testing.T) *bench { return benchWith(t, true, true) }

// benchWith is for a box that keeps films and their small copies together, or for one that
// does not, and says so to our app, or does not.
func benchWith(t *testing.T, does, says bool) *bench {
	b := &bench{t: t, dir: t.TempDir(), tool: os.Args[0]}
	b.says.Store(says)
	t.Setenv("ACT_AS_FFMPEG", b.dir+".made")
	if was := share.Pace; !does {
		share.Pace.Quiet, share.Pace.Most, share.Pace.First = time.Hour, time.Hour, time.Hour
		t.Cleanup(func() { share.Pace = was })
	}
	s, err := share.Open(b.dir, "Test disk", "key")
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/remove" {
			b.mu.Lock()
			b.deletes = append(b.deletes, r.URL.RawQuery)
			b.mu.Unlock()
		}
		if b.first != nil && b.first(w, r) {
			return
		}
		if r.Header.Get(wire.HeaderClass) == fmt.Sprint(wire.Spare) {
			w = &partly{w, b, r.URL.Query().Get("p") + " " + strings.TrimPrefix(r.Header.Get("Range"), "bytes=")}
		}
		if b.says.Load() || r.URL.Path != "/v1/hello" {
			h.ServeHTTP(w, r)
			return
		}
		a := httptest.NewRecorder()
		h.ServeHTTP(a, r)
		w.Write(bytes.Replace(a.Body.Bytes(), []byte(`"pairs":true`), []byte(`"other":true`), 1))
	}))
	if b.line, err = slowline.New("127.0.0.1:0", web.Listener.Addr().String(), 4000, 4000, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	b.link = "http://" + b.line.Addr() + "/d/key"
	t.Cleanup(func() { b.line.Close(); web.CloseClientConnections(); web.Close(); s.Close() })
	return b
}

// partly notes that a part of a film is sent.
type partly struct {
	http.ResponseWriter
	b    *bench
	what string
}

func (w *partly) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *partly) WriteHeader(code int) {
	if code == http.StatusPartialContent {
		w.b.mu.Lock()
		w.b.fetched = append(w.b.fetched, w.what+" "+w.Header().Get("ETag"))
		w.b.mu.Unlock()
	}
	w.ResponseWriter.WriteHeader(code)
}

// ages is for what has to come out the same whether the box or our app is an older one, that
// does not know of the other.
func ages(t *testing.T, f func(t *testing.T, b *bench)) {
	t.Run("both new", func(t *testing.T) { f(t, newBench(t)) })
	t.Run("old box", func(t *testing.T) { f(t, benchWith(t, false, false)) })
	t.Run("old app", func(t *testing.T) { f(t, benchWith(t, true, false)) })
}

// made says of which films small copies have been made, whatever has become of them.
func (b *bench) made() string {
	all, _ := os.ReadFile(b.dir + ".made")
	return strings.TrimSpace(string(all))
}

// seat is one computer at the disk, with its queue.
type seat struct {
	t    *testing.T
	d    *link.Disk
	q    *Queue
	news atomic.Int64
	end  func()
}

func (b *bench) sit(name, home string) *seat {
	b.t.Helper()
	return b.sitWith(name, home, link.Options{Keep: 90 * mb, Run: "one"})
}

func (b *bench) sitWith(name, home string, o link.Options) *seat {
	b.t.Helper()
	d, err := link.Connect(b.link, name, name, home, o)
	if err != nil {
		b.t.Fatal(err)
	}
	s := &seat{t: b.t, d: d}
	s.q = Open(d, b.tool, filepath.Join(home, "small"), func() { s.news.Add(1) })
	s.q.Power = b.power
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.q.Run(ctx) }()
	ended := false
	s.end = func() {
		if !ended {
			ended = true
			stop()
			<-done
			d.Close()
		}
	}
	b.t.Cleanup(s.end)
	return s
}

// shot is a film that a program saves: big enough to need a small copy.
func shot(x play, size int) []byte {
	if x.Kind == "" {
		x.Kind = "h264"
	}
	if x.Len == 0 {
		x.Len = float64(size) * 8 / 40e6
	}
	b, _ := json.Marshal(x)
	return append(b, make([]byte, size-len(b))...)
}

func (s *seat) save(p string, b []byte) {
	s.t.Helper()
	ctx := context.Background()
	h, err := s.d.Create(ctx, p, wire.Waiting)
	if link.Is(err, wire.Exists) {
		if h, err = s.d.Open(ctx, p, true, wire.Waiting); err == nil {
			err = h.Truncate(ctx, 0)
		}
	}
	if err == nil {
		_, err = h.WriteAt(ctx, b, 0)
	}
	if err != nil {
		s.t.Fatal(p, err)
	}
	h.Close()
}

func (s *seat) mkdir(p string) {
	s.t.Helper()
	if err := s.d.Mkdir(context.Background(), p); err != nil {
		s.t.Fatal(err)
	}
}

func (s *seat) move(from, to string) {
	s.t.Helper()
	if err := s.d.Rename(context.Background(), from, to, false, wire.Background); err != nil {
		s.t.Fatal(err)
	}
}

func until(t *testing.T, what string, f func() bool) {
	t.Helper()
	for i := 0; !f(); i++ {
		if i == 1500 {
			t.Fatalf("this never came: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *seat) rest(ready int, not ...string) {
	s.t.Helper()
	var x Status
	for range 2000 {
		x = s.q.Status()
		var got []string
		for _, y := range x.Not {
			got = append(got, y.Path)
		}
		if x.All == ready && x.Ready == ready && slices.Equal(got, not) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.t.Fatalf("want %d small copies, but none of %q; it is %+v", ready, not, x)
}

// of says which film the small copy on the box's own disk shows.
func (b *bench) of(p string) string {
	c, err := os.ReadFile(filepath.Join(b.dir, filepath.FromSlash(p)))
	if err != nil {
		return ""
	}
	var x play
	if i := bytes.Index(c, []byte("mdat")); i >= 0 {
		c = c[i+4:]
	}
	json.NewDecoder(bytes.NewReader(c)).Decode(&x)
	return x.Of
}

func (b *bench) want(p, of string) {
	b.t.Helper()
	until(b.t, p+" shows "+of, func() bool { return b.of(p) == of })
}

func (b *bench) names(dir string) (all []string) {
	es, _ := os.ReadDir(filepath.Join(b.dir, filepath.FromSlash(dir)))
	for _, e := range es {
		all = append(all, e.Name())
	}
	return
}

const mb = 1 << 20

func TestQueue(t *testing.T) {
	b := newBench(t)
	s := b.sit("Raj", t.TempDir())
	s.mkdir("/Films")
	s.save("/Films/A.mov", shot(play{Of: "A", Sounds: []string{"pcm_s24le"}}, 3*mb))
	s.save("/Films/B 01.MP4", shot(play{Of: "B", Sounds: []string{"aac", "none"}}, 3*mb))
	s.save("/Films/light.mp4", shot(play{Of: "light", Len: 30}, mb))
	s.save("/Films/C.R3D", shot(play{}, mb))
	s.save("/Films/D.mov", shot(play{Kind: "vp9"}, mb))
	s.save("/Films/E.mov", shot(play{Of: "broken"}, mb))
	s.save("/Films/F.mov", shot(play{Sounds: []string{"none"}}, mb))
	s.save("/Films/notes.txt", []byte("no film"))
	s.save("/G.mxf", shot(play{Of: "G"}, mb))
	s.rest(3, "/Films/C.R3D", "/Films/D.mov", "/Films/E.mov", "/Films/F.mov")
	b.want("Films/Proxy/A.mov", "small A")
	b.want("Films/Proxy/B 01.mov", "small B")
	b.want("Proxy/G.mov", "small G")
	if n := b.names("Films/Proxy"); len(n) != 2 {
		t.Errorf("small copies: %q", n)
	}
	if s.news.Load() < 5 {
		t.Error("nobody heard of it")
	}
	// The next film begins a new count.
	s.save("/Films/H.mov", shot(play{Of: "H"}, mb))
	s.rest(1, "/Films/C.R3D", "/Films/D.mov", "/Films/E.mov", "/Films/F.mov")
	b.want("Films/Proxy/H.mov", "small H")
	// Somebody looks at which they are, and there is another one meanwhile.
	shown := s.q.Status().Not
	s.save("/Films/I.R3D", shot(play{}, mb))
	s.rest(0, "/Films/C.R3D", "/Films/D.mov", "/Films/E.mov", "/Films/F.mov", "/Films/I.R3D")
	s.q.Seen(shown)
	s.rest(0, "/Films/I.R3D")
}

// Somebody who copies a whole folder may bring small copies along, long after
// the films. Ours must not be in the way then.
func TestFolder(t *testing.T) {
	was := quiet
	t.Cleanup(func() { quiet = was })
	quiet = 500 * time.Millisecond // a busy computer can take a while between two writes
	b := newBench(t)
	s := b.sit("Raj", t.TempDir())
	for i := range 3 {
		s.save(fmt.Sprintf("/%d.mov", i), shot(play{Of: fmt.Sprint(i)}, mb))
	}
	h, err := s.d.Create(context.Background(), "/sound.wav", wire.Background)
	for i := 0; i < 40 && err == nil; i++ {
		_, err = h.WriteAt(context.Background(), make([]byte, 1000), int64(i)*1000)
		time.Sleep(30 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	h.Close()
	if x := s.q.Status(); x.All != 3 || x.Ready != 0 || x.Now != "" {
		t.Errorf("while the folder is copied: %+v", x)
	}
	s.mkdir("/Proxy")
	s.save("/Proxy/0.mov", shot(play{Of: "their own"}, mb))
	s.rest(3)
	b.want("Proxy/2.mov", "small 2")
	if of := b.of("Proxy/0.mov"); of != "their own" {
		t.Errorf("their small copy: %q", of)
	}
	// Something that writes all the time must not stop it forever.
	defer func(p time.Duration) { patience = p }(patience)
	patience = 500 * time.Millisecond
	s.save("/3.mov", shot(play{Of: "3"}, mb))
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		h, err := s.d.Create(context.Background(), "/log.txt", wire.Background)
		if err != nil {
			return
		}
		defer h.Close()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				h.WriteAt(context.Background(), []byte("x"), int64(i))
			}
		}
	}()
	b.want("Proxy/3.mov", "small 3")
}

// A small copy that shows an older version of a film is worse than none.
func TestNewVersion(t *testing.T) {
	b := newBench(t)
	s, u := b.sit("Raj", t.TempDir()), b.sit("Asha", t.TempDir())
	s.save("/A.mov", shot(play{Of: "one"}, mb))
	s.rest(1)
	b.want("Proxy/A.mov", "small one")
	s.save("/A.mov", shot(play{Of: "two"}, mb+1))
	b.want("Proxy/A.mov", "small two")
	// While one is being made, too.
	s.save("/A.mov", shot(play{Of: "three", Slow: 5}, mb+2))
	until(t, "work on three", func() bool { return s.q.Status().Part > 0 })
	s.save("/A.mov", shot(play{Of: "four"}, mb+3))
	b.want("Proxy/A.mov", "small four")
	// And by somebody else, who did not make the small copy.
	until(t, "the fourth on the other computer", func() bool {
		i, err := u.d.Stat(context.Background(), "/A.mov")
		return err == nil && i.Size == mb+3 && !i.Arriving
	})
	u.save("/A.mov", shot(play{Of: "five"}, mb+4))
	b.want("Proxy/A.mov", "small five")
	if n := b.names("Proxy"); len(n) != 1 {
		t.Errorf("small copies: %q", n)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, x := range b.deletes {
		if !strings.Contains(x, "newer=1") {
			t.Errorf("the box must think that somebody does not want this one: %s", x)
		}
	}
}

// A program writes something about a film into it, as Premiere does. Then not all of it as it
// is now is on this computer, so no new small copy can be made of it here. But it has the one
// from before, and nobody has to hear about that.
func TestFewBytes(t *testing.T) {
	b := newBench(t)
	s, u := b.sit("Mia", t.TempDir()), b.sit("Asha", t.TempDir())
	s.save("/A.mov", shot(play{Of: "A"}, mb))
	s.save("/None.mov", shot(play{Kind: "vp9"}, mb))
	s.rest(1, "/None.mov")
	b.want("Proxy/A.mov", "small A")
	for i, who := range []*seat{s, s, u} {
		at := int64(mb + 8*i)
		until(t, "the film as it is now", func() bool {
			e, err := who.d.Stat(context.Background(), "/A.mov")
			return err == nil && e.Size == at && !e.Arriving && who.d.O.Sending().Files == 0
		})
		if i == 1 {
			who.d.C.Shrink(1 << 40)
		}
		h, err := who.d.Open(context.Background(), "/A.mov", true, wire.Background)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.WriteAt(context.Background(), []byte("a number"), at); err != nil {
			t.Fatal(err)
		}
		h.Close()
		time.Sleep(600 * time.Millisecond)
		if of := b.of("Proxy/A.mov"); of != "small A" {
			t.Errorf("%d: the small copy shows %q", i, of)
		}
	}
	s.rest(0, "/None.mov") // the film with a small copy does not count any more, because it needs another one
	u.rest(0)
	if got := b.made(); got != "A" {
		t.Errorf("small copies were made of %q", got)
	}
}

func TestMoved(t *testing.T) { ages(t, testMoved) }

func testMoved(t *testing.T, b *bench) {
	s := b.sit("Raj", t.TempDir())
	s.mkdir("/In")
	s.mkdir("/Out")
	s.save("/In/A.mov", shot(play{Of: "A", Slow: 1}, mb))
	s.save("/In/B.part", shot(play{Of: "B"}, mb))
	s.save("/In/C.mov", shot(play{Of: "C"}, mb))
	until(t, "work on A", func() bool { return s.q.Status().Part > 0 })
	s.move("/In/A.mov", "/Out/A2.mov")
	s.move("/In/B.part", "/In/B.mov") // as browsers do with what they fetch
	s.move("/In/C.mov", "/In/C.old")
	s.move("/In", "/Set")
	s.rest(2)
	b.want("Out/Proxy/A2.mov", "small A")
	b.want("Set/Proxy/B.mov", "small B")
	// A film that moves on needs one in its new place.
	s.move("/Out/A2.mov", "/Set/A3.mov")
	b.want("Set/Proxy/A3.mov", "small A")
	if n := b.names("Set/Proxy"); len(n) != 2 {
		t.Errorf("small copies: %q", n)
	}
}

// The box brings the small copy of a film along, so none is made anew, and it does not
// matter whether the film is still on this computer.
func TestMovedWithCopy(t *testing.T) {
	b := newBench(t)
	home := t.TempDir()
	s := b.sit("Mia", home)
	s.mkdir("/Set")
	for _, n := range []string{"A", "B", "C"} {
		s.save("/"+n+".mov", shot(play{Of: n}, mb))
	}
	s.rest(3)
	quiet := func(ready int) {
		t.Helper()
		for range 60 {
			if x := s.q.Status(); x.All != ready || x.Ready != ready || len(x.Not) > 0 {
				t.Fatalf("the app says %+v, and %d small copies are ready", x, ready)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	s.move("/A.mov", "/Set/A2.mov")
	b.want("Set/Proxy/A2.mov", "small A")
	quiet(3)
	until(t, "all sent", func() bool { return s.d.O.Sending().Files == 0 })
	s.d.C.Shrink(1 << 40)
	s.move("/B.mov", "/Set/B2.mov")
	b.want("Set/Proxy/B2.mov", "small B")
	quiet(3)
	s.save("/D.mov", shot(play{Of: "D"}, mb))
	s.rest(1) // those that were ready before are not counted any more
	until(t, "all sent", func() bool { return s.d.O.Sending().Files == 0 })
	s.end()
	s = b.sit("Mia", home)
	s.move("/D.mov", "/Set/D2.mov") // all of it is still here
	b.want("Set/Proxy/D2.mov", "small D")
	quiet(0)
	if got := b.made(); got != "A B C D" {
		t.Errorf("small copies were made of %q", got)
	}
	if x, y := b.names("Proxy"), b.names("Set/Proxy"); len(x) != 1 || len(y) != 3 {
		t.Errorf("there are %q and %q", x, y)
	}
}

// The folder of a film gets another name around the time when it is the turn of
// that film, and the queue hears of that a little later.
func TestMovedAnyMoment(t *testing.T) { ages(t, testMovedAnyMoment) }

func testMovedAnyMoment(t *testing.T, b *bench) {
	s := b.sit("Raj", t.TempDir())
	s.d.O.Follow(func(from, to string) {
		if from != "" {
			time.Sleep(20 * time.Millisecond)
		}
		s.q.follow(from, to)
	})
	for i := range 14 {
		from, to := fmt.Sprintf("/from %d", i), fmt.Sprintf("/to %d", i)
		s.mkdir(from)
		s.save(from+"/A.mov", shot(play{Of: "A", Slow: .02}, mb))
		time.Sleep(quiet + time.Duration(i-5)*7*time.Millisecond)
		s.move(from, to)
		b.want(to+"/Proxy/A.mov", "small A") // if it was there already, it has moved, too
	}
}

// The film has another name already when the engine hears that it has to stay.
func TestMovedAtOnce(t *testing.T) {
	b := newBench(t)
	home := t.TempDir()
	s := b.sit("Raj", home)
	s.save("/first.mov", shot(play{Of: "first", Slow: 1.5}, mb))
	until(t, "work on the first", func() bool { return s.q.Status().Part > 0 })
	s.q.marks.Lock()
	s.save("/A.mov", shot(play{Of: "A"}, mb))
	s.move("/A.mov", "/B.mov")
	s.q.marks.Unlock()
	until(t, "it stays", func() bool { return slices.Contains(s.d.Staying(), "/B.mov") })
}

// The film gets another place while its small copy is put there. That takes a
// moment, because the disk has to have all of it.
func TestMovedAtTheEnd(t *testing.T) { ages(t, testMovedAtTheEnd) }

func testMovedAtTheEnd(t *testing.T, b *bench) {
	s := b.sit("Raj", t.TempDir())
	s.mkdir("/In")
	s.mkdir("/Out")
	for i := range 3 {
		of := fmt.Sprint("A", i)
		s.save("/In/"+of+".mov", shot(play{Of: of, Slow: .1, Big: 20}, mb))
		until(t, "the small copy", func() bool { return s.d.O.At("/In/Proxy/"+of+".mov") != nil })
		s.move("/In/"+of+".mov", "/Out/"+of+".mov")
		b.want("Out/Proxy/"+of+".mov", "small "+of)
	}
}

// Raj saves films, and Asha gives their folder another name, and moves one of them,
// while they wait for their small copies.
func TestOthersMove(t *testing.T) { ages(t, testOthersMove) }

func testOthersMove(t *testing.T, b *bench) {
	s, u := b.sit("Raj", t.TempDir()), b.sit("Asha", t.TempDir())
	moved := filepath.Join(t.TempDir(), "moved")
	s.save("/first.mov", shot(play{Of: "first", After: moved}, mb))
	until(t, "work on the first", func() bool { return s.q.Status().Part > 0 })
	s.mkdir("/Day 1")
	for _, n := range []string{"A", "B", "C", "D"} {
		s.save("/Day 1/"+n+".mov", shot(play{Of: n}, mb))
	}
	s.save("/E.mov", shot(play{Of: "E", Slow: 4}, mb))
	until(t, "all on the box", func() bool { return s.d.O.Sending().Files == 0 })
	until(t, "Asha sees them", func() bool {
		all, err := u.d.ReadDir(context.Background(), "/Day 1")
		_, there, _ := u.d.Now("/E.mov")
		return err == nil && len(all) == 4 && there
	})
	u.move("/Day 1", "/Day 01")
	u.move("/Day 01/D.mov", "/D2.mov")
	if err := u.d.Remove(context.Background(), "/Day 01/C.mov", wire.Background); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(moved, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	until(t, "work on E", func() bool { x := s.q.Status(); return x.Now == "/E.mov" && x.Part > 0 })
	u.move("/E.mov", "/Day 01/E2.mov") // and this one while it is being made
	b.want("Day 01/Proxy/A.mov", "small A")
	b.want("Day 01/Proxy/B.mov", "small B")
	b.want("Proxy/D2.mov", "small D")
	b.want("Day 01/Proxy/E2.mov", "small E")
	s.rest(5)
	if x, y, z := b.names(""), b.names("Proxy"), b.names("Day 01/Proxy"); slices.Contains(x, "Day 1") || len(y) != 2 || len(z) != 3 {
		t.Errorf("on the box: %q; small copies: %q, %q", x, y, z)
	}
	if all := s.d.Staying(); len(all) > 0 {
		t.Errorf("%q still stay on Raj's computer", all)
	}
}

func TestDeleted(t *testing.T) {
	b := newBench(t)
	home := t.TempDir()
	s := b.sit("Raj", home)
	s.save("/A.mov", shot(play{Of: "A", Slow: 60}, mb))
	until(t, "work on A", func() bool { return s.q.Status().Part > 0 })
	if err := s.d.Remove(context.Background(), "/A.mov", wire.Background); err != nil {
		t.Fatal(err)
	}
	s.rest(0)
	s.save("/B.mov", shot(play{Of: "B"}, mb))
	b.want("Proxy/B.mov", "small B")
	if n := b.names("Proxy"); len(n) != 1 {
		t.Errorf("small copies: %q", n)
	}
	s.rest(1)
	if _, err := os.Stat(filepath.Join(home, "small", "now.mov")); err == nil {
		t.Error("the file it is made in is still there")
	}
}

func TestRestart(t *testing.T) {
	b := newBench(t)
	home := t.TempDir()
	s := b.sit("Raj", home)
	for i := range 4 {
		s.save(fmt.Sprintf("/%d.mov", i), shot(play{Of: fmt.Sprint(i), Slow: .4}, mb))
	}
	until(t, "the first", func() bool { return s.q.Status().Ready == 1 })
	s.end()
	s = b.sit("Raj", home)
	s.rest(3)
	for i := range 4 {
		b.want(fmt.Sprintf("Proxy/%d.mov", i), fmt.Sprintf("small %d", i))
	}
}

// The computer is switched off while films are being sent, and the next day all of
// them get their small copies.
func TestNextDay(t *testing.T) {
	b := newBench(t)
	home := t.TempDir()
	s := b.sit("Raj", home)
	s.save("/0.mov", shot(play{Of: "0", Slow: 60}, mb))
	until(t, "work on the first", func() bool { return s.q.Status().Part > 0 })
	s.save("/1.mov", shot(play{Of: "1"}, 12*mb))
	until(t, "two on the box", func() bool { return s.d.O.Sending().Files == 0 })
	b.line.Break(true)
	for i := range 2 {
		s.save(fmt.Sprintf("/%d.mov", i+2), shot(play{Of: fmt.Sprint(i + 2)}, 12*mb))
	}
	s.end()
	b.line.Break(false)
	s = b.sitWith("Raj", home, link.Options{Keep: 90 * mb, Run: "two"})
	until(t, "work on the first again", func() bool { return s.q.Status().Part > 0 })
	until(t, "all on the box", func() bool { return s.d.O.Sending().Files == 0 })
	if err := s.d.Remove(context.Background(), "/0.mov", wire.Background); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		b.want(fmt.Sprintf("Proxy/%d.mov", i+1), fmt.Sprintf("small %d", i+1))
	}
	s.rest(3)
}

// Nothing is lost when the app ends without a word, not even right after a film
// was sent: these files are what is left on the computer then.
func TestKilled(t *testing.T) {
	b := newBench(t)
	home, copy := t.TempDir(), filepath.Join(t.TempDir(), "copy")
	s := b.sit("Raj", home)
	s.save("/A.mov", shot(play{Of: "A", Slow: 60}, mb))
	until(t, "work on A", func() bool { return s.q.Status().Part > 0 })
	until(t, "A on the box", func() bool { return s.d.O.Sending().Files == 0 })
	if err := os.CopyFS(copy, os.DirFS(home)); err != nil {
		t.Fatal(err)
	}
	s.end()
	if err := os.RemoveAll(home); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(copy, home); err != nil {
		t.Fatal(err)
	}
	s = b.sit("Raj", home)
	until(t, "work on A again", func() bool { return s.q.Status().Part > 0 })
}

// Many films may wait for the next start, more than this computer keeps otherwise.
func TestStaysOver(t *testing.T) {
	b := newBench(t)
	home := t.TempDir()
	s := b.sit("Raj", home)
	s.save("/first.mov", shot(play{Of: "first", Slow: 60}, mb))
	until(t, "work on the first", func() bool { return s.q.Status().Part > 0 })
	s.mkdir("/Day 1")
	for i := range 7 { // 70 MB, and 30 may stay
		s.save(fmt.Sprintf("/Day 1/%d.mov", i), shot(play{Of: fmt.Sprint(i), Slow: .3}, 10*mb))
	}
	until(t, "all on the box", func() bool { return s.d.O.Sending().Files == 0 })
	if err := s.d.Remove(context.Background(), "/first.mov", wire.Background); err != nil {
		t.Fatal(err)
	}
	s.end()
	s = b.sit("Raj", home)
	s.rest(7)
	for i := range 7 {
		b.want(fmt.Sprintf("Day 1/Proxy/%d.mov", i), fmt.Sprintf("small %d", i))
	}
	until(t, "room again", func() bool { return s.d.C.Size() < 45*mb })
}

// If this computer has no room for a film any more, that is not kept secret.
func TestNoRoom(t *testing.T) {
	b := newBench(t)
	s := b.sit("Raj", t.TempDir())
	s.save("/A.mov", shot(play{Of: "A", Slow: 60}, mb))
	until(t, "work on A", func() bool { return s.q.Status().Part > 0 })
	s.save("/B.mov", shot(play{Of: "B"}, mb))
	h, err := s.d.Create(context.Background(), "/C.mov", wire.Background)
	if err == nil {
		_, err = h.WriteAt(context.Background(), shot(play{Of: "C"}, mb), 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	h.Close()
	until(t, "all on the box", func() bool { return s.d.O.Sending().Files == 0 })
	s.d.C.Shrink(1 << 40)
	if h, err = s.d.Open(context.Background(), "/C.mov", true, wire.Background); err == nil {
		_, err = h.WriteAt(context.Background(), shot(play{Of: "C"}, mb), 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := s.d.Remove(context.Background(), "/A.mov", wire.Background); err != nil {
		t.Fatal(err)
	}
	until(t, "that B has none, and C still waits for the program", func() bool {
		x := s.q.Status()
		return len(x.Not) == 1 && x.Not[0].Path == "/B.mov" && errors.Is(x.Not[0].Err, link.ErrNotHere) && x.All == 1 && x.Ready == 0
	})
	h.Close()
	s.rest(1, "/B.mov")
	b.want("Proxy/C.mov", "small C")
}

// More films are copied than this computer has room for. Those that it can keep get
// their small copies, and it says which ones do not.
func TestFullComputer(t *testing.T) {
	was := quiet
	t.Cleanup(func() { quiet = was })
	quiet = 1500 * time.Millisecond // so nothing is made while they are copied
	b := newBench(t)
	home := t.TempDir()
	room := func() int64 {
		free := int64(64 * mb)
		filepath.WalkDir(home, func(_ string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				if i, err := e.Info(); err == nil {
					free -= i.Size()
				}
			}
			return nil
		})
		return free
	}
	s := b.sitWith("Raj", home, link.Options{Keep: 15 * mb, Run: "one", Free: room})
	for i := range 10 {
		p, film := fmt.Sprintf("/%d.mov", i), shot(play{Of: fmt.Sprint(i), Len: 6.4}, 10*mb) // its small copy may need 8 MB
		if i%2 == 0 {
			s.save(p, film)
		} else { // as many programs do that copy files
			s.save(p+".part", film)
			s.move(p+".part", p)
		}
	}
	until(t, "nothing is left to do", func() bool { x := s.q.Status(); return x.All == x.Ready && x.Ready+len(x.Not) == 10 })
	x := s.q.Status()
	if x.Ready < 2 {
		t.Errorf("only %d have a small copy", x.Ready)
	}
	until(t, "all small copies on the box", func() bool { return len(b.names("Proxy")) == x.Ready })
	full := 0
	for _, y := range x.Not {
		if errors.Is(y.Err, link.ErrFull) {
			full++
		} else if !errors.Is(y.Err, link.ErrNotHere) {
			t.Errorf("%s: %v", y.Path, y.Err)
		}
	}
	if full != 1 {
		t.Errorf("%d films gave way for the others", full)
	}
	s.save("/last.mov", shot(play{Of: "last", Len: 6.4}, 10*mb)) // and this one has all the room
	b.want("Proxy/last.mov", "small last")
}

// Somebody else has begun to send a small copy of his own, and his computer has
// gone since. The films after that one get theirs.
func TestHalfOfTheirs(t *testing.T) {
	b := newBench(t)
	s, u, ctx := b.sit("Raj", t.TempDir()), b.sit("Asha", t.TempDir()), context.Background()
	u.mkdir("/Proxy")
	h, err := u.d.Create(ctx, "/Proxy/A.mov", wire.Waiting)
	if err == nil {
		err = h.Truncate(ctx, 40*mb) // as File Explorer does before it copies
	}
	if err == nil {
		_, err = h.WriteAt(ctx, append([]byte("\x00\x00\x00\x14ftypqt  \x00\x00\x00\x00\x00\x00\x00\x00\x02\x70\x00\x00mdat"), make([]byte, 6*mb)...), 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	until(t, "a part of it there", func() bool {
		i, err := s.d.Stat(ctx, "/Proxy/A.mov")
		return err == nil && i.Arriving && i.Size == 40*mb
	})
	go u.end()
	s.save("/A.mov", shot(play{Of: "A"}, mb))
	s.save("/B.mov", shot(play{Of: "B"}, mb))
	s.save("/C.mov", shot(play{Of: "C"}, mb))
	b.want("Proxy/B.mov", "small B")
	b.want("Proxy/C.mov", "small C")
	if of := b.of("Proxy/A.mov"); of != "" {
		t.Errorf("in the place of theirs: %q", of)
	}
}

// Without the box, small copies wait until it is there again.
func TestOffline(t *testing.T) {
	b := newBench(t)
	s := b.sit("Raj", t.TempDir())
	s.save("/A.mov", shot(play{Of: "A", Slow: .5}, mb))
	until(t, "work on A", func() bool { return s.q.Status().Part > 0 })
	b.line.Break(true)
	time.Sleep(time.Second)
	if x := s.q.Status(); x.Ready != 0 || x.All != 1 {
		t.Errorf("without the box: %+v", x)
	}
	b.line.Break(false)
	b.want("Proxy/A.mov", "small A")
	s.rest(1)
}

// Small copies that others have made stay as they are.
func TestTheirs(t *testing.T) {
	b := newBench(t)
	s := b.sit("Raj", t.TempDir())
	s.mkdir("/Proxy")
	s.save("/Proxy/A.mp4", shot(play{Of: "their own"}, mb))
	b.want("Proxy/A.mp4", "their own")
	s.save("/A.mov", shot(play{Of: "A"}, mb))
	s.rest(1)
	// Two films with the same name cannot both have one.
	s.save("/B.mov", shot(play{Of: "B"}, mb))
	b.want("Proxy/B.mov", "small B")
	s.rest(1)
	s.save("/B.mp4", shot(play{Of: "another B"}, mb+7))
	s.rest(0)
	b.want("Proxy/B.mov", "small B")
	if n := b.names("Proxy"); !slices.Equal(n, []string{"A.mp4", "B.mov"}) || b.of("Proxy/A.mp4") != "their own" {
		t.Errorf("small copies: %q", n)
	}
}

func TestOff(t *testing.T) {
	b := newBench(t)
	s := b.sit("Raj", t.TempDir())
	for range 2 { // with one that is ready, one that is being worked on and one that waits
		s.save("/ready.mov", shot(play{Of: "it"}, mb))
		s.save("/A.mov", shot(play{Of: "A", Slow: 60}, mb))
		s.save("/waits.mov", shot(play{Of: "it"}, mb))
		until(t, "work on A", func() bool {
			x := s.q.Status()
			return x.Part > 0 && x.Now == "/A.mov" && x.All == 3 && x.Ready == 1
		})
		s.q.Set(false)
		s.q.Set(true)
	}
	s.save("/last.mov", shot(play{Of: "last"}, mb))
	b.want("Proxy/last.mov", "small last")
	s.rest(1)
	s.q.Set(false)
	s.save("/B.mov", shot(play{Of: "B"}, mb))
	time.Sleep(300 * time.Millisecond)
	if x := s.q.Status(); x.All != 0 || x.Now != "" {
		t.Errorf("switched off: %+v", x)
	}
	s.q.Set(true)
	s.save("/C.mov", shot(play{Of: "C"}, mb))
	b.want("Proxy/C.mov", "small C")
	if n := b.names("Proxy"); !slices.Equal(n, []string{"C.mov", "last.mov", "ready.mov"}) {
		t.Errorf("small copies: %q", n)
	}
}

// Films wait here for their small copy, also when they were sent long ago and
// others have been saved since.
func TestStays(t *testing.T) {
	b := newBench(t)
	s := b.sit("Raj", t.TempDir())
	for i := range 8 { // 80 MB, and 30 may stay
		s.save(fmt.Sprintf("/%d.mov", i), shot(play{Of: fmt.Sprint(i), Slow: .3}, 10*mb))
	}
	s.rest(8)
	for i := range 8 {
		b.want(fmt.Sprintf("Proxy/%d.mov", i), fmt.Sprintf("small %d", i))
	}
	if n := s.d.C.Size(); n > 45*mb {
		t.Errorf("%d MB stay on this computer", n/mb)
	}
}

// The small copy says which version of the film it shows, to the millisecond.
func TestMark(t *testing.T) {
	b := newBench(t)
	s := b.sit("Raj", t.TempDir())
	s.save("/A.mov", shot(play{Of: "A"}, mb))
	b.want("Proxy/A.mov", "small A")
	i, err := s.d.Stat(context.Background(), "/A.mov")
	if err != nil {
		t.Fatal(err)
	}
	if shows, ours, err := s.q.read(context.Background(), "/Proxy/A.mov"); err != nil || !ours || shows != films.Of(i.Entry) {
		t.Errorf("the small copy shows %+v, %v, %v, and the film is %+v", shows, ours, err, i.Entry)
	}
}

func TestBelow(t *testing.T) {
	if r, ok := below("/films/A.mov", "/Films"); !ok || r != "/A.mov" {
		t.Errorf("below: %q, %v", r, ok)
	}
	if _, ok := below("/Films 2/A.mov", "/Films"); ok {
		t.Error("another folder")
	}
}

// A film gets another name, and the next one is saved as the first one was, before the box
// has looked at the folder. It takes the first small copy along all the same.
func TestNameUsedAgain(t *testing.T) {
	quiet := share.Pace.Quiet
	t.Cleanup(func() { share.Pace.Quiet = quiet })
	share.Pace.Quiet = 1500 * time.Millisecond // our app is faster than that
	b := newBench(t)
	s := b.sit("Mia", t.TempDir())
	s.save("/A.mov", shot(play{Of: "first"}, mb))
	s.rest(1)
	b.want("Proxy/A.mov", "small first")
	s.move("/A.mov", "/B.mov")
	s.save("/A.mov", shot(play{Of: "second"}, mb+5))
	b.want("Proxy/A.mov", "small second")
	b.want("Proxy/B.mov", "small first")
	time.Sleep(share.Pace.Quiet)
	if got := b.names("Proxy"); b.made() != "first second" || !slices.Equal(got, []string{"A.mov", "B.mov"}) {
		t.Errorf("there are %q, made of %q", got, b.made())
	}
}
