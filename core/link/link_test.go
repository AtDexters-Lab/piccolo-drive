package link

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/direct"
	"github.com/AtDexters-Lab/piccolo-drive/core/share"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
	"github.com/AtDexters-Lab/piccolo-drive/internal/slowline"
)

// box is a disk on the other side of a line.
type box struct {
	t    *testing.T
	dir  string
	s    *share.Server
	web  *httptest.Server
	line *slowline.Line
	air  *slowline.Air // for the straight line, see straight
	link string

	mu    sync.Mutex
	log   []string                                       // what was asked of it
	after atomic.Pointer[func(string)]                   // called when it has done something, before it answers
	lose  atomic.Pointer[func(method, path string) bool] // says which requests never get to it
	list  atomic.Pointer[func(from, dir string)]         // called when it has made a list for a computer, before it answers
}

type status struct {
	http.ResponseWriter
	code int
}

func (s *status) WriteHeader(code int) { s.code = code; s.ResponseWriter.WriteHeader(code) }

func newBox(t *testing.T, mbit float64, delay time.Duration) *box {
	b := &box{t: t, dir: t.TempDir()}
	s, err := share.Open(b.dir, "Test disk", "key")
	if err != nil {
		t.Fatal(err)
	}
	if straight {
		b.goStraight(s, mbit, delay)
	}
	b.s, b.web = s, httptest.NewServer(b.logged(s.Handler()))
	b.line, err = slowline.New("127.0.0.1:0", b.web.Listener.Addr().String(), mbit, mbit, delay)
	if err != nil {
		t.Fatal(err)
	}
	b.link = "http://" + b.line.Addr() + "/d/key"
	t.Cleanup(func() { b.line.Close(); b.web.CloseClientConnections(); b.web.Close(); b.s.Close() })
	return b
}

// straight is for running all tests with our app on a straight line to the box.
var straight = os.Getenv("STRAIGHT") != ""

func TestMain(m *testing.M) {
	if !straight || slowline.OwnAll() {
		os.Exit(m.Run())
	}
}

func (b *box) goStraight(s *share.Server, mbit float64, delay time.Duration) {
	var err error
	if b.air, err = slowline.NewAir(mbit, delay); err != nil {
		b.t.Fatal(err)
	}
	if s.Direct, err = direct.New(b.logged(s.Straight()), func() []string { return []string{b.air.Lookup()} }); err != nil {
		b.t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Direct.Run(ctx) }()
	b.t.Cleanup(func() { stop(); <-done; b.air.Close() })
}

// moved is how many bytes went over all lines so far.
func (b *box) moved() int64 {
	down, up := b.line.Moved()
	if b.air != nil {
		return down + up + b.air.Moved()
	}
	return down + up
}

// cut breaks all ways to the box, or repairs them.
func (b *box) cut(on bool) {
	b.line.Break(on)
	if b.air != nil {
		b.air.Broken.Store(on)
	}
}

func (b *box) logged(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f := b.list.Load(); f != nil && r.URL.Path == "/v1/dir" {
			x := httptest.NewRecorder()
			h.ServeHTTP(x, r)
			(*f)(r.Header.Get(wire.HeaderDevice), r.URL.Query().Get("p"))
			maps.Copy(w.Header(), x.Header())
			w.WriteHeader(x.Code)
			w.Write(x.Body.Bytes())
			return
		}
		if r.URL.Path == "/v1/changes" || r.URL.Path == "/v1/dir" || r.URL.Path == "/v1/file" {
			h.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/v1/hello" && b.air != nil { // as if a relay had brought them
			x := httptest.NewRecorder()
			h.ServeHTTP(x, r)
			var y wire.Hello
			if json.Unmarshal(x.Body.Bytes(), &y) == nil && x.Code == 200 {
				y.Lookup = []string{b.air.Lookup()}
				json.NewEncoder(w).Encode(y)
				return
			}
		}
		if f := b.lose.Load(); f != nil && (*f)(r.Method, r.URL.Path) {
			panic(http.ErrAbortHandler)
		}
		x := &status{w, 200}
		h.ServeHTTP(x, r)
		if f := b.after.Load(); f != nil {
			(*f)(r.URL.Path)
		}
		p, _ := url.QueryUnescape(r.URL.RawQuery)
		b.mu.Lock()
		b.log = append(b.log, fmt.Sprintf("%s %s %s %d", r.Method, strings.TrimPrefix(r.URL.Path, "/v1/"), p, x.code))
		b.mu.Unlock()
	})
}

func (b *box) write(name string, data []byte) {
	b.t.Helper()
	full := filepath.Join(b.dir, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		b.t.Fatal(err)
	}
}

func (b *box) same(name string, want []byte) {
	b.t.Helper()
	got, err := os.ReadFile(filepath.Join(b.dir, name))
	if err != nil || !bytes.Equal(got, want) {
		b.t.Fatalf("on the box %s has %d bytes %.30q (%v), want %d %.30q", name, len(got), got, err, len(want), want)
	}
}

// between reads a file on the box's disk between two changes, as the box itself
// does for everybody who asks. It puts a newer file in the place of an older one
// in two steps, and in Windows there can be a tenth of a second between them.
func (b *box) between(name string) (x []byte) {
	for range 3 {
		var err error
		if x, err = os.ReadFile(filepath.Join(b.dir, name)); err == nil {
			break
		}
		r := httptest.NewRequest("GET", "/v1/stat?p=/", nil)
		r.Header.Set("Authorization", "Bearer key")
		b.s.Handler().ServeHTTP(httptest.NewRecorder(), r) // answers when nothing is half done
	}
	return x
}

func (b *box) disk(who, home string) *Disk {
	b.t.Helper()
	d, err := Connect(b.link, who, who+"-pc", home, Options{Keep: 1 << 30, Run: runOf(home)})
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { empty(d) })
	if b.air != nil {
		until(b.t, "the straight line is open", d.Straight)
	}
	return d
}

// empty ends a computer's app. The test package remembers every one until all
// tests are over, so what it has in memory goes too.
func empty(d *Disk) {
	d.Close()
	d.C.mu.Lock()
	defer d.C.mu.Unlock()
	clear(d.C.hot)
	d.C.hotLRU.Init()
}

