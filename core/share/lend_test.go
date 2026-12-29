package share

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/films"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

func init() { KeepFree = 0 }

// wants asks for a film as our app does on the computer with this name.
func (d *disk) wants(pc string, room int) string {
	d.t.Helper()
	var l wire.Landed
	d.must("", "POST", fmt.Sprint("/v1/film?room=", room), nil, &l, wire.HeaderDevice, pc)
	if l.Path != "" && l.Ver != d.stat(l.Path).Ver {
		d.t.Errorf("%s: %+v, want %+v", l.Path, l.Entry, d.stat(l.Path))
	}
	return l.Path
}

// still says that a computer is at work on a film, and returns where that is now.
func (d *disk) still(pc, p, ver string, extra ...string) string {
	d.t.Helper()
	var l wire.Landed
	if _, code := d.do("POST", "/v1/film?p="+q(p)+"&v="+ver+strings.Join(extra, ""), nil, &l, wire.HeaderDevice, pc); code != "" {
		return code
	}
	return l.Path
}

// long has the box believe that all loans have run out.
func (d *disk) long() {
	d.s.pairs.mu.Lock()
	defer d.s.pairs.mu.Unlock()
	for k, x := range d.s.pairs.loans {
		x.until = time.Now().Add(-time.Second)
		d.s.pairs.loans[k] = x
	}
}

const owners = "/Footage/Day 1/A001.mov"

// The box names films that need a small copy: those that were added last come first, and
// the owner's come last. Two computers do not get the same one.
func TestLend(t *testing.T) {
	d := newDisk(t)
	for _, p := range []string{"/W", "/W/Proxy", "/V", "/V/Proxy"} {
		d.mkdir(p)
	}
	d.add("/W/old.mp4", "1")
	d.add("/W/big.mp4", strings.Repeat("1", 200))
	d.add("/V/new.mp4", "333")
	d.add("/V/has.mp4", "4444")
	d.add("/V/Proxy/has.mov", "their own")
	d.add("/V/clip.R3D", "no program of ours can read it")
	d.add("/V/last.mp4", "55555")
	for rel, h := range map[string]int{"W/old.mp4": 9, "W/big.mp4": 8, "V/new.mp4": 7, "V/has.mp4": 6, "V/clip.R3D": 5} {
		d.earlier(rel, time.Duration(h)*time.Hour)
	}
	if got := d.wants("a", 1000); got != "" {
		t.Errorf("%s, before the box has looked", got)
	}
	d.settle()
	ask := func(want ...string) {
		t.Helper()
		for i, w := range want {
			if got := d.wants(string(rune('a'+i)), 100); got != w {
				t.Errorf("%c gets %q, want %q", 'a'+i, got, w)
			}
		}
	}
	ask("/V/new.mp4", "/W/old.mp4", owners, "")
	ask("") // not even the computer that has it, because its copy may be on the way
	if got := d.wants("d", 200); got != "/W/big.mp4" {
		t.Errorf("with more room: %q", got)
	}
	if got := d.wants("e", 0); got != "" {
		t.Errorf("without room: %q", got)
	}
	d.long()
	if got := d.wants("e", 1000); got != "/V/new.mp4" {
		t.Errorf("a has not been heard of: %q", got)
	}
	d.earlier("V/last.mp4", 59*time.Minute)
	d.settle()
	if got := d.wants("f", 1000); got != "/W/big.mp4" {
		t.Errorf("not yet the last one: %q", got)
	}
	d.earlier("V/last.mp4", 2*time.Minute)
	d.settle()
	if got := d.wants("f", 1000); got != "/V/last.mp4" {
		t.Errorf("its own computer has had an hour: %q", got)
	}

	// It is the same for a film that a program has changed a little, as long as nobody has
	// made a small copy of what it is now.
	d.add("/V/Proxy/last.mov", small(films.ID{Size: 5, MTime: then}, wire.UploadOf(d.stat("/V/last.mp4").Ver)))
	d.settle()
	d.long()
	if got := d.wants("f", 1000); got != "/V/new.mp4" {
		t.Errorf("the last one has a copy: %q", got)
	}
	d.change("/V/last.mp4", 1, "66666")
	d.earlier("V/last.mp4", 61*time.Minute)
	d.settle()
	if got := d.wants("g", 1000); got != "/V/last.mp4" {
		t.Errorf("that shows it before the change: %q", got)
	}
	d.long()
	d.add("/V/Proxy/last.mp4", "their own")
	if got := d.wants("h", 1000); got != "/V/new.mp4" {
		t.Errorf("now it has another one: %q", got)
	}

	// The box looks once more before it names one.
	d.long()
	d.remove("/V/new.mp4")
	d.remove("/V/Proxy/last.mp4")
	d.replace("/V/last.mp4", "another film")
	d.earlier("V/last.mp4", 2*time.Hour)
	d.remove("/V/has.mp4")
	d.add("/W/Proxy/BIG.mp4", "somebody has just made it")
	d.must("", "POST", "/v1/new?size=9&id="+NewID(20)+"&p=/W/Proxy/old.mov", nil, nil)
	ask(owners, "")

	// Two films differ only in their endings, and one of them has just got a copy. There is
	// no place for another one.
	d.add("/W/two.mp4", "88888888")
	two := d.add("/W/two.mxf", "7777777")
	d.add("/W/swap.mp4", "999999999")
	for _, n := range []string{"two.mp4", "two.mxf", "swap.mp4"} {
		d.earlier("W/"+n, 2*time.Hour)
	}
	d.settle()
	d.add("/W/Proxy/two.mov", two)
	d.replace("/W/swap.mp4", "this one has just come")
	d.long()
	ask("/V/last.mp4", owners, "")
}

