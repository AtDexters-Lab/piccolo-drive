package link

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// here reads what Here gives for p, or nothing if it is not on this computer.
func here(t *testing.T, d *Disk, p string) []byte {
	t.Helper()
	f, i, err := d.Here(bg(t), p)
	if errors.Is(err, ErrNotHere) || errors.Is(err, errWritten) {
		return nil
	} else if err != nil {
		t.Fatal(p, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil || int64(len(b)) != i.Size || i.Path != p {
		t.Fatalf("%s: %d bytes, %+v, %v", p, len(b), i, err)
	}
	return b
}

func TestHere(t *testing.T) {
	b, raj, mia := two(t, 400, time.Millisecond, "/theirs.mov", noise(1, 3<<20))
	ctx := bg(t)
	is := func(d *Disk, p string, want []byte) {
		t.Helper()
		if got := here(t, d, p); !bytes.Equal(got, want) {
			t.Errorf("%s: %d bytes are here, want %d", p, len(got), len(want))
		}
	}
	is(mia, "/theirs.mov", nil) // she has only read it
	if _, _, err := raj.Here(ctx, "/none.mov"); !Is(err, wire.NotFound) {
		t.Errorf("a file that is not there: %v", err)
	}
	one := noise(2, 3<<20)
	h, err := raj.Create(ctx, "/one.mov", wire.Waiting)
	if err == nil {
		_, err = h.WriteAt(ctx, one, 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := raj.Here(ctx, "/one.mov"); !errors.Is(err, errWritten) {
		t.Errorf("while a program writes it: %v", err)
	}
	b.cut(true)
	h.Close()
	is(raj, "/one.mov", one) // and nothing of it has been sent
	b.cut(false)
	sent(t, raj)
	is(raj, "/one.mov", one)
	sees(t, mia, "/one.mov", len(one))
	is(mia, "/one.mov", nil)

	// Nobody has to wait for somebody who reads it like this.
	f, _, err := raj.Here(ctx, "/one.mov")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := raj.Rename(ctx, "/one.mov", "/two.mov", false, wire.Background); err != nil {
		t.Fatal(err)
	}
	is(raj, "/two.mov", one)
	two := noise(3, 2<<20)
	save(t, raj, "/two.mov", two)
	is(raj, "/two.mov", two)
	sent(t, raj)
	if err := raj.Remove(ctx, "/two.mov", wire.Background); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(f); err != nil || !bytes.Equal(got, one) {
		t.Errorf("the open file: %d bytes, %v", len(got), err)
	}

	// A small change in a file of somebody else brings only a part of it here.
	save(t, mia, "/hers.mov", one)
	sent(t, mia)
	sees(t, raj, "/hers.mov", len(one))
	h, err = raj.Open(ctx, "/hers.mov", true, wire.Waiting)
	if err == nil {
		_, err = h.WriteAt(ctx, []byte("changed"), 1<<20)
	}
	if err != nil {
		t.Fatal(err)
	}
	h.Close()
	want := with(one, "changed", 1<<20)
	if got := here(t, raj, "/hers.mov"); got != nil && !bytes.Equal(got, want) {
		t.Error("it is not what the program saved")
	}
	sent(t, raj)
	if got := here(t, raj, "/hers.mov"); got != nil && !bytes.Equal(got, want) {
		t.Error("it is not what the program saved, after it was sent")
	}
}

// Files that are still needed here are the last to go.
func TestStay(t *testing.T) {
	b := newBox(t, 4000, 0)
	home := t.TempDir()
	d, err := Connect(b.link, "Raj", "raj-pc", home, Options{Keep: 36 << 20, Run: runOf(home)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { empty(d) })
	is := func(want string) {
		t.Helper()
		sent(t, d)
		got := ""
		for _, n := range strings.Fields("1 2 3 4 5 6") {
			if i, err := d.Stat(bg(t), "/"+n); err == nil && !i.Dir && here(t, d, "/"+n) != nil {
				got += n
			}
		}
		if got != want {
			t.Errorf("%q are here, want %q", got, want)
		}
	}
	for i, n := range strings.Fields("1 2 3 4 5") {
		save(t, d, "/"+n, noise(uint64(i), 5<<20))
		if n == "1" {
			d.Stay("/1", true) // while it is on its way
		}
		sent(t, d)
	}
	is("145") // 12 MB of the others may stay
	d.Stay("/4", true)
	save(t, d, "/6", noise(6, 5<<20))
	is("1456")
	d.C.Shrink(6 << 20)
	is("14")
	d.C.Shrink(1)
	is("4")
	d.Stay("/4", false)
	save(t, d, "/5", noise(7, 5<<20))
	save(t, d, "/6", noise(8, 5<<20))
	is("56")
	// It is the file that stays, wherever a program here moves it, and not whatever
	// is in its place then.
	do := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := bg(t)
	d.Stay("/1", false)
	do(d.Mkdir(ctx, "/In"))
	do(d.Rename(ctx, "/5", "/In/5", false, wire.Waiting))
	d.Stay("/In/5", true)
	d.Stay("/6", true)
	d.Stay("/none", true)
	do(d.Rename(ctx, "/In", "/Out", false, wire.Waiting))
	do(d.Rename(ctx, "/Out/5", "/Out/A", false, wire.Waiting))
	save(t, d, "/B", []byte("another"))
	do(d.Rename(ctx, "/B", "/6", true, wire.Waiting))
	sent(t, d)
	if all := d.Staying(); !slices.Equal(all, []string{"/Out/A"}) {
		t.Errorf("%q stay", all)
	}
}

// A program moves a file that has to stay. While it waits for the answer, somebody
// asks where the file is, and the box says that already. Then the folder is being
// read again, and nobody knows what is in it.
func TestStayWhileMoving(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	home := t.TempDir()
	raj := b.disk("raj", home)
	ctx := bg(t)
	save(t, raj, "/a.mov", noise(1, 2<<20))
	raj.Stay("/a.mov", true)
	sent(t, raj)
	names(t, raj, "/")
	var where Info
	var err error
	asks := func(p string) {
		if path.Base(p) == "move" {
			where, err = raj.Where(ctx, "/a.mov")
		}
	}
	b.after.Store(&asks)
	if no := raj.Rename(ctx, "/a.mov", "/b.mov", false, wire.Waiting); no != nil || err != nil || where.Path != "/b.mov" {
		t.Fatalf("%v, %v, it is at %q", no, err, where.Path)
	}
	is := func(want ...string) {
		t.Helper()
		if all := raj.Staying(); !slices.Equal(all, want) {
			t.Errorf("%q stay, want %q", all, want)
		}
	}
	is("/b.mov")
	raj.Stay("/b.mov", false)
	is()
	raj.T.mu.Lock()
	raj.T.dirs["/"].known = false
	raj.T.mu.Unlock()
	raj.Stay("/b.mov", true)
	is("/b.mov")
	until(t, "this is written down", func() bool { raj.C.mu.Lock(); defer raj.C.mu.Unlock(); return !raj.C.dirty })
	killed(raj)
	raj = b.disk("raj", home)
	is("/b.mov")
}

// The box has all of it just when it gets another name, and before the program hears
// that this is done.
func TestStayWhileLanding(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	raj := b.disk("raj", t.TempDir())
	save(t, raj, "/a.mov", noise(1, 1<<20))
	raj.Stay("/a.mov", true)
	raj.O.memory.mu.Lock() // the rename waits for this
	over := make(chan error, 1)
	go func() { over <- raj.Rename(bg(t), "/a.mov", "/b.mov", false, wire.Waiting) }()
	until(t, "it is a normal file", func() bool { return raj.C.staying("/b.mov") != "" })
	raj.O.memory.mu.Unlock()
	if err := <-over; err != nil {
		t.Fatal(err)
	}
	if all := raj.Staying(); !slices.Equal(all, []string{"/b.mov"}) {
		t.Errorf("%q stay", all)
	}
}

func TestFollow(t *testing.T) {
	_, raj, mia := two(t, 400, time.Millisecond, "/theirs.txt", []byte("hello"))
	ctx := bg(t)
	var mu sync.Mutex
	var log []string
	raj.O.Follow(func(from, to string) {
		mu.Lock()
		defer mu.Unlock()
		log = append(log, strings.TrimPrefix(from+" > "+to, " > "))
	})
	save(t, raj, "/a.mov", []byte("one"))
	save(t, mia, "/hers.mov", []byte("two"))
	readAll(t, raj, "/a.mov")
	readAll(t, raj, "/theirs.txt")
	do := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	do(raj.Mkdir(ctx, "/In"))
	do(raj.Rename(ctx, "/a.mov", "/In/b.mov", false, wire.Background))
	do(raj.Rename(ctx, "/In", "/Out", false, wire.Background))
	do(raj.Save(ctx, "/Out/Proxy/b.mov", beside(t, raj, "small", []byte("small"))))
	do(raj.Remove(ctx, "/Out/b.mov", wire.Background))
	want := []string{"/a.mov", "/a.mov > /In/b.mov", "/In > /Out"} // and nothing of what we put there ourselves
	until(t, "all of it is heard", func() bool { mu.Lock(); defer mu.Unlock(); return len(log) >= len(want) })
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(log, want) {
		t.Errorf("heard %q, want %q", log, want)
	}
}

// beside writes a finished file on this computer, beside those of the app.
func beside(t *testing.T, d *Disk, name string, b []byte) string {
	t.Helper()
	name = filepath.Join(filepath.Dir(d.O.dir), name)
	if err := os.WriteFile(name, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestSave(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	raj, ctx := b.disk("raj", t.TempDir()), bg(t)
	if q := raj.O.Quiet(); q < time.Hour {
		t.Errorf("nobody has written anything, but it says %v", q)
	}
	x := noise(1, 3<<20+5)
	name := beside(t, raj, "x", x)
	if err := raj.Save(ctx, "/New/x.mov", name); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); err == nil {
		t.Error("it is still where it was made, too")
	}
	if got := readAll(t, raj, "/New/x.mov"); !bytes.Equal(got, x) {
		t.Errorf("%d bytes", len(got))
	}
	if q := raj.O.Quiet(); q < time.Hour {
		t.Errorf("only we have written something, but it says %v", q)
	}
	if err := raj.Save(ctx, "/New/empty.mov", beside(t, raj, "empty", nil)); err != nil {
		t.Fatal(err)
	}
	name = beside(t, raj, "other", []byte("other"))
	if err := raj.Save(ctx, "/New/x.mov", name); !Is(err, wire.Exists) {
		t.Errorf("a second one in the same place: %v", err)
	}
	if got, err := os.ReadFile(name); err != nil || string(got) != "other" {
		t.Errorf("what was made for that: %q, %v", got, err)
	}
	if err := raj.Save(ctx, "/New/none.mov", name+"-gone"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a file that is not there: %v", err)
	}
	sent(t, raj)
	b.has(map[string][]byte{"New/x.mov": x, "New/empty.mov": {}})
	save(t, raj, "/y.mov", []byte("a program"))
	if q := raj.O.Quiet(); q > time.Minute {
		t.Errorf("a program has written something, but it says %v", q)
	}
}

// A folder gets another name here while we put one file after another into it.
// Each one goes along, or it is not put there. The old folder does not come back.
func TestSaveWhileRenaming(t *testing.T) {
	b := newBox(t, 4000, time.Millisecond)
	raj, ctx := b.disk("raj", t.TempDir()), bg(t)
	var mu sync.Mutex
	want := map[string][]byte{}
	for i := range 12 {
		from, to := fmt.Sprintf("/from %d", i), fmt.Sprintf("/to %d", i)
		for _, dir := range []string{from, from + "/Proxy"} {
			if err := raj.Mkdir(ctx, dir); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		for k := range 24 {
			wg.Go(func() {
				for n := range 200 {
					file := fmt.Sprintf("/Proxy/%d %d.mov", k, n)
					x := []byte(from + file)
					name := beside(t, raj, fmt.Sprint("ours ", k), x)
					err := raj.Save(ctx, from+file, name)
					if err == nil {
						mu.Lock()
						want[to[1:]+file] = x
						mu.Unlock()
						continue
					}
					if got, _ := os.ReadFile(name); !Is(err, wire.NotFound) || !bytes.Equal(got, x) {
						t.Errorf("%s: %v, and where it was made there is %q", from+file, err, got)
					}
					return
				}
				t.Error("the folder is still there")
			})
		}
		time.Sleep(3 * time.Millisecond)
		if err := raj.Rename(ctx, from, to, false, wire.Waiting); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
	}
	sent(t, raj)
	b.has(want)
	if old, _ := filepath.Glob(filepath.Join(b.dir, "from *")); len(old) > 0 {
		t.Errorf("%d folders are there again: %q", len(old), old)
	}
	t.Logf("%d files went along", len(want))
}

// At the moment when we put a file somewhere, a program here puts its own there.
// That one stays, whoever was first, and it is what the program wrote.
func TestSaveAtOnce(t *testing.T) {
	b := newBox(t, 4000, 0)
	raj, ctx := b.disk("raj", t.TempDir()), bg(t)
	want := map[string][]byte{}
	first := 0
	for i := range 120 {
		p := fmt.Sprintf("/%d.mov", i)
		ours := beside(t, raj, "ours", noise(1, 50_000))
		theirs := noise(uint64(100+i), 20_000+i)
		var wg sync.WaitGroup
		wg.Go(func() {
			time.Sleep(time.Duration(i%6) * 100 * time.Microsecond)
			if err := raj.Save(ctx, p, ours); err == nil {
				first++
			} else if !Is(err, wire.Exists) {
				t.Errorf("%s: %v", p, err)
			}
		})
		wg.Go(func() {
			switch i % 2 {
			case 0: // as File Explorer does when somebody says that it may replace what is there
				h, err := raj.Create(ctx, p, wire.Waiting)
				if Is(err, wire.Exists) {
					if h, err = raj.Open(ctx, p, true, wire.Waiting); err == nil {
						err = h.Truncate(ctx, 0)
					}
				}
				if err == nil {
					_, err = h.WriteAt(ctx, theirs, 0)
				}
				if err != nil {
					t.Errorf("%s: %v", p, err)
					return
				}
				h.Close()
			case 1: // as programs do that write beside it first
				save(t, raj, p+".tmp", theirs)
				if err := raj.Rename(ctx, p+".tmp", p, true, wire.Waiting); err != nil {
					t.Errorf("%s: %v", p, err)
				}
			}
		})
		wg.Wait()
		os.Remove(ours)
		want[p[1:]] = theirs
	}
	sent(t, raj)
	b.has(want)
	if first == 0 || first == 120 {
		t.Errorf("ours was first %d of 120 times", first)
	}
}

// Raj has saved films that have to stay on his computer, and Mia moves them.
func TestOthersMoveIt(t *testing.T) {
	b, raj, mia := two(t, 400, time.Millisecond, "/theirs.txt", []byte("hello"))
	ctx := bg(t)
	where := func(p, want string) {
		t.Helper()
		if i, err := raj.Where(ctx, p); err != nil || i.Path != want {
			t.Errorf("%s: it is at %q, want %q; %v", p, i.Path, want, err)
		}
	}
	if err := raj.Mkdir(ctx, "/Day 1"); err != nil {
		t.Fatal(err)
	}
	films := map[string][]byte{}
	for i, n := range []string{"/Day 1/a.mov", "/Day 1/b.mov", "/c.mov", "/d.mov", "/e.mov"} {
		films[n] = noise(uint64(i), 1<<20)
		save(t, raj, n, films[n])
		raj.Stay(n, n != "/d.mov")
		where(n, n)
	}
	sent(t, raj)
	sees(t, mia, "/Day 1/b.mov", 1<<20)
	sees(t, mia, "/e.mov", 1<<20)
	do := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	do(mia.Rename(ctx, "/Day 1", "/Day 01", false, wire.Waiting))
	do(mia.Rename(ctx, "/c.mov", "/Day 01/c2.mov", false, wire.Waiting))
	do(mia.Rename(ctx, "/d.mov", "/Day 01/d2.mov", false, wire.Waiting))
	do(mia.Remove(ctx, "/e.mov", wire.Background))
	save(t, mia, "/c.mov", []byte("another one"))
	sent(t, mia)
	until(t, "Raj sees that", func() bool {
		_, one, _ := raj.Now("/Day 1")
		_, two, _ := raj.Now("/d.mov")
		_, three, _ := raj.Now("/e.mov")
		i, err := raj.Stat(ctx, "/c.mov")
		return !one && !two && !three && err == nil && i.Size == 11
	})
	where("/Day 1/a.mov", "/Day 01/a.mov")
	where("/Day 1/b.mov", "/Day 01/b.mov")
	where("/c.mov", "/Day 01/c2.mov")
	for _, p := range []string{"/d.mov", "/e.mov"} { // this one need not stay, and that one is gone
		if i, err := raj.Where(ctx, p); !Is(err, wire.NotFound) {
			t.Errorf("%s: it is at %q, %v", p, i.Path, err)
		}
	}
	if got := here(t, raj, "/Day 01/a.mov"); !bytes.Equal(got, films["/Day 1/a.mov"]) {
		t.Errorf("a.mov: %d bytes", len(got))
	}
	b.cut(true)
	where("/Day 01/c2.mov", "/Day 01/c2.mov")
	b.cut(false)
	if want := []string{"/Day 01/a.mov", "/Day 01/b.mov", "/Day 01/c2.mov", "/e.mov"}; !slices.Equal(raj.Staying(), want) {
		t.Errorf("%q stay", raj.Staying())
	}
}

// The same with one that is still on its way. Then Raj's app hears of it.
func TestOthersMoveItOnItsWay(t *testing.T) {
	b := newBox(t, 8, time.Millisecond)
	raj, mia, ctx := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir()), bg(t)
	var mu sync.Mutex
	var log []string
	raj.O.Follow(func(from, to string) {
		mu.Lock()
		defer mu.Unlock()
		if from != "" {
			log = append(log, from+" > "+to)
		}
	})
	names(t, mia, "/")
	f := noise(9, 3<<20)
	save(t, raj, "/f.mov", f)
	raj.Stay("/f.mov", true)
	until(t, "Mia sees it", func() bool { i, err := mia.Stat(ctx, "/f.mov"); return err == nil && i.Arriving })
	if err := mia.Rename(ctx, "/f.mov", "/g.mov", false, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	until(t, "Raj's app hears that", func() bool { mu.Lock(); defer mu.Unlock(); return len(log) > 0 })
	if raj.O.At("/g.mov") == nil {
		t.Error("it is not on its way any more")
	}
	if got := here(t, raj, "/g.mov"); !bytes.Equal(got, f) {
		t.Errorf("g.mov: %d bytes", len(got))
	}
	sent(t, raj)
	if mu.Lock(); !slices.Equal(log, []string{"/f.mov > /g.mov"}) || !slices.Equal(raj.Staying(), []string{"/g.mov"}) {
		t.Errorf("heard %q; %q stay", log, raj.Staying())
	}
	mu.Unlock()
}

// Raj switches his computer off while films are being sent. The next day they are
// all here, also when they have been sent. After a power cut one may be missing,
// but none is wrong.
func TestNextDay(t *testing.T) {
	for i := range uint64(12) {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			b := newBox(t, 60, time.Millisecond)
			home := t.TempDir()
			raj := b.disk("raj", home)
			powerMayGo(raj)
			names(t, raj, "/")
			films := map[string][]byte{}
			for k, n := range []string{"a.mov", "b.mov", "c.mov", "d.mov"} {
				films[n] = noise(uint64(k), 1<<20+k<<19)
				save(t, raj, "/"+n, films[n])
				raj.Stay("/"+n, true)
			}
			time.Sleep(time.Duration(i) * 80 * time.Millisecond) // some have been sent, and a part of others
			if good := i%2 == 0; good {
				raj.Close()
				power.Lock()
				power.cuts[home]++
				power.Unlock()
			} else {
				powerCut(raj, home, rand.New(rand.NewPCG(i, 11)))
			}
			raj = b.disk("raj", home)
			power.Lock()
			for _, x := range power.went[raj.O.dir] {
				if filepath.Base(x.name) == "ended" && len(x.was) > 0 {
					t.Error("a power cut can bring back that the app has ended in good order")
				}
			}
			power.Unlock()
			look := func(when string) {
				t.Helper()
				n := 0
				for p, want := range films {
					var f *os.File
					var err error
					until(t, "the box has answered", func() bool { f, _, err = raj.Here(bg(t), "/"+p); return !errors.Is(err, errUnheard) })
					if err != nil {
						continue
					}
					got, err := io.ReadAll(f)
					f.Close()
					if err != nil || !bytes.Equal(got, want) {
						t.Errorf("%s: %s has %d bytes that Raj has not saved like that, %v", when, p, len(got), err)
					}
					n++
				}
				if stay := raj.Staying(); i%2 == 0 && (n != 4 || len(stay) != 4) {
					t.Errorf("%s: %d of 4 films are here, and %q stay", when, n, stay)
				}
			}
			look("in the morning")
			sent(t, raj)
			look("when all is sent")
			if i%2 == 0 {
				b.has(films)
			}
		})
	}
}

// The box has all of a film that Raj has changed, and the power goes before he hears
// of that. At the next start something of it cannot be read here, and then he shuts
// his computer down. On the next day he sees what the box has.
func TestHeldAfterAPowerCut(t *testing.T) {
	for i := range uint64(8) {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			b := newBox(t, 400, time.Millisecond)
			home := t.TempDir()
			raj := b.disk("raj", home)
			powerMayGo(raj)
			names(t, raj, "/")
			b.cut(true)
			film := noise(1, 3<<20)
			save(t, raj, "/film.mov", film)
			settled(t, raj, "/film.mov")
			done := diskBusy(raj)
			film = noise(2, len(film))
			ctx := bg(t)
			h, err := raj.Open(ctx, "/film.mov", true, wire.Waiting)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.WriteAt(ctx, film, 0); err != nil {
				t.Fatal(err)
			}
			h.Close()
			wait := b.unheard()
			b.cut(false)
			wait()
			home = leftOf(t, raj, home, i+2)
			done() // too late
			killed(raj)
			free := hold(t, kept(t, home, []string{"data", "json"}[i%2])...)
			b.cut(false)
			raj = b.disk("raj", home)
			if n := raj.O.Sending().Held; n != 1 {
				t.Errorf("%d files have to wait", n)
			}
			raj.Close()
			free()
			power.Lock()
			power.cuts[home]++
			power.Unlock()
			raj = b.disk("raj", home)
			sent(t, raj)
			b.same("film.mov", film)
			if got := readAll(t, raj, "/film.mov"); !bytes.Equal(got, film) {
				t.Errorf("he reads something else than what the box has")
			}
		})
	}
}

// A film that was sent has to stay a little longer, and the power goes.
func TestStayOverAPowerCut(t *testing.T) {
	for i := range uint64(6) {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			b := newBox(t, 400, time.Millisecond)
			home := t.TempDir()
			raj := b.disk("raj", home)
			powerMayGo(raj)
			names(t, raj, "/")
			a := noise(1, 2<<20)
			save(t, raj, "/a.mov", a)
			raj.Stay("/a.mov", true)
			d := raj.O.At("/a.mov")
			b.cut(true)
			until(t, "it is safe", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.safe == d.edits && d.noted.IsZero() })
			b.cut(false)
			sent(t, raj)
			powerCut(raj, home, rand.New(rand.NewPCG(i, 12)))
			raj = b.disk("raj", home)
			sent(t, raj)
			if got := here(t, raj, "/a.mov"); !bytes.Equal(got, a) || !slices.Equal(raj.Staying(), []string{"/a.mov"}) {
				t.Errorf("%d bytes are here, and %q stay", len(got), raj.Staying())
			}
		})
	}
}