func bg(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func noise(seed uint64, n int) []byte {
	b := make([]byte, n+8)
	r := rand.New(rand.NewPCG(seed, 1))
	for i := 0; i < n; i += 8 {
		x := r.Uint64()
		for j := range 8 {
			b[i+j] = byte(x >> (8 * j))
		}
	}
	return b[:n]
}

func readAll(t *testing.T, d *Disk, p string) []byte {
	t.Helper()
	b, err := tryRead(bg(t), d, p)
	if err != nil {
		t.Fatalf("reading %s: %v", p, err)
	}
	return b
}

func tryRead(ctx context.Context, d *Disk, p string) ([]byte, error) {
	h, err := d.Open(ctx, p, false, wire.Waiting)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	var out []byte
	buf := make([]byte, 100_000)
	for {
		n, err := h.ReadAt(ctx, buf, int64(len(out)))
		out = append(out, buf[:n]...)
		if err == io.EOF || err == nil && n < len(buf) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
	}
}

func save(t *testing.T, d *Disk, p string, data []byte) {
	t.Helper()
	if err := trySave(bg(t), d, p, data); err != nil {
		t.Fatalf("saving %s: %v", p, err)
	}
}

// trySave writes a file from the start, over an older one if it is there.
func trySave(ctx context.Context, d *Disk, p string, data []byte) error {
	h, err := d.Create(ctx, p, wire.Waiting)
	for try := 0; try < 5 && Is(err, wire.Exists); try++ {
		if h, err = d.Open(ctx, p, true, wire.Waiting); err == nil {
			err = h.Truncate(ctx, 0)
		} else if Is(err, wire.NotFound) { // somebody has just taken it away
			h, err = d.Create(ctx, p, wire.Waiting)
		}
	}
	if err != nil {
		return err
	}
	defer h.Close()
	for at := 0; at < len(data); at += 60_000 {
		if _, err := h.WriteAt(ctx, data[at:min(len(data), at+60_000)], int64(at)); err != nil {
			return err
		}
	}
	return nil
}

func sent(t *testing.T, ds ...*Disk) {
	t.Helper()
	for _, d := range ds {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second*slack)
		err := d.O.Wait(ctx)
		cancel()
		if err != nil {
			for _, x := range d.O.In("/", true) {
				t.Logf("%s: size %d high %d dirty %v sent %v pending %v flying %v known %v asked %v writers %d trouble %q", x.path, x.size, x.high, x.dirty, x.sent, x.pending, x.flying, x.known, x.asked, x.writers, x.trouble)
			}
			t.Fatalf("still sending: %+v", d.O.Sending())
		}
	}
}

func names(t *testing.T, d *Disk, p string) string {
	t.Helper()
	es, err := d.ReadDir(bg(t), p)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name)
	}
	slices.Sort(out)
	return strings.Join(out, "|")
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second * slack); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

func TestReadsAreRight(t *testing.T) {
	b := newBox(t, 4000, time.Millisecond)
	film := noise(1, 60<<20+777)
	b.write("Footage/film.mov", film)
	home := t.TempDir()
	d := b.disk("raj", home)
	d.C.hots = 12 // so most of it comes back from this computer's disk
	check := func(d *Disk, seed uint64, n int) {
		t.Helper()
		h, err := d.Open(bg(t), "/footage/FILM.mov", false, wire.Waiting)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		r := rand.New(rand.NewPCG(seed, 2))
		buf := make([]byte, 3<<20)
		for range n {
			off := r.IntN(len(film))
			k := 1 + r.IntN(1<<r.IntN(21))
			got, err := h.ReadAt(bg(t), buf[:k], int64(off))
			if want := film[off:min(len(film), off+k)]; err != nil || !bytes.Equal(buf[:got], want) {
				t.Fatalf("%d bytes at %d: got %d, %v", k, off, got, err)
			}
		}
	}
	done := make(chan bool)
	for i := range 4 {
		go func() { defer func() { done <- true }(); check(d, uint64(i), 400) }()
	}
	for range 4 {
		<-done
	}
	if !bytes.Equal(readAll(t, d, "/Footage/film.mov"), film) {
		t.Fatal("from start to end it reads differently")
	}
	// The second time nothing comes over the network, also after a restart.
	d.Close()
	d = b.disk("raj", home)
	down, _ := b.line.Moved()
	check(d, 9, 500)
	if !bytes.Equal(readAll(t, d, "/Footage/film.mov"), film) {
		t.Fatal("from this computer's disk it reads differently")
	}
	if now, _ := b.line.Moved(); now-down > 100_000 {
		t.Errorf("%d bytes came again over the network: %+v", now-down, d.C.Stats())
	}
	// Somebody damages a part on this computer's disk. It is fetched again.
	segs, _ := filepath.Glob(filepath.Join(home, "*", "parts", "*.seg"))
	d.Close()
	for _, s := range segs {
		f, _ := os.OpenFile(s, os.O_RDWR, 0)
		f.WriteAt([]byte("damage"), 1<<20)
		f.Close()
	}
	d = b.disk("raj", home)
	if !bytes.Equal(readAll(t, d, "/Footage/film.mov"), film) {
		t.Fatal("damage on this computer's disk was passed on")
	}
	// The owner changes the file while it is open.
	h, _ := d.Open(bg(t), "/Footage/film.mov", false, wire.Waiting)
	defer h.Close()
	newer := noise(2, 5<<20)
	b.write("Footage/film.mov", newer)
	d.T.Forget("/Footage/film.mov") // what the box's own watcher will do later
	d.T.dirs[fold("/Footage")].stale = true
	if !bytes.Equal(readAll(t, d, "/Footage/film.mov"), newer) {
		t.Fatal("the newer version is not shown")
	}
}

func TestSaveAndShare(t *testing.T) {
	b := newBox(t, 400, 5*time.Millisecond)
	b.write("Footage/film.mov", noise(1, 1000))
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	names(t, mia, "/Footage")
	clip := noise(3, 30<<20)
	start := time.Now()
	save(t, raj, "/Footage/clip.mov", clip)
	if d := time.Since(start); d > time.Second {
		t.Errorf("saving took %v", d)
	}
	if !bytes.Equal(readAll(t, raj, "/Footage/clip.mov"), clip) {
		t.Fatal("reading it back at once gives something else")
	}
	until(t, "mia sees it", func() bool { return names(t, mia, "/Footage") == "clip.mov|film.mov" })
	i, err := mia.Stat(bg(t), "/Footage/clip.mov")
	if err != nil || i.Size != int64(len(clip)) || !i.Arriving || i.By != "raj" {
		t.Fatalf("while it is on its way mia sees %+v, %v", i, err)
	}
	// Mia reads the end first, then everything, while it is still arriving.
	h, err := mia.Open(bg(t), "/Footage/clip.mov", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1000)
	if n, err := h.ReadAt(bg(t), buf, int64(len(clip)-1000)); err != nil || !bytes.Equal(buf[:n], clip[len(clip)-1000:]) {
		t.Fatalf("the end: %d %v", n, err)
	}
	t.Logf("mia has the end %v after raj began to save; still sending %+v", time.Since(start).Round(time.Millisecond), raj.O.Sending())
	h.Close()
	if !bytes.Equal(readAll(t, mia, "/Footage/clip.mov"), clip) {
		t.Fatal("mia reads something else")
	}
	sent(t, raj)
	b.same("Footage/clip.mov", clip)
	down, _ := b.line.Moved()
	if !bytes.Equal(readAll(t, raj, "/Footage/clip.mov"), clip) {
		t.Fatal("raj reads something else after sending")
	}
	if now, _ := b.line.Moved(); now-down > 50_000 {
		t.Errorf("raj's own file came back over the network: %d bytes", now-down)
	}
	until(t, "mia sees it complete", func() bool { i, _ := mia.Stat(bg(t), "/Footage/clip.mov"); return !i.Arriving })
}