// The box does not look at very many films for one question, not at all if nobody waits
// for the answer, and it lets others go first.
func TestLendInPassing(t *testing.T) {
	d := newDisk(t)
	d.mkdir("/W")
	d.mkdir("/W/Proxy")
	for i := range 25 {
		n := fmt.Sprintf("W/%02d.mp4", i)
		d.add("/"+n, strings.Repeat("1", i+1))
		d.earlier(n, time.Duration(30-i)*time.Hour)
	}
	d.settle()
	proxy := func(i int) string { return filepath.Join(d.dir, fmt.Sprintf("W/Proxy/%02d.mov", i)) }
	for i := 5; i < 25; i++ { // the box has not noticed them yet
		if err := os.WriteFile(proxy(i), []byte("theirs"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := d.wants("a", 99); got != "" {
		t.Errorf("it has looked at more than 20 for %s", got)
	}
	gone, stop := context.WithCancel(context.Background())
	stop()
	if f, ok := d.s.lend(gone, "a", 99); ok {
		t.Errorf("%s for a computer that does not wait any more", f.at)
	}
	d.playing(func() {
		if got := d.wants("a", 99); got != "/W/04.mp4" { // the next time those 20 are not in the way any more
			t.Errorf("a gets %q", got)
		}
	})
	d.long()

	// Tomorrow they are back.
	for i := 5; i < 25; i++ {
		if err := os.Remove(proxy(i)); err != nil {
			t.Fatal(err)
		}
	}
	d.walk()
	if got := d.wants("a", 99); got != "/W/24.mp4" {
		t.Errorf("the next day a gets %q", got)
	}
	d.long()

	// Those that turned out to need none are not in the way of the others either.
	for i := 5; i < 25; i++ {
		d.must("", "POST", fmt.Sprintf("/v1/film?none=%d-%d&why=unknown", i+1, then), nil, nil, wire.HeaderDevice, "a")
	}
	if got := d.wants("a", 99); got != "/W/04.mp4" {
		t.Errorf("after them, a gets %q", got)
	}
}

// playing does something while somebody plays a film. That goes first.
func (d *disk) playing(f func()) {
	d.t.Helper()
	leave := d.s.gate.enter(wire.Waiting)
	go func() {
		for range 40 {
			d.s.gate.moved.Store(time.Now().UnixNano())
			time.Sleep(5 * time.Millisecond)
		}
		leave()
	}()
	at := time.Now()
	f()
	if took := time.Since(at); took < 150*time.Millisecond {
		d.t.Errorf("that took %v, although somebody is playing a film", took)
	}
}

// Small copies are not to take the room that people need for what they save.
func TestLendLeavesRoom(t *testing.T) {
	var size, free atomic.Int64
	keep, was := KeepFree, space
	t.Cleanup(func() { KeepFree, space = keep, was }) // after the box has ended
	KeepFree, space = 50, func(string) (int64, int64) { return size.Load(), free.Load() }
	size.Store(1000)
	free.Store(1000)
	d := newDisk(t)
	d.settle()
	for _, x := range []struct {
		size, free int64
		want       string
	}{{1000, 49, ""}, {1000, 50, owners}, {400, 39, ""}, {400, 40, owners}} {
		size.Store(x.size)
		free.Store(x.free)
		d.long()
		if got := d.wants("a", 99); got != x.want {
			t.Errorf("%d of %d are free: %q, want %q", x.free, x.size, got, x.want)
		}
	}
}

// Before the box names a film, it finds out whether that is small enough as it is.
func TestWeigh(t *testing.T) {
	d := newDisk(t)
	d.mkdir("/W")
	d.mkdir("/V")
	for i, n := range []string{"light", "heavy", "other"} {
		d.add("/W/"+n+".mp4", movie(2, 3e6+i))
		d.earlier("W/"+n+".mp4", time.Duration(i+2)*time.Hour)
	}
	p := d.look("W")
	if got := d.wants("a", 1e9); got != "" {
		t.Errorf("%s is named already", got)
	}
	d.move("/W/light.mp4", "/V/light.mp4")
	d.move("/W/heavy.mp4", "/V/heavy.mp4")
	d.replace("/W/other.mp4", movie(4, 6e6+9)) // if the first one were as long, it would be light
	d.earlier("W/other.mp4", 2*time.Hour)
	d.playing(func() { d.s.weigh(p.some[0]) })
	for _, f := range p.some {
		d.s.weigh(f)
	}
	if got, want := d.none(), fmt.Sprintf("3000000-%d light", then); got != want {
		t.Errorf("no small copy is wanted for %q, want %q", got, want)
	}
	d.look("V")
	d.look("W")
	if got := d.lacks(); got != "V/heavy.mp4,W/other.mp4" {
		t.Errorf("these need one: %s", got)
	}
	if got := []string{d.wants("a", 1e9), d.wants("b", 1e9)}; got[0] != "/V/heavy.mp4" || got[1] != "" {
		t.Errorf("the box names %q", got)
	}
}

// The box does that by itself, too.
func TestWeighByItself(t *testing.T) {
	hurry(t)
	d := newDisk(t)
	d.mkdir("/W")
	d.add("/W/light.mp4", movie(2, 3e6))
	d.add("/W/heavy.mp4", movie(2, 3e6+1))
	d.earlier("W/light.mp4", 2*time.Hour)
	d.earlier("W/heavy.mp4", 2*time.Hour)
	d.until("a film is named", func() bool { return d.wants("a", 1e9) == "/W/heavy.mp4" })
	d.until("the other one is known", func() bool { return strings.Contains(d.none(), "light") })
	d.crash()
	d.start()
	if !strings.Contains(d.none(), "light") {
		t.Error("that was not written down")
	}
}

// As long as a computer is at work on a film, it hears where that is, and whether it still
// needs a small copy.
func TestLent(t *testing.T) {
	for _, x := range []struct {
		name string
		do   func(d *disk)
		want string
	}{
		{"nothing happens", func(d *disk) {}, "/W/A.mp4"},
		{"moved", func(d *disk) { d.mkdir("/V"); d.move("/W/A.mp4", "/V/B.mp4") }, "/V/B.mp4"},
		{"its folder has another name", func(d *disk) { d.move("/W", "/X") }, "/X/A.mp4"},
		{"moved, and another film took its place", func(d *disk) { d.move("/W/A.mp4", "/W/B.mp4"); d.add("/W/A.mp4", "new") }, "/W/B.mp4"},
		{"replaced", func(d *disk) { d.replace("/W/A.mp4", "new") }, wire.Gone},
		{"changed a little", func(d *disk) { d.change("/W/A.mp4", 1, "2") }, wire.Gone},
		{"deleted", func(d *disk) { d.remove("/W/A.mp4") }, wire.Gone},
		{"in a bin", func(d *disk) { d.move("/W/A.mp4", "/$RECYCLE.BIN/S-1/$R1.mp4") }, wire.Gone},
		{"a newer one is on its way", func(d *disk) {
			d.must("", "POST", "/v1/new?size=9&replace=1&base="+d.stat("/W/A.mp4").Ver+"&id="+NewID(20)+"&p=/W/A.mp4", nil, nil)
		}, wire.Gone},
		{"somebody has put a small copy there", func(d *disk) { d.add("/W/Proxy/A.mp4", "their own") }, wire.Gone},
		{"somebody is sending one", func(d *disk) { d.must("", "POST", "/v1/new?size=9&id="+NewID(20)+"&p=/W/Proxy/a.mov", nil, nil) }, wire.Gone},
		{"another computer has found that it needs none", func(d *disk) {
			d.must("", "POST", fmt.Sprintf("/v1/film?none=2-%d&why=light", then), nil, nil, wire.HeaderDevice, "b")
		}, wire.Gone},
		{"the box was started again", func(d *disk) { d.restart() }, "/W/A.mp4"},
		{"another computer has it", func(d *disk) {
			d.long()
			if got := d.wants("b", 9); got != "/W/A.mp4" {
				d.t.Errorf("b gets %q", got)
			}
		}, "/W/A.mp4"},
	} {
		t.Run(x.name, func(t *testing.T) {
			d := newDisk(t)
			d.mkdir("/W")
			d.mkdir("/W/Proxy")
			d.add("/W/A.mp4", "11")
			d.earlier("W/A.mp4", 2*time.Hour)
			d.settle()
			if got := d.wants("a", 9); got != "/W/A.mp4" {
				t.Fatalf("a gets %q", got)
			}
			ver := d.stat("/W/A.mp4").Ver
			x.do(d)
			if got := d.still("a", "/W/A.mp4", ver); got != x.want {
				t.Errorf("a hears %q, want %q", got, x.want)
			}
		})
	}
	t.Run("its folder is moving this very moment", func(t *testing.T) {
		d := newDisk(t)
		d.mkdir("/W")
		d.add("/W/A.mp4", "11")
		ver := d.stat("/W/A.mp4").Ver
		d.s.shape.Lock()
		at, to := filepath.Join(d.dir, "W"), filepath.Join(d.dir, "X")
		if err := os.Rename(at, to); err != nil {
			t.Fatal(err)
		}
		said := make(chan string)
		go func() { said <- d.still("a", "/W/A.mp4", ver) }()
		select {
		case got := <-said:
			t.Errorf("a hears %q", got)
			go func() { said <- "" }()
		case <-time.After(100 * time.Millisecond):
		}
		os.Rename(to, at)
		d.s.shape.Unlock()
		if got := <-said; got != "/W/A.mp4" {
			t.Errorf("then a hears %q", got)
		}
	})
	t.Run("the owner's", func(t *testing.T) {
		d := newDisk(t)
		d.settle()
		ver := d.stat(owners).Ver
		if got := d.wants("a", 99); got != owners {
			t.Fatalf("a gets %q", got)
		}
		if got := d.still("a", owners, ver); got != owners {
			t.Errorf("a hears %q", got)
		}
		d.write(owners[1:], "the owner has changed it")
		if got := d.still("a", owners, ver); got != wire.Gone {
			t.Errorf("a hears %q", got)
		}
	})
}

// A computer that says again and again that it is at work keeps a film. One that gives it
// back does not get it again, but others do.
func TestLentFor(t *testing.T) {
	d := newDisk(t)
	d.settle()
	ver := d.stat(owners).Ver
	d.wants("a", 99)
	d.long()
	d.still("a", owners, ver)
	if got := d.wants("b", 99); got != "" {
		t.Errorf("b gets %q", got)
	}
	d.still("a", owners, ver, "&bad=1")
	if got := []string{d.wants("a", 99), d.wants("b", 99)}; got[0] != "" || got[1] != owners {
		t.Errorf("a has given it back: %q", got)
	}
	d.still("b", owners, ver, "&bad=1")
	d.walk() // forgets loans that have run out, but not this
	if got := []string{d.wants("a", 99), d.wants("b", 99), d.wants("c", 99)}; got[0]+got[1] != "" || got[2] != owners {
		t.Errorf("b has given it back, too, a day ago: %q", got)
	}
	d.long()
	d.walk()
	d.still("c", owners, ver, "&bad=1")
	if n := len(d.s.pairs.loans); n != 1 {
		t.Errorf("the box remembers %d loans", n)
	}
	d.write("Footage/Day 1/A002.mov", "another one")
	d.settle()
	d.wants("a", 99)
	d.long()
	d.walk()
	if n := len(d.s.pairs.loans); n != 1 {
		t.Errorf("the box remembers %d loans, and one of them is over", n)
	}
	if err := os.Remove(filepath.Join(d.dir, "Footage/Day 1/A002.mov")); err != nil {
		t.Fatal(err)
	}
	d.restart()
	d.settle()
	d.still("a", owners, ver, "&bad=1") // the box knows of no loan
	if got := d.wants("a", 99); got != owners {
		t.Errorf("after a restart: %q", got)
	}
}

// movie is a film that says how long it is.
func movie(seconds, size int) string {
	h := binary.BigEndian.AppendUint32(make([]byte, 12), 1)
	h = binary.BigEndian.AppendUint32(h, uint32(seconds))
	b := slices.Concat(box("ftyp", []byte("qt  ")), box("moov", box("mvhd", append(h, make([]byte, 80)...))))
	return string(append(b, box("mdat", make([]byte, size-len(b)-8))...))
}

// Films that are small enough are not even named, and what a computer has found out about
// a film holds for its content, also after a restart.
func TestNeedsNone(t *testing.T) {
	d := newDisk(t)
	d.mkdir("/W")
	d.add("/W/light.mp4", movie(2, 3e6))
	d.add("/W/heavy.mp4", movie(2, 3e6+1))
	d.add("/W/odd.mxf", "it has another way to say that")
	later := func() {
		for _, n := range []string{"light.mp4", "heavy.mp4", "odd.mxf"} {
			d.earlier("W/"+n, 2*time.Hour)
		}
		d.settle()
	}
	later()
	got := []string{d.wants("a", 1e9), d.wants("b", 1e9), d.wants("c", 1e9), d.wants("d", 1e9)}
	slices.Sort(got)
	if want := []string{"", owners, "/W/heavy.mp4", "/W/odd.mxf"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	say := func(what, why, want string) {
		t.Helper()
		d.must(want, "POST", "/v1/film?none="+what+"&why="+why, nil, nil)
	}
	odd := d.stat("/W/odd.mxf")
	say(fmt.Sprint(odd.Size, "-", odd.MTime), "unknown", "")
	say("5", "light", wire.Bad)
	say("5-5", "taken", wire.Bad)
	say("5-5", "", wire.Bad)
	d.crash()
	d.start()
	later()
	if got := d.lacks(); got != owners[1:]+",W/heavy.mp4" {
		t.Errorf("after a restart these need one: %s", got)
	}
	d.move("/W/light.mp4", "/W/other.mp4")
	d.walk()
	if got := d.wants("a", 1e9) + d.wants("b", 1e9) + d.wants("c", 1e9); got != "/W/heavy.mp4"+owners {
		t.Errorf("%q", got)
	}

	// A computer often knows this before all of the film is here, and before anybody knows
	// what its time will be.
	id := NewID(20)
	d.must("", "POST", "/v1/new?size=100&id="+id+"&p=/W/new.mov", nil, nil)
	say("100-77", "light", "")
	if d.walk(); !strings.Contains(d.none(), "100-77 light") {
		t.Errorf("forgotten while something is arriving: %q", d.none())
	}
	d.must("", "DELETE", "/v1/new/"+id, nil, nil)
	if d.walk(); strings.Contains(d.none(), "100-77") {
		t.Errorf("still there: %q", d.none())
	}

	// Somebody has made one for the owner's film, and takes it away again.
	d.mkdir("/Footage/Day 1/Proxy")
	d.add("/Footage/Day 1/Proxy/A001.mov", "their own")
	d.remove("/Footage/Day 1/Proxy/A001.mov")
	for _, x := range []struct {
		do   func()
		want string
	}{
		{func() {}, fmt.Sprintf("%d-%d unknown,3000000-%d light,%s taken", odd.Size, odd.MTime, then, d.stat(owners).Ver)},
		{func() { d.remove("/W/odd.mxf") }, fmt.Sprintf("3000000-%d light,%s taken", then, d.stat(owners).Ver)},
		{func() { os.Remove(filepath.Join(d.dir, owners)) }, fmt.Sprintf("3000000-%d light", then)},
	} {
		x.do()
		if d.walk(); d.none() != x.want {
			t.Errorf("%q, want %q", d.none(), x.want)
		}
	}
}

// Whole films go only to computers in the same home, and only while nobody else uses
// the disk.
func TestSpareReads(t *testing.T) {
	d := newDisk(t)
	d.mkdir("/W")
	d.add("/W/A.mp4", "a film")
	d.earlier("W/A.mp4", 2*time.Hour)
	d.settle()
	ver := d.stat("/W/A.mp4").Ver
	from := func(at, method, p string, head ...string) string {
		t.Helper()
		r := httptest.NewRequest(method, p, nil)
		r.RemoteAddr = at
		r.Header.Set("Authorization", "Bearer key")
		r.Header.Set(wire.HeaderDevice, "a")
		for i := 0; i < len(head); i += 2 {
			r.Header.Set(head[i], head[i+1])
		}
		w := httptest.NewRecorder()
		d.s.Handler().ServeHTTP(w, r)
		return strings.TrimSpace(w.Body.String())
	}
	film := "/v1/file?p=/W/A.mp4&v=" + ver
	d.s.gate.used.Store(0)
	for at, near := range map[string]bool{
		"192.168.1.7:999": true, "10.1.2.3:999": true, "127.0.0.1:999": true, "[fe80::1%eth0]:999": true, "[::ffff:192.168.1.7]:999": true,
		"203.0.113.9:999": false, "100.64.1.1:999": false, "[2001:db8::1]:999": false, "direct": false, "": false,
	} {
		if got := from(at, "GET", film, wire.HeaderClass, fmt.Sprint(wire.Spare)); (got == "a film") != near || !near && !strings.Contains(got, wire.Far) {
			t.Errorf("%s gets %s", at, got)
		}
		d.long()
		if got := from(at, "POST", "/v1/film?room=9"); strings.Contains(got, "/W/A.mp4") != near {
			t.Errorf("%s hears of %s", at, got)
		}
		if got := from(at, "POST", "/v1/film?p=/W/A.mp4&v="+ver); !strings.Contains(got, "/W/A.mp4") {
			t.Errorf("%s is at work, and hears %s", at, got) // it can have taken the film along
		}
	}

	spare := func(want string) {
		t.Helper()
		d.must(want, "GET", film, nil, nil, wire.HeaderClass, fmt.Sprint(wire.Spare))
	}
	quiet := func() { d.s.gate.used.Store(time.Now().Add(-3 * time.Second).UnixNano()) }
	spare("")
	spare("") // one does not stand in the way of the next
	d.must("", "GET", film, nil, nil, wire.HeaderClass, fmt.Sprint(wire.Background))
	spare(wire.Busy)
	quiet()
	spare("")
	d.must("", "POST", "/v1/new?size=9&id=aaaaaaaaaaaaaaaaaaaa&p=/W/B.mp4", nil, nil)
	spare("")
	d.must("", "PUT", "/v1/new/aaaaaaaaaaaaaaaaaaaa?at=0", []byte("part"), nil)
	spare(wire.Busy)
	quiet()
	d.must("", "GET", "/f/W/A.mp4", nil, nil) // a browser
	spare(wire.Busy)
	d.s.gate.used.Store(time.Now().Add(time.Hour).UnixNano()) // then the clock was put right
	spare("")
	d.walk() // nobody uses the disk only because the box looks after it
	spare("")
}

// A relay can run on the same computer or in the same home, so what it brings comes from
// an address there.
func TestNearRelay(t *testing.T) {
	for _, far := range []bool{false, true} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "192.168.1.7:999"
		r = r.WithContext(context.WithValue(r.Context(), guestKey{}, &guest{door: &door{far: far}}))
		if near(r) == far {
			t.Errorf("a relay has brought it: %v, near: %v", far, !far)
		}
	}
}