// The app is killed when a film has arrived and is in the list of what is here,
// and before its notes are gone. After the next start Raj changes the film, and
// then the power goes before that is sent.
func TestNotesLeftOver(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	home := t.TempDir()
	raj := b.disk("raj", home)
	names(t, raj, "/")
	b.cut(true)
	a := noise(1, 1<<20)
	save(t, raj, "/a.mov", a)
	raj.Stay("/a.mov", true)
	notes := map[string][]byte{}
	until(t, "it is noted", func() bool {
		all, _ := filepath.Glob(filepath.Join(raj.O.dir, "*.json"))
		for _, name := range all {
			notes[name], _ = os.ReadFile(name)
		}
		return len(notes) > 0
	})
	b.cut(false)
	sent(t, raj)
	killed(raj)
	for name, is := range notes {
		if err := os.WriteFile(name, is, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	raj = b.disk("raj", home)
	h, err := raj.Open(bg(t), "/a.mov", true, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	b.cut(true)
	if _, err := h.WriteAt(bg(t), []byte("changed"), 1000); err != nil {
		t.Fatal(err)
	}
	h.Close()
	copy(a[1000:], "changed")
	d := raj.O.At("/a.mov")
	until(t, "it is safe", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.safe == d.edits && d.noted.IsZero() })
	killed(raj)
	power.Lock()
	power.cuts[home]++
	power.Unlock()
	b.cut(false)
	raj = b.disk("raj", home)
	sent(t, raj)
	b.has(map[string][]byte{"a.mov": a})
	if got := readAll(t, raj, "/a.mov"); !bytes.Equal(got, a) {
		t.Error("Raj does not read what he has saved")
	}
}

// Raj moves a film that has to stay, and soon after that the app is killed.
func TestStayAfterAMove(t *testing.T) {
	markWait = 50 * time.Millisecond
	defer func() { markWait = time.Second }()
	b := newBox(t, 4000, 0)
	home := t.TempDir()
	raj := b.disk("raj", home)
	names(t, raj, "/")
	a := noise(1, 1<<20)
	save(t, raj, "/a.mov", a)
	raj.Stay("/a.mov", true)
	sent(t, raj)
	time.Sleep(200 * time.Millisecond) // so that it is written down
	if err := raj.Rename(bg(t), "/a.mov", "/b.mov", false, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	until(t, "this is written down as well", func() bool { raj.C.mu.Lock(); defer raj.C.mu.Unlock(); return !raj.C.dirty })
	killed(raj)
	raj = b.disk("raj", home)
	if got := here(t, raj, "/b.mov"); !bytes.Equal(got, a) || !slices.Equal(raj.Staying(), []string{"/b.mov"}) {
		t.Errorf("%d bytes are here, and %q stay", len(got), raj.Staying())
	}
}

// The box has all of a film before the disk of this computer has made it safe.
// Then the computer is shut down in good order.
func TestStayWhenSentFirst(t *testing.T) {
	b := newBox(t, 4000, 0)
	home := t.TempDir()
	raj := b.disk("raj", home)
	names(t, raj, "/")
	done := diskBusy(raj)
	a := noise(1, 1<<20)
	save(t, raj, "/a.mov", a)
	raj.Stay("/a.mov", true)
	sent(t, raj)
	done()
	raj.Close()
	power.Lock()
	power.cuts[home]++
	power.Unlock()
	raj = b.disk("raj", home)
	if got := here(t, raj, "/a.mov"); !bytes.Equal(got, a) || !slices.Equal(raj.Staying(), []string{"/a.mov"}) {
		t.Errorf("%d bytes are here, and %q stay", len(got), raj.Staying())
	}
}

// If another disk gives up enough, a film of this one that waits for its small copy stays.
func TestRoomFromAnother(t *testing.T) {
	home, s := t.TempDir(), &Shelf{}
	var ds [2]*Disk
	for i := range ds {
		b := newBox(t, 4000, 0)
		d, err := Connect(b.link, "Mia", "mia-pc", home, Options{Keep: 1 << 40, Run: "one"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { empty(d) })
		s.Add(fmt.Sprint("Disk ", i)).Set(d)
		ds[i] = d
	}
	one, two := ds[0], ds[1]
	put := func(d *Disk, ver string) { // as if it had just been sent
		f, err := os.Create(filepath.Join(home, ver))
		if err != nil {
			t.Fatal(err)
		}
		d.C.Adopt(ver, f, 1, true)
	}
	put(one, "film")
	one.C.stay("/film.mov", "film")
	for i := range 4 {
		const others = 400
		n := int64(others)
		if i%2 == 0 {
			put(one, fmt.Sprint("sent-", i))
			n++
		}
		for k := range others {
			put(two, fmt.Sprintf("other-%d-%d", i, k))
		}
		going, gone := one.room.shrink(n, true)
		if going != n {
			t.Errorf("%d files go, want %d", going, n)
		}
		select {
		case <-gone:
		case <-time.After(10 * time.Second):
			t.Error("nobody hears that they have gone")
		}
		emptied(t, one)
		emptied(t, two)
		if _, err := one.C.whole("film"); err != nil {
			t.Fatalf("the film had to go, too: %v", err)
		}
	}
}

// emptied waits until everything that our app has thrown away is deleted.
func emptied(t *testing.T, d *Disk) {
	t.Helper()
	until(t, "it is deleted", func() bool {
		d.C.mu.Lock()
		defer d.C.mu.Unlock()
		return d.C.leaving == 0
	})
}

// Of a film that is saved again and again, only the last version stays. What need
// not stay makes way when there is no room, and nothing else does.
func TestRoom(t *testing.T) {
	b := newBox(t, 4000, 0)
	home := t.TempDir()
	free := int64(1 << 40)
	used := func() (n int64) {
		all, _ := filepath.Glob(filepath.Join(home, "*", "*", "*"))
		for _, name := range all {
			if fi, err := os.Stat(name); err == nil {
				n += fi.Size()
			}
		}
		return
	}
	d, err := Connect(b.link, "Raj", "raj-pc", home, Options{Keep: 60 << 20, Run: "one", Free: func() int64 { return atomic.LoadInt64(&free) - used() }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { empty(d) })
	for i := range 6 {
		save(t, d, "/a.mov", noise(uint64(i), 5<<20))
		d.Stay("/a.mov", true)
		sent(t, d)
	}
	save(t, d, "/b.mov", noise(7, 5<<20))
	sent(t, d)
	if n := d.C.Size(); n > 30<<20 {
		t.Errorf("%d MB are here", n>>20)
	}
	emptied(t, d)
	// 5 GB have to be left for everything else, or a third of what there is.
	atomic.StoreInt64(&free, 45<<20)
	if !d.Room(22 << 20) {
		t.Error("nothing has made way")
	}
	if here(t, d, "/a.mov") == nil || here(t, d, "/b.mov") != nil {
		t.Error("the wrong one has made way")
	}
	if d.Room(30 << 20) {
		t.Error("there is no room for this")
	}
	if here(t, d, "/a.mov") == nil {
		t.Error("a film that has to stay has made way")
	}
	d.Stay("/a.mov", false)
	if d.Room(30 << 20); here(t, d, "/a.mov") != nil {
		t.Error("a film that need not stay any more has not made way")
	}
}

// Nobody here has asked for a spare file. So a program may save as much as without it. It
// makes way after what was only sent or read, and before a film that has to stay.
func TestSpare(t *testing.T) {
	b, home := newBox(t, 4000, 0), t.TempDir()
	b.write("/read.mov", noise(1, 5<<20))
	d, err := Connect(b.link, "Mia", "mia-pc", home, Options{Keep: 60 << 20, Run: "one", Free: func() int64 { return 150<<20 - used(home) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { empty(d) })
	d.C.stay("/stays.mov", "stays")
	save(t, d, "/sent.mov", noise(2, 5<<20))
	sent(t, d)
	readAll(t, d, "/read.mov")
	f, err := os.Create(filepath.Join(home, "stays"))
	if err == nil {
		err = f.Truncate(5 << 20)
	}
	if err != nil {
		t.Fatal(err)
	}
	d.C.Adopt("stays", f, 5<<20, true)
	most := func() bool { // two thirds of it all, and no more
		time.Sleep(400 * time.Millisecond) // it does not look more often than that
		return d.room.could(nil, 99<<20) && !d.room.could(nil, 101<<20)
	}
	if !most() {
		t.Error("a program may not save as much as it should")
	}
	var spares []*Spare
	for i := range 3 {
		f, err := os.Create(filepath.Join(home, fmt.Sprint("spare", i)))
		if err == nil {
			err = f.Truncate(10 << 20)
		}
		if err != nil {
			t.Fatal(err)
		}
		s := d.C.Spare(f.Name(), 4<<20)
		s.Grow(6 << 20)
		go func() { <-s.Gone(); f.Close() }() // Windows does not delete it before
		spares = append(spares, s)
	}
	if !most() {
		t.Error("a program may not save as much as without spare files")
	}
	left := func() (all []string) {
		es, _ := os.ReadDir(home)
		for _, e := range es {
			if !e.IsDir() {
				all = append(all, e.Name())
			}
		}
		if here(t, d, "/sent.mov") != nil {
			all = append(all, "sent")
		}
		d.C.mu.Lock()
		defer d.C.mu.Unlock()
		if d.C.segLRU.Len() > 0 {
			all = append(all, "read")
		}
		return all
	}
	want := []string{"spare0", "spare1", "spare2", "stays", "sent", "read"}
	is := func(what string, gone ...string) {
		t.Helper()
		emptied(t, d)
		want = slices.DeleteFunc(want, func(n string) bool { return slices.Contains(gone, n) })
		if got := left(); !slices.Equal(got, want) {
			t.Errorf("%s: here are still %q, want %q", what, got, want)
		}
		for i, s := range spares {
			told := false
			select {
			case <-s.Gone():
				told = true
			default:
			}
			if told == slices.Contains(want, fmt.Sprint("spare", i)) {
				t.Errorf("%s: that spare%d has gone is said to be %v", what, i, told)
			}
		}
	}
	is("at first")
	spares[2].Drop()
	spares[2].Drop()
	is("one is not needed", "spare2")
	for _, n := range []string{"sent", "read", "spare0", "spare1"} {
		if d.C.shrink(1, false); n == "spare0" {
			spares[0].Drop() // both at the same time
			spares[0].Grow(1)
		}
		is("room for a little", n)
	}
	d.C.shrink(1, false)
	is("a proxy has to wait")
	d.C.shrink(1, true)
	is("a program needs the room", "stays")
	if n := d.C.Size(); n != 0 || !most() {
		t.Errorf("%d bytes are left", n)
	}
}

// used returns how much is in a folder on this computer.
func used(home string) (n int64) {
	filepath.WalkDir(home, func(p string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if fi, err := os.Stat(p); err == nil { // Windows' lists show old sizes of open files
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// This computer uses two disks. When somebody saves a film on one of them, what is kept here
// of the other makes way, too: first what was only read, then a spare file, and last the
// films that have to stay.
func TestRoomForTwo(t *testing.T) {
	const part = 256 << 10
	const all = 120 * part // two thirds of it may be used
	home, s := t.TempDir(), &Shelf{}
	var ds [2]*Disk
	for i := range ds {
		b := newBox(t, 4000, 0)
		b.write("/read.mov", noise(1, 10*part))
		d, err := Connect(b.link, "Mia", "mia-pc", home, Options{Keep: 60 * part, Run: "one", Free: func() int64 { return all - used(home) }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { empty(d) })
		s.Add(fmt.Sprint("Disk ", i)).Set(d)
		save(t, d, "/stays.mov", noise(2, 10*part))
		d.Stay("/stays.mov", true)
		sent(t, d)
		ds[i] = d
	}
	one, two := ds[0], ds[1]
	readAll(t, two, "/read.mov")
	for end := time.Now().Add(20 * time.Second); two.C.Size() < 20*part && time.Now().Before(end); { // it is written down a little later
		time.Sleep(5 * time.Millisecond)
	}
	f, err := os.Create(filepath.Join(home, "spare"))
	if err == nil {
		err = f.Truncate(20 * part)
	}
	if err != nil {
		t.Fatal(err)
	}
	spare := two.C.Spare(f.Name(), 20*part)
	go func() { <-spare.Gone(); f.Close() }()
	look := func() { // it would not do that at once
		one.room.mu.Lock()
		one.room.at = time.Time{}
		one.room.mu.Unlock()
	}
	for i, x := range []struct {
		n    int // what somebody saves on the first disk
		left string
	}{{0, "40 true true"}, {28, "40 true true"}, {38, "30 true true"}, {48, "10 true true"}, {68, "10 true false"}, {78, "0 false false"}} {
		save(t, one, fmt.Sprintf("/own%d.mov", i), noise(uint64(i), x.n*part))
		emptied(t, two)
		if got := fmt.Sprint(two.C.Size()/part, here(t, two, "/stays.mov") != nil, here(t, one, "/stays.mov") != nil); got != x.left {
			t.Errorf("after a film with %d parts there are %s, want %s", x.n, got, x.left)
		}
		sent(t, one)
		look()
		if !one.room.could(nil, 79*part) || one.room.could(nil, 81*part) {
			t.Errorf("after a film with %d parts, a program may not save as much as it should", x.n)
		}
		one.C.shrink(all, false)
		emptied(t, one)
		look()
	}
}