func TestRights(t *testing.T) {
	b := newBox(t, 4000, 0)
	b.write("Footage/film.mov", []byte("film"))
	d := b.disk("raj", t.TempDir())
	ctx := bg(t)
	yours := func(what string, err error) {
		t.Helper()
		if !Is(err, wire.NotYours) {
			t.Errorf("%s: %v", what, err)
		}
	}
	_, err := d.Open(ctx, "/Footage/film.mov", true, wire.Waiting)
	yours("open for writing", err)
	h, err := d.Open(ctx, "/Footage/film.mov", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.WriteAt(ctx, []byte("x"), 0)
	yours("write", err)
	yours("change the time", h.SetTime(ctx, 5))
	h.Close()
	yours("delete", d.Remove(ctx, "/Footage/film.mov", wire.Waiting))
	yours("rename", d.Rename(ctx, "/Footage/film.mov", "/Footage/a.mov", false, wire.Waiting))
	yours("rename the folder", d.Rename(ctx, "/Footage", "/F", false, wire.Waiting))
	yours("delete the folder", d.Rmdir(ctx, "/Footage"))
	save(t, d, "/Footage/mine.mov", []byte("mine"))
	yours("rename over it", d.Rename(ctx, "/Footage/mine.mov", "/Footage/film.mov", true, wire.Waiting))
	sent(t, d)
	yours("rename over it when sent", d.Rename(ctx, "/Footage/mine.mov", "/Footage/film.mov", true, wire.Waiting))
	_, err = d.Create(ctx, "/Footage/FILM.mov", wire.Waiting)
	if !Is(err, wire.Exists) {
		t.Errorf("create over it: %v", err)
	}
	b.same("Footage/film.mov", []byte("film"))
}

// Many programs save by writing a new file and putting it in the place of the
// old one. Two people do that with the same file.
func TestSavingTheSameFile(t *testing.T) {
	b := newBox(t, 2000, 2*time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	ctx := bg(t)
	aside := make(chan Event, 9)
	mia.O.Watch(func(e Event) { aside <- e })
	safe := func(d *Disk, p, text string) {
		t.Helper()
		save(t, d, p+".tmp", []byte(text))
		if err := d.Rename(ctx, p+".tmp", p, true, wire.Waiting); err != nil {
			t.Fatal(err)
		}
	}
	see := func(d *Disk, want string) {
		t.Helper()
		if got := string(readAll(t, d, "/cut.aep")); got != want {
			t.Fatalf("reads %q, want %q", got, want)
		}
	}
	save(t, raj, "/cut.aep", []byte("one"))
	sent(t, raj)
	until(t, "mia sees it", func() bool { return names(t, mia, "/") == "cut.aep" })
	see(raj, "one")
	see(mia, "one")
	for i := range 5 { // raj saves again and again, sometimes before the last one went out
		safe(raj, "/cut.aep", fmt.Sprint("raj ", i))
		see(raj, fmt.Sprint("raj ", i))
		if i%2 == 0 {
			sent(t, raj)
		}
	}
	sent(t, raj)
	b.same("cut.aep", []byte("raj 4"))
	if got := names(t, raj, "/"); got != "cut.aep" {
		t.Fatalf("raj sees %s", got)
	}
	// Mia had opened the first version and saves now.
	safe(mia, "/cut.aep", "mia")
	sent(t, mia)
	b.same("cut.aep", []byte("raj 4"))
	b.same("cut (mia).aep", []byte("mia"))
	if e := <-aside; e != (Event{Aside, "/cut.aep", "/cut (mia).aep"}) || len(aside) > 0 {
		t.Fatalf("mia was told %v", e)
	}
	// Now she opens the newest one and saves over it, in place this time.
	until(t, "mia sees raj's", func() bool { b, _ := tryRead(ctx, mia, "/cut.aep"); return string(b) == "raj 4" })
	save(t, mia, "/cut.aep", []byte("mia again"))
	sent(t, mia)
	b.same("cut.aep", []byte("mia again"))
	// Both open it, change a few bytes in the middle, and close.
	big := noise(5, 3<<20)
	save(t, raj, "/big.prproj", big)
	sent(t, raj)
	until(t, "mia sees big", func() bool { i, err := mia.Stat(ctx, "/big.prproj"); return err == nil && !i.Arriving })
	var hs []*Handle
	for i, d := range []*Disk{raj, mia} {
		h, err := d.Open(ctx, "/big.prproj", true, wire.Waiting)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.WriteAt(ctx, []byte{byte('A' + i)}, int64(1<<20+i)); err != nil {
			t.Fatal(err)
		}
		hs = append(hs, h)
	}
	hs[0].Close()
	sent(t, raj)
	hs[1].Close()
	sent(t, mia)
	first, second := bytes.Clone(big), bytes.Clone(big)
	first[1<<20], second[1<<20+1] = 'A', 'B'
	b.same("big.prproj", first)
	b.same("big (mia).prproj", second)
}

func TestLineBreaks(t *testing.T) {
	b := newBox(t, 200, 5*time.Millisecond)
	film := noise(6, 20<<20)
	b.write("film.mov", film)
	home := t.TempDir()
	d := b.disk("raj", home)
	names(t, d, "/")
	clip := noise(7, 12<<20)
	got := make(chan error, 1)
	go func() {
		x, err := tryRead(bg(t), d, "/film.mov")
		if err == nil && !bytes.Equal(x, film) {
			err = errors.New("different")
		}
		got <- err
	}()
	save(t, d, "/clip.mov", clip)
	for range 3 {
		time.Sleep(300 * time.Millisecond)
		b.cut(true)
		time.Sleep(250 * time.Millisecond)
		if n := names(t, d, "/"); n != "clip.mov|film.mov" {
			t.Errorf("without a line the folder shows %q", n)
		}
		b.cut(false)
	}
	if err := <-got; err != nil {
		t.Errorf("reading over a bad line: %v", err)
	}
	// The computer is switched off in the middle of sending.
	left := d.O.Sending().Left
	d.Close()
	d = b.disk("raj", home)
	if !bytes.Equal(readAll(t, d, "/clip.mov"), clip) {
		t.Error("after a restart our file reads differently")
	}
	sent(t, d)
	b.same("clip.mov", clip)
	t.Logf("%d bytes were left when the computer was switched off", left)
}

// The same random actions on our disk and on a real folder must give the same
// result, and in the end the box must hold exactly that.
func TestLikeARealDisk(t *testing.T) {
	first, count := uint64(0), uint64(6)
	fmt.Sscanf(os.Getenv("SEEDS"), "%d+%d", &first, &count) // more of them now and then
	for seed := first; seed < first+count; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			likeReal(t, seed)
		})
	}
}

func likeReal(t *testing.T, seed uint64) {
	b := newBox(t, 3000, time.Millisecond)
	home, real := t.TempDir(), t.TempDir()
	d := b.disk("raj", home)
	r := rand.New(rand.NewPCG(seed, 77))
	ctx := context.Background()
	var done []string
	defer func() {
		if t.Failed() {
			t.Log(strings.Join(done[max(0, len(done)-600):], "\n"))
			b.mu.Lock()
			t.Log("BOX\n" + strings.Join(b.log, "\n"))
			b.mu.Unlock()
		}
	}()
	note := func(a ...any) {
		x := fmt.Sprint(a...)
		done = append(done, x)
		b.mu.Lock()
		b.log = append(b.log, "    "+x)
		b.mu.Unlock()
	}
	dirs := []string{"/"}
	pick := func() string {
		return strings.TrimSuffix(dirs[r.IntN(len(dirs))], "/") + "/" + string(rune('a'+r.IntN(6)))
	}
	at := func(p string) string { return filepath.Join(real, p) }
	class := func() int { return []int{wire.Waiting, wire.Background}[r.IntN(2)] }
	agree := func(what string, ours, theirs error) {
		t.Helper()
		note(what, " ", ours)
		if (ours == nil) != (theirs == nil) {
			t.Fatalf("%s: ours %v, a real disk %v", what, ours, theirs)
		}
	}
	for step := range 700 {
		p := pick()
		switch k := r.IntN(100); {
		case k < 25: // write a whole file
			data := noise(r.Uint64(), r.IntN(1<<r.IntN(22)))
			err := trySave(ctx, d, p, data)
			agree(fmt.Sprint(step, " save ", p), err, os.WriteFile(at(p), data, 0o644))
		case k < 45: // change a part of one
			h, err := d.Open(ctx, p, true, wire.Waiting)
			f, err2 := os.OpenFile(at(p), os.O_RDWR, 0)
			agree(fmt.Sprint(step, " open ", p), err, err2)
			if err != nil {
				break
			}
			for range 1 + r.IntN(4) {
				if r.IntN(4) == 0 {
					size := int64(r.IntN(2 << 20))
					agree(fmt.Sprint(step, " truncate ", p), h.Truncate(ctx, size), f.Truncate(size))
					continue
				}
				off, data := int64(r.IntN(2<<20)), noise(r.Uint64(), 1+r.IntN(200_000))
				_, err := h.WriteAt(ctx, data, off)
				_, err2 := f.WriteAt(data, off)
				agree(fmt.Sprint(step, " write ", p), err, err2)
			}
			h.Close()
			f.Close()
		case k < 65: // read one
			got, err := tryRead(ctx, d, p)
			want, err2 := os.ReadFile(at(p))
			agree(fmt.Sprint(step, " read ", p), err, err2)
			if !bytes.Equal(got, want) {
				t.Fatalf("%d read %s: %d bytes, want %d", step, p, len(got), len(want))
			}
		case k < 75:
			err := d.Remove(ctx, p, class())
			fi, err2 := os.Stat(at(p))
			if err2 == nil && fi.IsDir() {
				err2 = errors.New("a folder")
			} else {
				err2 = os.Remove(at(p))
			}
			agree(fmt.Sprint(step, " delete ", p), err, err2)
		case k < 90:
			q := pick()
			if q == p || strings.HasPrefix(q, p+"/") {
				break
			}
			from, err2 := os.Stat(at(p))
			if to, err := os.Stat(at(q)); err2 == nil && err == nil && (from.IsDir() || to.IsDir()) {
				err2 = errors.New("in the way")
			} else if err2 == nil {
				err2 = os.Rename(at(p), at(q))
			}
			err := d.Rename(ctx, p, q, err2 == nil && !from.IsDir(), class())
			agree(fmt.Sprint(step, " rename ", p, " to ", q), err, err2)
			if err == nil && from.IsDir() {
				for i, x := range dirs {
					if x == p || strings.HasPrefix(x, p+"/") {
						dirs[i] = q + x[len(p):]
					}
				}
			}
		case k < 95:
			err := d.Mkdir(ctx, p)
			agree(fmt.Sprint(step, " mkdir ", p), err, os.Mkdir(at(p), 0o755))
			if err == nil {
				dirs = append(dirs, p)
			}
		case k < 97 && len(dirs) > 1:
			i := 1 + r.IntN(len(dirs)-1)
			err := d.Rmdir(ctx, dirs[i])
			agree(fmt.Sprint(step, " rmdir ", dirs[i]), err, os.Remove(at(dirs[i])))
			if err == nil {
				dirs = slices.Delete(dirs, i, i+1)
			}
		case k < 98:
			note("sleep")
			time.Sleep(time.Duration(r.IntN(700)) * time.Millisecond)
		case k < 99:
			note("break the line")
			b.cut(true)
			b.cut(false)
			time.Sleep(20 * time.Millisecond)
		default:
			if r.IntN(2) == 0 {
				note("restart")
				d.Close()
			} else {
				crash(d, r.IntN(2) == 0)
				note("crash")
			}
			d = b.disk("raj", home)
		}
		if t.Failed() {
			return
		}
	}
	list := func(root string) string {
		var out []string
		filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
			rel, _ := filepath.Rel(root, p)
			if rel == ".piccolo" {
				return filepath.SkipDir
			}
			if e.IsDir() {
				out = append(out, rel+"/")
				return nil
			}
			x, _ := os.ReadFile(p)
			out = append(out, fmt.Sprintf("%s %d %x", rel, len(x), sum(x)))
			return nil
		})
		return strings.Join(out, "\n")
	}
	sent(t, d)
	if ours, theirs := list(b.dir), list(real); ours != theirs {
		a, b := strings.Split(ours, "\n"), strings.Split(theirs, "\n")
		for _, x := range a {
			if !slices.Contains(b, x) {
				t.Errorf("end %s: ours has this and a real disk does not", x)
			}
		}
		for _, x := range b {
			if !slices.Contains(a, x) {
				t.Errorf("end %s: a real disk has this and ours does not", x)
			}
		}
	}
}

// killed ends the app at once, whatever programs are doing.
func killed(d *Disk) {
	d.O.mu.Lock()
	open := slices.Collect(maps.Values(d.O.drafts))
	clear(d.O.drafts) // so nothing is saved now
	d.O.mu.Unlock()
	empty(d)
	os.Remove(filepath.Join(d.O.dir, "ended")) // it has not ended in good order
	for _, x := range open {                   // a program that has ended has no files open
		x.mu.Lock()
		if x.f != nil {
			x.f.Close()
		}
		x.mu.Unlock()
	}
}

// crash ends the app as soon as everything that was written is meant to be
// safe, or with a power cut also everything that the computer's disk was not
// asked to keep safe.
func crash(d *Disk, power bool) {
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		safe := true
		d.O.mu.Lock()
		for _, x := range d.O.drafts {
			x.mu.Lock()
			safe = safe && x.safe == x.edits
			x.mu.Unlock()
		}
		d.O.mu.Unlock()
		if safe {
			break
		}
	}
	killed(d)
	if !power {
		return
	}
	loose, _ := filepath.Glob(filepath.Join(d.O.dir, "*.now"))
	for i, name := range loose {
		if i%2 == 0 {
			os.Remove(name)
		} else {
			os.Truncate(name, 0)
		}
	}
}

func sum(b []byte) (h uint32) {
	for _, x := range b {
		h = h*16777619 ^ uint32(x)
	}
	return
}

// A program that writes a film for a while goes back at the end and fills in
// the beginning. Whoever has looked at it meanwhile must not keep the old one.
func TestBeginningComesLast(t *testing.T) {
	b := newBox(t, 4000, time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	ctx := bg(t)
	film := noise(5, 6<<20)
	h, err := raj.Create(ctx, "/render.mov", wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	early := bytes.Clone(film)
	copy(early, "size not known yet")
	for at := 0; at < len(film); at += 1 << 20 {
		if _, err := h.WriteAt(ctx, early[at:min(len(film), at+1<<20)], int64(at)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	until(t, "mia sees it growing", func() bool { i, err := mia.Stat(ctx, "/render.mov"); return err == nil && i.Growing && i.Size > 1<<20 })
	m, err := mia.Open(ctx, "/render.mov", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	head := make([]byte, 100)
	see := func() string {
		if _, err := m.ReadAt(ctx, head, 0); err != nil {
			t.Fatal(err)
		}
		return string(head)
	}
	if see() != string(early[:100]) {
		t.Fatalf("mia sees %q", head)
	}
	for what, err := range map[string]error{
		"change": func() error { _, err := mia.Open(ctx, "/render.mov", true, wire.Waiting); return err }(), // it does not wait: that may take hours
		"delete": mia.Remove(ctx, "/render.mov", wire.Waiting),
		"rename": mia.Rename(ctx, "/render.mov", "/other.mov", false, wire.Waiting),
	} {
		if !Is(err, wire.Busy) {
			t.Errorf("mia may %s it while raj's program is writing it: %v", what, err)
		}
	}
	if !mia.InUse(ctx, "/render.mov") {
		t.Error("nobody seems to be writing it")
	}
	if _, err := h.WriteAt(ctx, film[:18], 0); err != nil {
		t.Fatal(err)
	}
	h.Close()
	sent(t, raj)
	until(t, "mia sees the new beginning in the file she has open", func() bool { return see() == string(film[:100]) })
	if !bytes.Equal(readAll(t, mia, "/render.mov"), film) {
		t.Fatal("mia reads something else")
	}
	b.same("render.mov", film)
}

// Two readers can know a growing file at different lengths.
func TestGrownWhileAsking(t *testing.T) {
	c := &Cache{wants: map[blockID]*want{}}
	short := &File{Path: "/a", Ver: "u1", Size: 100, Growing: true}
	long := &File{Path: "/a", Ver: "u1", Size: 3*blockSize + 7, Growing: true}
	a := c.wantLocked(short, 0, wire.Waiting, nil)
	for n := range int64(4) {
		c.wantLocked(long, n, wire.Waiting, nil)
	}
	if a.length() != blockSize {
		t.Fatalf("it asks for %d bytes", a.length())
	}
	if run := c.runLocked(a, 8); len(run) != 4 {
		t.Fatalf("it asks for %d parts at once", len(run))
	}
	b := c.wantLocked(short, 0, wire.Waiting, nil)
	if b != a {
		t.Fatal("it asks twice")
	}
	c = &Cache{wants: map[blockID]*want{}}
	a = c.wantLocked(short, 0, wire.Waiting, nil)
	c.wantLocked(long, 1, wire.Waiting, nil)
	if run := c.runLocked(a, 8); len(run) != 1 {
		t.Fatal("the second part would be taken from the wrong place")
	}
	a.flying = true
	if b = c.wantLocked(long, 0, wire.Waiting, nil); b == a || b.length() != blockSize {
		t.Fatal("the longer one gets the shorter answer")
	}
}

// Somebody waits for the end of a file, and a shorter version of it comes first.
// The line is so slow that the longer one still needs two seconds.
func TestShorterWhileReading(t *testing.T) {
	b := newBox(t, 8, 5*time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	ctx := bg(t)
	long, short := noise(1, 3<<20), noise(2, 5000)
	save(t, raj, "/plan.psd", long)
	until(t, "mia sees it arriving", func() bool {
		i, err := mia.Stat(ctx, "/plan.psd")
		return err == nil && i.Size == int64(len(long)) && i.Arriving
	})
	h, err := mia.Open(ctx, "/plan.psd", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	save(t, raj, "/plan.psd", short)
	start := time.Now()
	buf := make([]byte, 200_000)
	if n, err := h.ReadAt(ctx, buf, 2_900_000); n != 0 || err != io.EOF {
		t.Errorf("behind the new end she reads %d bytes, %v", n, err)
	}
	if n, err := h.ReadAt(ctx, buf, 0); !bytes.Equal(buf[:n], short) || err != nil && err != io.EOF {
		t.Errorf("she reads %d bytes, %v", n, err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("that took %v", d)
	}
	sent(t, raj)
	b.same("plan.psd", short)
}

// What is still arriving can be read, but not changed in place. If it is a
// matter of a moment, the program waits instead of getting an error. The big one
// is on its way for three seconds.
// Somebody copies ten films in, and a small file after them. A colleague does
// not have to wait for the films to open the last one of them, or the small
// file, and the first film is complete long before the last.
func TestWhoGoesFirst(t *testing.T) {
	for try := 1; !whoGoesFirst(t); try++ { // a busy disk can hold it up now and then
		if try == 3 {
			t.Fatal("too slow")
		}
	}
}

func whoGoesFirst(t *testing.T) bool {
	b := newBox(t, 30, 10*time.Millisecond)
	x, y := b.disk("Anna", t.TempDir()), b.disk("Raj", t.TempDir())
	ctx := bg(t)
	film := noise(1, 4<<20)
	start := time.Now()
	for i := range 10 {
		save(t, x, fmt.Sprintf("/%d.mov", i), film)
	}
	save(t, x, "/notes.txt", []byte("small"))
	there := func(end string) bool {
		all, _ := y.ReadDir(ctx, "/")
		return slices.ContainsFunc(all, func(e wire.Entry) bool { return strings.HasSuffix(e.Name, end) && !e.Arriving })
	}
	until(t, "the small file is there", func() bool { return there(".txt") })
	small := time.Since(start)
	var h *Handle
	until(t, "the last film can be opened", func() bool { h, _ = y.Open(ctx, "/9.mov", false, wire.Waiting); return h != nil })
	defer h.Close()
	at, buf := time.Now(), make([]byte, 1000)
	if _, err := h.ReadAt(ctx, buf, 1<<20+500_000); err != nil || !bytes.Equal(buf, film[1<<20+500_000:][:1000]) {
		t.Fatalf("the last film: wrong bytes, %v", err)
	}
	jump := time.Since(at)
	until(t, "one of the films is there", func() bool { return there(".mov") })
	first := time.Since(start)
	sent(t, x)
	all := time.Since(start)
	t.Logf("the small file after %v, a jump into the last film %v, the first film after %v, all after %v", small, jump, first, all)
	return small < all/4 && jump < all/4 && first < all/2
}

func TestChangeWhatIsArriving(t *testing.T) {
	b := newBox(t, 100, 5*time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	ctx := bg(t)
	small, big := noise(1, 300_000), noise(2, 36<<20)
	for name, data := range map[string][]byte{"/small.aep": small, "/big.mov": big} {
		save(t, raj, name, data)
		until(t, "mia sees it arriving", func() bool { i, err := mia.Stat(ctx, name); return err == nil && i.Arriving })
	}
	h, err := mia.Open(ctx, "/small.aep", true, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt(ctx, []byte("mia"), 100); err != nil {
		t.Fatal(err)
	}
	h.Close()
	start := time.Now()
	if _, err := mia.Open(ctx, "/big.mov", true, wire.Background); !Is(err, wire.Busy) || time.Since(start) > time.Second {
		t.Fatalf("after %v: %v", time.Since(start), err)
	}
	sent(t, raj, mia)
	copy(small[100:], "mia")
	b.same("small.aep", small)
	b.same("big.mov", big)
}

// Programs save a file in different ways. If somebody else has saved it since
// it was opened, all of them must leave that one alone, and put theirs next to
// it. That goes on for as long as the program does not open the other one.
func TestSavingLikePrograms(t *testing.T) {
	const doc, tmp, bak = "/scene.aep", "/scene.aep.tmp", "/scene.aep.bak"
	older := func(err error) error { // it may be missing, because the other program is saving too
		if Is(err, wire.NotFound) {
			return nil
		}
		return err
	}
	ways := map[string]func(ctx context.Context, d *Disk) error{
		"replace": func(ctx context.Context, d *Disk) error {
			return d.Rename(ctx, tmp, doc, true, wire.Waiting)
		},
		"backup": func(ctx context.Context, d *Disk) error {
			return cmp.Or(
				older(d.Rename(ctx, doc, bak, true, wire.Waiting)),
				d.Rename(ctx, tmp, doc, false, wire.Waiting),
				older(d.Remove(ctx, bak, wire.Waiting)))
		},
		"backup kept": func(ctx context.Context, d *Disk) error {
			return cmp.Or(
				older(d.Rename(ctx, doc, bak, true, wire.Waiting)),
				d.Rename(ctx, tmp, doc, false, wire.Waiting))
		},
		"delete": func(ctx context.Context, d *Disk) error {
			return cmp.Or(
				older(d.Remove(ctx, doc, wire.Waiting)),
				d.Rename(ctx, tmp, doc, false, wire.Waiting))
		},
	}
	for name, put := range ways {
		for _, pause := range []time.Duration{0, 700 * time.Millisecond} { // the new file is still here, or on the box already
			t.Run(fmt.Sprint(name, " ", pause), func(t *testing.T) {
				t.Parallel()
				b := newBox(t, 3000, 5*time.Millisecond)
				raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
				ctx := bg(t)
				defer func() {
					if t.Failed() {
						b.mu.Lock()
						t.Log("BOX\n" + strings.Join(b.log, "\n"))
						b.mu.Unlock()
					}
				}()
				write := func(d *Disk, text string) {
					t.Helper()
					save(t, d, tmp, []byte(text))
					time.Sleep(pause)
					err := put(ctx, d)
					if Is(err, wire.Exists) {
						// Both saved within a few milliseconds: his program had just taken the
						// old one away when hers wanted to. Hers says so, and she saves again.
						err = put(ctx, d)
					}
					if err != nil {
						t.Fatalf("saving %q: %v", text, err)
					}
				}
				save(t, raj, doc, []byte("start"))
				sent(t, raj)
				until(t, "mia sees it", func() bool { return names(t, mia, "/") == "scene.aep" })
				for _, d := range []*Disk{raj, mia} {
					if got := string(readAll(t, d, doc)); got != "start" {
						t.Fatal(got)
					}
				}
				write(raj, "raj 1")
				if pause > 0 { // or she has not even heard of it
					sent(t, raj)
					until(t, "she could see his", func() bool { e, ok := mia.T.Known(doc); return ok && e.Size == 5 && e.By == "raj" && e.Ver != "" })
				}
				write(mia, "mia 1")
				sent(t, raj, mia)
				write(mia, "mia 2")
				sent(t, mia)
				his, hers := "scene.aep", "scene (mia).aep"
				if names(t, raj, "/") != names(t, mia, "/") {
					until(t, "both see the same", func() bool { return names(t, raj, "/") == names(t, mia, "/") })
				}
				if strings.Contains(names(t, mia, "/"), "(raj)") {
					his, hers = "scene (raj).aep", "scene.aep" // she was faster
				}
				b.same(his, []byte("raj 1"))
				b.same(hers, []byte("mia 2"))
				want := []string{his, hers}
				slices.Sort(want)
				docs := func(d *Disk) string { // without the backups
					all := strings.Split(names(t, d, "/"), "|")
					return strings.Join(slices.DeleteFunc(all, func(x string) bool { return strings.HasSuffix(x, ".bak") }), "|")
				}
				time.Sleep(vacancy)
				for who, d := range map[string]*Disk{"raj": raj, "mia": mia} {
					until(t, who+" sees them", func() bool { return docs(d) == strings.Join(want, "|") })
					if got := string(readAll(t, d, "/"+his)); got != "raj 1" {
						t.Errorf("%s reads %q", who, got)
					}
				}
				// Now she has opened his, and may save over it.
				write(mia, "mia 3")
				sent(t, mia)
				b.same("scene.aep", []byte("mia 3"))
			})
		}
	}
}

// Somebody copies far more to the disk than this computer has room for. It
// only gets slower, and this computer never fills up.
func TestLittleRoom(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	home := t.TempDir()
	const all = 90 << 20 // as if this were the free part of the computer's disk
	var most atomic.Int64
	used := func() (n int64) {
		filepath.WalkDir(home, func(p string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				if i, err := os.Lstat(p); err == nil { // the listing is late in Windows
					n += i.Size()
				}
			}
			return nil
		})
		if n > most.Load() {
			most.Store(n)
		}
		return n
	}
	d, err := Connect(b.link, "raj", "raj-pc", home, Options{Keep: 1 << 30, Free: func() int64 { return all - used() }})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	const files, size = 24, 12 << 20
	began := time.Now()
	for i := range files {
		save(t, d, fmt.Sprintf("/part %d.mov", i), noise(uint64(i), size))
	}
	if d := time.Since(began); d < 2*time.Second {
		t.Fatalf("288 MB fit within %v although there is room for 60 and the line takes 6 s", d)
	}
	sent(t, d)
	for i := range files {
		b.same(fmt.Sprintf("part %d.mov", i), noise(uint64(i), size))
	}
	if m := most.Load(); m > all*2/3+size {
		t.Fatalf("%d MB were in use here", m>>20)
	}
	// One file that can never fit is refused at once.
	h, err := d.Create(bg(t), "/huge.mov", wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Truncate(bg(t), 2*all); !errors.Is(err, ErrFull) {
		t.Fatalf("a file that cannot fit: %v", err)
	}
	// Without saying so before, it ends when the room does, and what fits stays.
	began = time.Now()
	for at := int64(0); err == nil; at += 1 << 20 {
		_, err = h.WriteAt(bg(t), noise(9, 1<<20), at)
	}
	if !errors.Is(err, ErrFull) || time.Since(began) > 5*time.Second {
		t.Fatalf("a file that cannot fit ends with %v after %v", err, time.Since(began))
	}
	h.Close()
	if err := d.Remove(bg(t), "/huge.mov", wire.Waiting); err != nil {
		t.Fatal(err)
	}
	save(t, d, "/after.txt", []byte("there is room again"))
	// What is read is kept again, as soon as the huge file has gone.
	until(t, "something is kept", func() bool { readAll(t, d, "/part 1.mov"); return d.C.Size() > 0 })
}

// Somebody copies a folder with many small files. All of them arrive, and the
// box does not have to talk about all of them at the same time.
func TestManySmallFiles(t *testing.T) {
	b := newBox(t, 400, 2*time.Millisecond)
	var open, most atomic.Int32
	h := b.web.Config.Handler
	b.web.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/changes" {
			most.Store(max(most.Load(), open.Add(1)))
			defer open.Add(-1)
		}
		h.ServeHTTP(w, r)
	})
	d := b.disk("raj", t.TempDir())
	if err := d.Mkdir(bg(t), "/Stills"); err != nil {
		t.Fatal(err)
	}
	n := 2000
	if runtime.GOOS == "windows" {
		n = 500 // it looks for viruses in each of them, also in those of the stand-in for the box
	}
	start := time.Now()
	for i := range n {
		save(t, d, fmt.Sprintf("/Stills/%04d.jpg", i), fmt.Appendf(nil, "picture %d", i))
	}
	here := time.Since(start)
	save(t, d, "/cut.aep", []byte("the cut"))
	there := func(p string) func() bool {
		return func() bool { _, err := os.Stat(filepath.Join(b.dir, p)); return err == nil }
	}
	// It goes on, however slow the disk of a busy computer is, and something else
	// that somebody saves meanwhile does not have to wait for ever.
	for i := n / 5; i < n; i += n / 5 {
		until(t, fmt.Sprintf("%d pictures to arrive", i), there(fmt.Sprintf("Stills/%04d.jpg", i)))
	}
	until(t, "the cut to arrive", there("cut.aep"))
	sent(t, d)
	t.Logf("saved here in %v, on the box after %v, at most %d requests at a time", here, time.Since(start), most.Load())
	if most.Load() > 60 {
		t.Errorf("%d requests at a time", most.Load())
	}
	all, err := os.ReadDir(filepath.Join(b.dir, "Stills"))
	if err != nil || len(all) != n {
		t.Fatalf("%d files arrived (%v)", len(all), err)
	}
	for _, i := range []int{0, n / 3, n - 1} {
		b.same(fmt.Sprintf("Stills/%04d.jpg", i), fmt.Appendf(nil, "picture %d", i))
	}
}

// Raj overwrites a file that is still being sent, and Mia moves what has
// arrived of it. The newer content comes to its place, and nothing that will
// never be complete stays where Mia put it.
func TestOlderUploadGoes(t *testing.T) {
	b := newBox(t, 8, time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	save(t, raj, "/e.mov", noise(1, 3<<20)) // takes three seconds
	until(t, "mia sees it", func() bool { return names(t, mia, "/") == "e.mov" })
	d := raj.O.At("/e.mov")
	until(t, "a part is on its way", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return slices.Contains(slices.Collect(maps.Values(d.flying)), true)
	})
	h, err := raj.Open(bg(t), "/e.mov", true, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Truncate(bg(t), 0); err != nil {
		t.Fatal(err)
	}
	if err := mia.Rename(bg(t), "/e.mov", "/d.mov", false, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.saving = true // his computer's own disk is so slow that the file is on the box first
	d.mu.Unlock()
	if _, err := h.WriteAt(bg(t), []byte("newer"), 0); err != nil {
		t.Fatal(err)
	}
	h.Close()
	sent(t, raj, mia)
	b.same("e.mov", []byte("newer"))
	until(t, "both see only that", func() bool { return names(t, mia, "/") == "e.mov" && names(t, raj, "/") == "e.mov" })
	until(t, "nothing is left of the older one", func() bool {
		left, _ := os.ReadDir(filepath.Join(b.dir, ".piccolo/arriving"))
		return len(left) == 0
	})
}

// Many disks allow 255 bytes in a name, and an Indian letter has three. A file
// that could never arrive must be refused at once, and "(mia)" must still fit.
func TestLongNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for the box is on a disk that takes them")
	}
	b := newBox(t, 2000, time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	ctx := bg(t)
	fits, not := strings.Repeat("क", 83)+".mov.x", strings.Repeat("क", 86)
	save(t, raj, "/"+fits, []byte("one"))
	if _, err := raj.Create(ctx, "/"+not, wire.Waiting); !Is(err, wire.Long) {
		t.Errorf("creating a file with a name that does not fit: %v", err)
	}
	if err := raj.Mkdir(ctx, "/"+not); !Is(err, wire.Long) {
		t.Errorf("a folder with such a name: %v", err)
	}
	if err := raj.Rename(ctx, "/"+fits, "/"+not, false, wire.Waiting); !Is(err, wire.Long) {
		t.Errorf("renaming to such a name: %v", err)
	}
	sent(t, raj)
	b.same(fits, []byte("one"))
	until(t, "mia sees it", func() bool { return names(t, mia, "/") == fits })
	readAll(t, mia, "/"+fits)
	aside := make(chan Event, 9)
	mia.O.Watch(func(e Event) { aside <- e })
	for _, d := range []*Disk{raj, mia} { // both swap it for a new one, as programs do
		save(t, d, "/t.tmp", []byte(d.O.me))
		if err := d.Rename(ctx, "/t.tmp", "/"+fits, true, wire.Waiting); err != nil {
			t.Fatal(err)
		}
		sent(t, d)
	}
	e := <-aside
	b.same(fits, []byte("raj"))
	b.same(e.To, []byte("mia"))
	if name := e.To[1:]; len(name) > 255 || !strings.HasSuffix(name, " (mia).x") || !strings.HasPrefix(name, strings.Repeat("क", 80)) {
		t.Errorf("hers is called %q", name)
	}
}

// A computer's clock was a year ahead, and somebody corrects it while a file is
// on its way.
func TestClockSetBack(t *testing.T) {
	b := newBox(t, 40, time.Millisecond)
	home, text := t.TempDir(), noise(9, 8<<20)
	d := b.disk("raj", home)
	d.O.count.Add(int64(365 * 24 * time.Hour))
	save(t, d, "/a.mov", text)
	until(t, "the first parts arrive", func() bool { return d.O.Sending().Left < 6<<20 })
	d.Close()
	d = b.disk("raj", home)
	if n := d.O.Sending().Files; n != 1 {
		t.Fatalf("%d files are on their way", n)
	}
	sent(t, d)
	b.same("a.mov", text)
}

// kept is what raj's app keeps of files that were not sent yet, by kind.
func kept(t *testing.T, home, kind string) []string {
	t.Helper()
	all, err := filepath.Glob(filepath.Join(home, "*", "sending", "*."+kind))
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// Something of a file that was not sent yet cannot be read in the moment the
// app starts: its content, its newest note, or an older one. The file stays as
// it is, counts as unsent, and goes out after the next start.
func TestHeldAtTheStart(t *testing.T) {
	for _, what := range []string{"data", "newest", "older"} {
		t.Run(what, func(t *testing.T) {
			b := newBox(t, 400, time.Millisecond)
			home := t.TempDir()
			d := b.disk("raj", home)
			names(t, d, "/")
			b.cut(true)
			save(t, d, "/cut.aep", []byte("the first half"))
			settled(t, d, "/cut.aep")
			older := kept(t, home, "json")[0]
			text, err := os.ReadFile(older)
			if err != nil {
				t.Fatal(err)
			}
			save(t, d, "/cut.aep", []byte("the first half and the second half"))
			d.Close()
			b.cut(false)
			newest := kept(t, home, "json")
			if err := os.WriteFile(older, text, 0o600); err != nil { // as if it could not be deleted
				t.Fatal(err)
			}
			free := hold(t, map[string][]string{"data": kept(t, home, "data"), "newest": newest, "older": {older}}[what]...)
			d = b.disk("raj", home)
			if n := d.O.Sending().Files; n != 1 {
				t.Errorf("%d files are still to be sent", n)
			}
			d.Close()
			free()
			sent(t, b.disk("raj", home))
			b.same("cut.aep", []byte("the first half and the second half"))
		})
	}
}

// Somebody has the note about a file open in the moment the app ends, so that
// nothing can take its place.
func TestHeldAtTheEnd(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	home := t.TempDir()
	d := b.disk("raj", home)
	names(t, d, "/")
	b.cut(true)
	save(t, d, "/cut.aep", []byte("the first half"))
	until(t, "it is noted", func() bool { return len(kept(t, home, "json")) == 1 })
	time.Sleep(400 * time.Millisecond)
	note := kept(t, home, "json")[0]
	if err := os.Rename(note, note+"-aside"); err != nil { // a folder in its place has the same effect
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(note, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	save(t, d, "/cut.aep", []byte("the first half and the second half"))
	d.Close()
	if err := errors.Join(os.RemoveAll(note), os.Rename(note+"-aside", note)); err != nil {
		t.Fatal(err)
	}
	b.cut(false)
	sent(t, b.disk("raj", home))
	b.same("cut.aep", []byte("the first half and the second half"))
}

// What is deleted while somebody has it open goes as soon as that ends.
func TestRemoveHeld(t *testing.T) {
	name := filepath.Join(t.TempDir(), "held")
	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	remove(name)
	time.Sleep(100 * time.Millisecond)
	f.Close()
	until(t, "it is gone", func() bool { _, err := os.Lstat(name); return errors.Is(err, fs.ErrNotExist) })
}

// TestNoGapToWaitFor sends a file of a few MB. Its end goes out before the
// middle, and the box does not wait for the middle before it takes the end.
func TestNoGapToWaitFor(t *testing.T) {
	b := newBox(t, 60, 10*time.Millisecond)
	d := b.disk("raj", t.TempDir())
	names(t, d, "/")
	for _, mb := range []int{4, 5, 8} {
		data, name := noise(uint64(mb), mb<<20), fmt.Sprintf("photo %d.psd", mb)
		began := time.Now()
		save(t, d, "/"+name, data)
		sent(t, d)
		took, line := time.Since(began).Round(10*time.Millisecond), time.Duration(mb<<20*8/60)*time.Microsecond
		if t.Logf("%d MB: %v, the line alone needs %v", mb, took, line.Round(10*time.Millisecond)); took > line+1700*time.Millisecond {
			t.Error("that is too long")
		}
		b.same(name, data)
	}
}

// A program changes a part that still waits for its turn behind other files.
// It goes out once, with the change.
func TestChangedWhileItWaits(t *testing.T) {
	b := newBox(t, 16, time.Millisecond)
	d := b.disk("raj", t.TempDir())
	names(t, d, "/")
	for i := range 4 {
		save(t, d, fmt.Sprintf("/small %d.mov", i), noise(uint64(i), 2<<20))
	}
	film := noise(9, 5<<20)
	save(t, d, "/film.mov", film)
	x := d.O.At("/film.mov")
	until(t, "a part of it waits", func() bool { x.mu.Lock(); defer x.mu.Unlock(); out, ok := x.flying[1]; return ok && !out })
	h, err := d.Open(bg(t), "/film.mov", true, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	copy(film[partSize+100:], "the change")
	if _, err := h.WriteAt(bg(t), []byte("the change"), partSize+100); err != nil {
		t.Fatal(err)
	}
	h.Close()
	sent(t, d)
	b.same("film.mov", film)
	d.O.mu.Lock()
	defer d.O.mu.Unlock()
	if d.O.sentUp != 13<<20 {
		t.Errorf("%d bytes went out for %d", d.O.sentUp, 13<<20)
	}
}

// Two versions of a file are waiting at the start, because the first one could
// not be read in the session in which the second one was saved. Both arrive, and
// until then the newest is the one to be seen.
func TestTwoWaiting(t *testing.T) {
	b := newBox(t, 8, time.Millisecond)
	home, one, two := t.TempDir(), noise(1, 1<<20), noise(2, 1<<20)
	d := b.disk("raj", home)
	names(t, d, "/")
	b.cut(true)
	save(t, d, "/cut.aep", one)
	until(t, "it is noted", func() bool { return len(kept(t, home, "json")) == 1 })
	d.Close()
	b.cut(false)
	free := hold(t, kept(t, home, "data")...)
	d = b.disk("raj", home)
	names(t, d, "/")
	b.cut(true)
	save(t, d, "/cut.aep", two)
	until(t, "both are noted", func() bool { return len(kept(t, home, "json")) == 2 })
	d.Close()
	b.cut(false)
	free()
	d = b.disk("raj", home)
	if !bytes.Equal(readAll(t, d, "/cut.aep"), two) {
		t.Error("they do not see the newest one")
	}
	sent(t, d)
	until(t, "both are there", func() bool { return names(t, d, "/") == "cut (raj).aep|cut.aep" })
	x, y := readAll(t, d, "/cut.aep"), readAll(t, d, "/cut (raj).aep")
	if !bytes.Equal(x, one) {
		x, y = y, x
	}
	if !bytes.Equal(x, one) || !bytes.Equal(y, two) {
		t.Errorf("the box has something else: %x… and %x…", x[:min(8, len(x))], y[:min(8, len(y))])
	}
}

// settled waits until all that is known about an unsent file is written down.
func settled(t *testing.T, d *Disk, p string) {
	t.Helper()
	x := d.O.At(p)
	until(t, "it is noted", func() bool {
		x.mu.Lock()
		defer x.mu.Unlock()
		return x.safe == x.edits && x.noted.IsZero()
	})
}

// Without a line the app tries again and again. That does not keep this
// computer's disk busy.
func TestNothingToNote(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	d := b.disk("raj", t.TempDir())
	names(t, d, "/")
	b.cut(true)
	save(t, d, "/doc.aep", noise(1, 1000))
	time.Sleep(700 * time.Millisecond)
	settled(t, d, "/doc.aep")
	x := d.O.At("/doc.aep")
	x.mu.Lock()
	was, told := x.numbers, x.told
	x.mu.Unlock()
	if !told {
		t.Fatal("it has not tried yet")
	}
	time.Sleep(4 * time.Second)
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.numbers > was {
		t.Errorf("%d more notes, and nothing has changed", x.numbers-was)
	}
}
