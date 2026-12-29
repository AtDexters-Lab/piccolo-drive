package link

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// program is a program that has a file open for reading and writing.
type program struct {
	t *testing.T
	h *Handle
}

func starts(t *testing.T, d *Disk, p string) program {
	t.Helper()
	h, err := d.Open(bg(t), p, true, wire.Waiting)
	if err != nil {
		t.Fatalf("opening %s: %v", p, err)
	}
	return program{t, h}
}

// free takes a lock if nobody has it.
func free(l lock) bool {
	select {
	case l <- struct{}{}:
		return true
	default:
		return false
	}
}

// reads checks how the file begins.
func (x program) reads(is []byte) {
	x.t.Helper()
	start := make([]byte, 20)
	if _, err := x.h.ReadAt(bg(x.t), start, 0); err != nil || !bytes.Equal(start, is[:20]) {
		x.t.Fatalf("it begins with %x (%v), and not with %x", start, err, is[:20])
	}
}

func (x program) writes(word string, at int) error {
	_, err := x.h.WriteAt(bg(x.t), []byte(word), int64(at))
	return err
}

// with is a file after a word was written into it.
func with(b []byte, word string, at int) []byte {
	b = bytes.Clone(b)
	copy(b[at:], word)
	return b
}

// has checks what is on the box: these files, in any order, and no others.
func (b *box) has(want map[string][]byte) {
	b.t.Helper()
	es, err := os.ReadDir(b.dir)
	if err != nil {
		b.t.Fatal(err)
	}
	for _, e := range es {
		if e.IsDir() {
			continue
		}
		got, _ := os.ReadFile(filepath.Join(b.dir, e.Name()))
		is, ok := want[e.Name()]
		if !ok {
			b.t.Errorf("on the box is also %s, with %d bytes", e.Name(), len(got))
		} else if !bytes.Equal(got, is) {
			from := 0
			for from < min(len(got), len(is)) && got[from] == is[from] {
				from++
			}
			b.t.Errorf("on the box %s has %d bytes, want %d, and is different from %d on", e.Name(), len(got), len(is), from)
		}
	}
	for name := range want {
		if _, err := os.Stat(filepath.Join(b.dir, name)); err != nil {
			b.t.Errorf("%s is not on the box", name)
		}
	}
}

// two is a box with a file that Raj has saved and Mia has read.
func two(t *testing.T, mbit float64, delay time.Duration, p string, first []byte) (b *box, raj, mia *Disk) {
	t.Helper()
	b = newBox(t, mbit, delay)
	raj, mia = b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	save(t, raj, p, first)
	sent(t, raj)
	until(t, "mia sees it", func() bool { i, err := mia.Stat(bg(t), p); return err == nil && !i.Arriving })
	readAll(t, mia, p)
	return
}

// sees waits until a file of this size is at p and complete.
func sees(t *testing.T, d *Disk, p string, size int) {
	t.Helper()
	until(t, fmt.Sprintf("%d bytes are at %s", size, p), func() bool {
		i, err := d.Stat(bg(t), p)
		return err == nil && i.Size == int64(size) && !i.Arriving
	})
}

// waiting says which goroutines wait for a lock.
func waiting() string {
	buf := make([]byte, 4<<20)
	var out []string
	for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if !strings.Contains(g, "Mutex.Lock") {
			continue
		}
		var all []string
		for _, l := range strings.Split(g, "\n") {
			if strings.Contains(l, "core/link/") {
				l, _, _ = strings.Cut(filepath.Base(l), " +")
				all = append(all, l)
			}
		}
		out = append(out, strings.Join(all, " <- "))
	}
	return strings.Join(out, "\n")
}

// The box takes its time. Meanwhile a rename waits for its answer, and so does
// a new file in a folder nobody has looked into. A program that writes into a
// file it has open needs no answer, and waits for neither of them.
func TestNobodyWaits(t *testing.T) {
	b := newBox(t, 400, 150*time.Millisecond) // 0.3 s for a question and its answer
	b.write("Footage/Day 1/there.txt", []byte("x"))
	d := b.disk("raj", t.TempDir())
	ctx := bg(t)
	names(t, d, "/")
	save(t, d, "/doc.aep", noise(1, 5000))
	save(t, d, "/old.tmp", noise(2, 5000))
	sent(t, d)
	x := starts(t, d, "/doc.aep")
	done := make(chan string, 3)
	do := func(what string, f func() error) {
		go func() {
			if err := f(); err != nil {
				what += ": " + err.Error()
			}
			done <- what
		}()
		time.Sleep(100 * time.Millisecond)
	}
	do("the rename", func() error { return d.Rename(ctx, "/old.tmp", "/new.tmp", false, wire.Waiting) })
	do("the new file", func() error {
		h, err := d.Create(ctx, "/Footage/Day 1/new.txt", wire.Waiting)
		if err == nil {
			h.Close()
		}
		return err
	})
	do("the write", func() error { return x.writes("again", 100) })
	var order []string
	for range 3 {
		select {
		case s := <-done:
			order = append(order, s)
		case <-time.After(5 * time.Second):
			t.Fatalf("they wait for each other; done: %q\n%s", order, waiting())
		}
	}
	if order[0] != "the write" {
		t.Errorf("it went in this order: %q", order)
	}
	x.h.Close()
}

// Ordinary work, all at once: Mia and Raj copy small files into the same
// folder, a program of his saves by renaming, and another one changes small
// files, one after the other.
func TestDenseWork(t *testing.T) {
	b := newBox(t, 50, 25*time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := raj.Mkdir(ctx, "/Photos"); err != nil {
		t.Fatal(err)
	}
	until(t, "mia sees the folder", func() bool { i, err := mia.Stat(ctx, "/Photos"); return err == nil && i.Dir })
	lists := map[string][]byte{}
	for i := range 40 {
		name := fmt.Sprintf("list %d.xmp", i)
		lists[name] = noise(uint64(1000+i), 5000)
		save(t, raj, "/"+name, lists[name])
	}
	film := noise(2, 50_000)
	save(t, raj, "/film.aep", film)
	sent(t, raj)
	var steps [4]atomic.Int64
	var stop atomic.Bool
	ended := make(chan error, 4)
	work := func(k int, pause time.Duration, f func(i int) error) {
		go func() {
			for i := 0; !stop.Load(); i++ {
				time.Sleep(pause)
				if err := f(i); err != nil {
					ended <- fmt.Errorf("worker %d, step %d: %w", k, i, err)
					return
				}
				steps[k].Add(1)
			}
			ended <- nil
		}()
	}
	work(0, 30*time.Millisecond, func(i int) error {
		return trySave(ctx, mia, fmt.Sprintf("/Photos/mia %d.jpg", i), noise(uint64(i), 3000))
	})
	work(1, 10*time.Millisecond, func(i int) error {
		return trySave(ctx, raj, fmt.Sprintf("/Photos/raj %d.jpg", i), noise(uint64(i), 3100))
	})
	work(2, 50*time.Millisecond, func(i int) error {
		data := noise(uint64(i), 50_000)
		if err := trySave(ctx, raj, "/film.tmp", data); err != nil {
			return err
		}
		err := raj.Rename(ctx, "/film.tmp", "/film.aep", true, wire.Waiting)
		if err == nil {
			film = data
		}
		return err
	})
	work(3, 20*time.Millisecond, func(i int) error {
		name := fmt.Sprintf("list %d.xmp", i%40)
		h, err := raj.Open(ctx, "/"+name, true, wire.Waiting)
		if err != nil {
			return err
		}
		defer h.Close()
		at := i % 5000
		lists[name][at] = byte(i)
		_, err = h.WriteAt(ctx, []byte{byte(i)}, int64(at))
		return err
	})
	all := func() (n int64) {
		for k := range steps[1:] {
			n += steps[k+1].Load()
		}
		return
	}
	last, since := int64(0), time.Now()
	for start := time.Now(); time.Since(start) < 6*time.Second; time.Sleep(100 * time.Millisecond) {
		if now := all(); now != last {
			last, since = now, time.Now()
		}
	}
	for time.Since(since) > time.Second && all() == last { // the last seconds were quiet
		if time.Since(since) > 5*time.Second {
			t.Fatalf("nothing goes on for raj after %d steps\n%s", last, waiting())
		}
		time.Sleep(100 * time.Millisecond)
	}
	stop.Store(true)
	for range 4 {
		select {
		case err := <-ended:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("somebody still waits after %d steps\n%s", last, waiting())
		}
	}
	sent(t, raj, mia)
	lists["film.aep"] = film
	b.has(lists)
	for i := range steps[1].Load() {
		b.same(fmt.Sprintf("Photos/raj %d.jpg", i), noise(uint64(i), 3100))
	}
	t.Logf("steps: %d, %d, %d, %d", steps[0].Load(), steps[1].Load(), steps[2].Load(), steps[3].Load())
}

// Whatever happens to the name, a program that has a file open goes on with
// that file. What it writes is in there, in a copy of it, or refused, but never
// in another file.
func TestItsOwnFile(t *testing.T) {
	first, hers := noise(1, 5000), noise(2, 6000)
	again := with(first, "again", 100)

	// Mia has saved it. Another program here opens hers and changes it.
	for _, when := range []string{"on its way", "complete"} {
		t.Run("another version, "+when, func(t *testing.T) {
			t.Parallel()
			b, raj, mia := two(t, 400, time.Millisecond, "/e.aep", first)
			x := starts(t, raj, "/e.aep")
			x.reads(first)
			save(t, mia, "/e.aep", hers)
			sent(t, mia)
			sees(t, raj, "/e.aep", len(hers))
			y := starts(t, raj, "/e.aep")
			y.reads(hers)
			if err := y.writes("third", 3000); err != nil {
				t.Fatal(err)
			}
			if when == "complete" {
				y.h.Close()
				sent(t, raj)
			}
			want := map[string][]byte{"e.aep": with(hers, "third", 3000)}
			if err := x.writes("again", 100); err == nil {
				want["e (raj).aep"] = again
			} else if !Is(err, wire.Busy) {
				t.Error(err)
			}
			x.h.Close()
			y.h.Close()
			sent(t, raj, mia)
			b.has(want)
		})
	}

	// Another program here saves it by putting a new one in its place.
	for _, when := range []string{"on its way", "complete"} {
		t.Run("replaced here, "+when, func(t *testing.T) {
			t.Parallel()
			b := newBox(t, 8, time.Millisecond)
			raj := b.disk("raj", t.TempDir())
			next := noise(3, 1<<20)
			save(t, raj, "/e.aep", first)
			sent(t, raj)
			x := starts(t, raj, "/e.aep")
			x.reads(first)
			save(t, raj, "/e.tmp", next)
			if err := raj.Rename(bg(t), "/e.tmp", "/e.aep", true, wire.Waiting); err != nil {
				t.Fatal(err)
			}
			if when == "complete" {
				sent(t, raj)
			}
			want := map[string][]byte{"e.aep": next}
			if err := x.writes("again", 100); err == nil {
				want["e (raj).aep"] = again
			} else if !Is(err, wire.Busy) {
				t.Error(err)
			}
			x.h.Close()
			sent(t, raj)
			b.has(want)
		})
	}

	// Another program here has changed it, and that is complete. Then it gets
	// another name, and a new one comes to the old name.
	t.Run("renamed after a change", func(t *testing.T) {
		t.Parallel()
		b := newBox(t, 8, time.Millisecond)
		raj := b.disk("raj", t.TempDir())
		next := noise(3, 1<<20)
		save(t, raj, "/e.aep", first)
		sent(t, raj)
		x, y := starts(t, raj, "/e.aep"), starts(t, raj, "/e.aep")
		if err := y.writes("raj", 2000); err != nil {
			t.Fatal(err)
		}
		x.reads(first)
		y.h.Close()
		sent(t, raj)
		if err := raj.Rename(bg(t), "/e.aep", "/e.bak", false, wire.Waiting); err != nil {
			t.Fatal(err)
		}
		save(t, raj, "/e.aep", next)
		x.reads(first)
		if err := x.writes("again", 100); err != nil {
			t.Error(err)
		}
		x.h.Close()
		sent(t, raj)
		b.has(map[string][]byte{"e.aep": next, "e.bak": with(again, "raj", 2000)})
	})

	// Raj's change is put aside because Mia was faster. A third program opens
	// and changes hers, and the second one goes on with his.
	t.Run("put aside", func(t *testing.T) {
		t.Parallel()
		b, raj, mia := two(t, 400, time.Millisecond, "/e.aep", first)
		x, y := starts(t, raj, "/e.aep"), starts(t, raj, "/e.aep")
		x.reads(first)
		if err := y.writes("raj", 2000); err != nil {
			t.Fatal(err)
		}
		save(t, mia, "/e.aep", hers)
		sent(t, mia)
		y.h.Close()
		until(t, "his is put aside", func() bool { return raj.O.At("/e (raj).aep") != nil })
		sees(t, raj, "/e.aep", len(hers))
		z := starts(t, raj, "/e.aep")
		z.reads(hers)
		if err := z.writes("third", 3000); err != nil {
			t.Fatal(err)
		}
		x.reads(first)
		if err := x.writes("again", 100); err != nil {
			t.Error(err)
		}
		x.h.Close()
		z.h.Close()
		sent(t, raj, mia)
		b.has(map[string][]byte{"e.aep": with(hers, "third", 3000), "e (raj).aep": with(again, "raj", 2000)})
	})

	// Raj has a film on its way, and Mia puts it where the open file was. The
	// program is told that it cannot write there. Then the film leaves again.
	t.Run("a film came and went", func(t *testing.T) {
		t.Parallel()
		b, raj, mia := two(t, 8, time.Millisecond, "/x.aep", first)
		film := noise(4, 4<<20)
		ctx := bg(t)
		x := starts(t, raj, "/x.aep")
		x.reads(first)
		save(t, raj, "/y.mov", film)
		if err := mia.Remove(ctx, "/x.aep", wire.Background); err != nil {
			t.Fatal(err)
		}
		until(t, "mia moves it", func() bool { return mia.Rename(ctx, "/y.mov", "/x.aep", false, wire.Background) == nil })
		until(t, "raj's app follows it", func() bool { y := raj.O.At("/x.aep"); return y != nil && y.Entry().Size == int64(len(film)) })
		if err := x.writes("again", 100); !Is(err, wire.Busy) {
			t.Errorf("writing where the film is: %v", err)
		}
		until(t, "raj moves it back", func() bool { return raj.Rename(ctx, "/x.aep", "/y.mov", false, wire.Background) == nil })
		want := map[string][]byte{"y.mov": film}
		if err := x.writes("again", 100); err == nil {
			want["x.aep"] = again
		} else if !Is(err, wire.Busy) {
			t.Error(err)
		}
		x.h.Close()
		sent(t, raj, mia)
		b.has(want)
	})

	// Raj's program saves by renaming, and Mia was faster, so his goes to
	// "e (raj).aep". In that moment another program of his opens hers.
	t.Run("opened during a rename", func(t *testing.T) {
		t.Parallel()
		b, raj, mia := two(t, 8, 100*time.Millisecond, "/e.aep", first)
		ctx := bg(t)
		his := noise(3, 1<<20)
		readAll(t, raj, "/e.aep")
		save(t, mia, "/e.aep", hers)
		sent(t, mia)
		sees(t, raj, "/e.aep", len(hers))
		// A preview has fetched it, which does not count as seen.
		p, err := raj.Open(ctx, "/e.aep", false, wire.Background)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.ReadAt(ctx, make([]byte, len(hers)), 0); err != nil {
			t.Fatal(err)
		}
		p.Close()
		save(t, raj, "/e.tmp", his)
		until(t, "the box has heard of it", func() bool {
			i, err := mia.Stat(ctx, "/e.tmp")
			return err == nil && i.Arriving
		})
		var began atomic.Bool
		hears := func(_, p string) bool { began.Store(began.Load() || p == "/v1/move"); return false }
		b.lose.Store(&hears)
		renamed := make(chan error, 1)
		go func() { renamed <- raj.Rename(ctx, "/e.tmp", "/e.aep", true, wire.Waiting) }()
		until(t, "the box hears of it", began.Load) // and its answer takes a moment
		x := starts(t, raj, "/e.aep")
		x.reads(hers)
		if err := <-renamed; err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		if err := x.writes("again", 100); err != nil {
			t.Error(err)
		}
		x.h.Close()
		sent(t, raj, mia)
		b.has(map[string][]byte{"e.aep": with(hers, "again", 100), "e (raj).aep": his})
	})

	// Mia has saved a longer one. A program that adds something at the end does
	// that where its own file ends.
	t.Run("its own size", func(t *testing.T) {
		t.Parallel()
		b, raj, mia := two(t, 400, time.Millisecond, "/list.log", first)
		x := starts(t, raj, "/list.log")
		x.reads(first)
		save(t, mia, "/list.log", hers)
		sent(t, mia)
		sees(t, raj, "/list.log", len(hers))
		i, err := x.h.Info(bg(t))
		if err != nil || i.Size != int64(len(first)) {
			t.Errorf("its size is %d (%v)", i.Size, err)
		}
		if err := x.writes("the end", int(i.Size)); err != nil {
			t.Error(err)
		}
		x.h.Close()
		sent(t, raj, mia)
		b.has(map[string][]byte{"list.log": hers, "list (raj).log": append(bytes.Clone(first), "the end"...)})
	})
}

// Programs on one computer that have the same file open see each other's
// changes, whether these are on their way or complete.
func TestTwoWriters(t *testing.T) {
	list := noise(1, 5000)
	b := newBox(t, 400, time.Millisecond)
	raj := b.disk("raj", t.TempDir())
	save(t, raj, "/list.log", list)
	sent(t, raj)
	complete := func() {
		t.Helper()
		until(t, "the box has all of it", func() bool {
			d := raj.O.At("/list.log")
			if d == nil {
				return true
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			return d.idle // a program may still write to it
		})
	}
	x := starts(t, raj, "/list.log") // never reads
	for i, word := range []string{"one", "two", "three"} {
		y := starts(t, raj, "/list.log")
		y.reads(list)
		if err := y.writes(word, 1000*(i+1)); err != nil {
			t.Fatal(err)
		}
		y.h.Close()
		list = with(list, word, 1000*(i+1))
		if i == 1 {
			continue
		}
		complete()
		if err := x.writes(word, 1000*(i+1)+500); err != nil {
			t.Fatal(err)
		}
		list = with(list, word, 1000*(i+1)+500)
	}
	x.h.Close()
	sent(t, raj)
	b.has(map[string][]byte{"list.log": list})
}

// A program here has read /x.aep. Mia deletes that and gives its name to a film.
// Then the program saves its own file once more. It has never seen the film, so
// both stay, whatever way it saves.
func TestCameByItself(t *testing.T) {
	old, film, next := noise(1, 6000), noise(2, 3<<20), noise(3, 7000)
	came := func(t *testing.T, what string) (b *box, raj, mia *Disk) {
		t.Helper()
		b, raj, mia = two(t, 8, time.Millisecond, "/x.aep", old)
		ctx := bg(t)
		readAll(t, raj, "/x.aep")
		from := raj
		if what == "hers" {
			from = mia
		}
		save(t, from, "/y.mov", film)
		if what == "landed" || what == "hers" {
			sent(t, from)
		}
		if err := mia.Remove(ctx, "/x.aep", wire.Background); err != nil {
			t.Fatal(err)
		}
		until(t, "mia moves it", func() bool { return mia.Rename(ctx, "/y.mov", "/x.aep", false, wire.Background) == nil })
		until(t, "raj's app knows it", func() bool {
			i, err := raj.Stat(ctx, "/x.aep")
			return err == nil && i.Size == int64(len(film))
		})
		if what == "later" { // it is complete before the program saves again
			sent(t, raj)
		}
		return
	}
	// The box answers every part of the film, and says where that is by now.
	answer := func(raj *Disk) {
		raj.O.mu.Lock()
		all := slices.Collect(maps.Values(raj.O.drafts))
		raj.O.mu.Unlock()
		for _, x := range all {
			if x.info().Size == int64(len(film)) && free(x.turn) { // or it is being completed
				x.follow(x.id, raj.O.count.Add(1), wire.Place{Path: "/x.aep"})
				x.turn.Unlock()
			}
		}
	}
	saves := func(t *testing.T, raj *Disk, way string) error {
		t.Helper()
		ctx := bg(t)
		if way == "empties it" {
			h, err := raj.Open(ctx, "/x.aep", true, wire.Waiting)
			if err != nil {
				return err
			}
			defer h.Close()
			if err = h.Truncate(ctx, 0); err == nil {
				_, err = h.WriteAt(ctx, next, 0)
			}
			return err
		}
		if way == "deletes it" {
			if err := raj.Remove(ctx, "/x.aep", wire.Waiting); err != nil && !Is(err, wire.NotFound) {
				return err
			}
			answer(raj)
			return trySave(ctx, raj, "/x.aep", next)
		}
		save(t, raj, "/x.tmp", next)
		if way == "renames" {
			return raj.Rename(ctx, "/x.tmp", "/x.aep", true, wire.Waiting)
		}
		err := raj.Rename(ctx, "/x.aep", "/x.bak", true, wire.Waiting)
		kept := err == nil
		if err != nil && !Is(err, wire.NotFound) {
			return err
		}
		answer(raj)
		if err = raj.Rename(ctx, "/x.tmp", "/x.aep", false, wire.Waiting); err == nil && kept {
			err = raj.Remove(ctx, "/x.bak", wire.Waiting)
		}
		return err
	}
	for _, what := range []string{"his", "his, and it was told", "later", "landed", "hers"} {
		for _, way := range []string{"renames", "deletes it", "empties it", "keeps a backup"} {
			t.Run(what+", the program "+way, func(t *testing.T) {
				t.Parallel()
				b, raj, mia := came(t, what)
				if what == "his, and it was told" {
					answer(raj)
				}
				want := map[string][]byte{"x.aep": film, "x (raj).aep": next}
				if err := saves(t, raj, way); err != nil {
					// Nobody can change what is still arriving.
					if !strings.HasPrefix(what, "his") || way != "empties it" || !Is(err, wire.Busy) {
						t.Error(err)
					}
					delete(want, "x (raj).aep")
				}
				sent(t, raj, mia)
				b.has(want)
			})
		}
	}
	// The program has saved its own beside the film, which is still arriving. Then
	// Raj deletes the film, or a program that has read it saves over it.
	for _, way := range []string{"a person deletes it", "a program deletes it", "a program renames", "a person replaces it"} {
		t.Run("his, and later "+way, func(t *testing.T) {
			t.Parallel()
			b, raj, mia := came(t, "his")
			ctx := bg(t)
			if err := saves(t, raj, "deletes it"); err != nil {
				t.Fatal(err)
			}
			until(t, "his program's file is beside it", func() bool {
				i, err := raj.Stat(ctx, "/x.aep")
				return raj.O.At("/x (raj).aep") != nil && err == nil && i.Size == int64(len(film))
			})
			want := map[string][]byte{"x (raj).aep": next}
			class := wire.Background
			if strings.HasPrefix(way, "a program") {
				h, err := raj.Open(ctx, "/x.aep", false, wire.Waiting)
				if err != nil {
					t.Fatal(err)
				}
				start := make([]byte, 20)
				if _, err := h.ReadAt(ctx, start, 0); err != nil || !bytes.Equal(start, film[:20]) {
					t.Fatalf("it begins with %x (%v)", start, err)
				}
				h.Close()
				class = wire.Waiting
			}
			var err error
			if strings.HasSuffix(way, "deletes it") {
				err = raj.Remove(ctx, "/x.aep", class)
			} else {
				want["x.aep"] = noise(5, 8000)
				save(t, raj, "/x.tmp", want["x.aep"])
				err = raj.Rename(ctx, "/x.tmp", "/x.aep", true, class)
			}
			if err != nil {
				t.Fatal(err)
			}
			sent(t, raj, mia)
			b.has(want)
		})
	}
	// Once a program here has read the film at its new name, it is what is there.
	for _, what := range []string{"his", "his, and it was told", "later", "landed", "hers"} {
		t.Run(what+", and it was read", func(t *testing.T) {
			t.Parallel()
			b, raj, mia := came(t, what)
			if what == "his, and it was told" {
				answer(raj)
			}
			readAll(t, raj, "/x.aep")
			if err := saves(t, raj, "renames"); err != nil {
				t.Error(err)
			}
			sent(t, raj, mia)
			b.has(map[string][]byte{"x.aep": next})
		})
	}
}

// Raj and Mia save the same document at the same time, and their programs give
// the new file the same name before they put it in its place. So one of them
// writes over the new file of the other. Both saves stay all the same.
func TestSameTemporaryName(t *testing.T) {
	const doc, tmp = "/scene.aep", "/scene.aep.tmp"
	his, hers := noise(1, 9000), noise(2, 8000)
	for _, first := range []string{"raj", "mia"} {
		for _, replace := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s is first, replace %v", first, replace), func(t *testing.T) {
				t.Parallel()
				b, raj, mia := two(t, 100, 5*time.Millisecond, doc, noise(3, 7000))
				ctx := bg(t)
				readAll(t, raj, doc)
				save(t, raj, tmp, his)
				sent(t, raj)
				sees(t, mia, tmp, len(his))
				save(t, mia, tmp, hers) // she takes it for an old one of her own
				put := func(d *Disk) error {
					t.Helper()
					if !replace {
						if err := d.Remove(ctx, doc, wire.Waiting); err != nil && !Is(err, wire.NotFound) {
							t.Fatal(err)
						}
					}
					return d.Rename(ctx, tmp, doc, replace, wire.Waiting)
				}
				one, other, want := raj, mia, map[string][]byte{"scene.aep": his, "scene (mia).aep": hers}
				if first == "mia" {
					one, other, want = mia, raj, map[string][]byte{"scene (raj).aep": his, "scene.aep": hers}
				}
				if err := put(one); err != nil {
					t.Fatal(err)
				}
				if err := put(other); first == "mia" && Is(err, wire.NotFound) {
					delete(want, "scene (raj).aep") // she has taken his new file away, and his program says so
				} else if err != nil {
					t.Fatal(err)
				}
				sent(t, raj, mia)
				b.has(want)
			})
		}
	}
}

// A program sets the time of the file it has open. If Mia has put another one in
// its place, that one keeps its own.
func TestTimeOfAnOlderOne(t *testing.T) {
	const doc = "/scene.aep"
	_, raj, mia := two(t, 100, time.Millisecond, doc, noise(1, 6000))
	ctx := bg(t)
	x := starts(t, raj, doc)
	defer x.h.Close()
	x.reads(noise(1, 6000))
	save(t, mia, "/scene.tmp", noise(2, 7000))
	if err := mia.Rename(ctx, "/scene.tmp", doc, true, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	sent(t, mia)
	hers, err := mia.Stat(ctx, doc)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // before and after his app hears of hers
		if err := x.h.SetTime(ctx, 1_000_000); err != nil {
			t.Error(err)
		}
		sees(t, raj, doc, 7000)
	}
	if i, err := raj.Stat(ctx, doc); err != nil || i.MTime != hers.MTime {
		t.Errorf("hers is from %d now (%v), and not from %d", i.MTime, err, hers.MTime)
	}
}

// Raj's program writes to a new file and then does nothing for a while, but
// keeps it open. Mia sees all of what it has written, and what it cuts off.
func TestCalmWhileOpen(t *testing.T) {
	b := newBox(t, 50, time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	ctx := bg(t)
	names(t, mia, "/")
	h, err := raj.Create(ctx, "/render.log", wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	data := noise(1, 900_000)
	if _, err := h.WriteAt(ctx, data, 0); err != nil {
		t.Fatal(err)
	}
	size := func(n int) {
		t.Helper()
		until(t, fmt.Sprintf("mia sees %d bytes", n), func() bool { i, err := mia.Stat(ctx, "/render.log"); return err == nil && i.Size == int64(n) })
		if got := readAll(t, mia, "/render.log"); !bytes.Equal(got, data[:n]) {
			t.Errorf("mia reads %d bytes, and not the first %d", len(got), n)
		}
	}
	size(len(data))
	if err := h.Truncate(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt(ctx, data[:10], 0); err != nil {
		t.Fatal(err)
	}
	size(1000)
}

// Both change a few bytes in the same clip, as some programs do when they
// import one. Raj's comes second and gets a name of its own. The box makes it
// from the version it keeps, so that his computer does not have to fetch the
// clip, and he can move it or save something else meanwhile.
func TestBothChangeOneClip(t *testing.T) {
	for _, how := range []string{"nothing else", "moves it", "deletes it"} {
		t.Run(how, func(t *testing.T) {
			b := newBox(t, 40, 5*time.Millisecond) // the clip takes 4 s
			raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
			ctx := bg(t)
			clip := noise(1, 20_000_000)
			save(t, mia, "/clip.mov", clip)
			save(t, raj, "/notes.txt", noise(5, 1000))
			sent(t, raj, mia)
			sees(t, raj, "/clip.mov", len(clip))
			x, y := starts(t, raj, "/clip.mov"), starts(t, mia, "/clip.mov")
			x.reads(clip)
			y.reads(clip)
			if err := y.writes("hers", 100); err != nil {
				t.Fatal(err)
			}
			y.h.Close()
			sent(t, mia)
			if err := x.writes("his", 5_000_000); err != nil {
				t.Fatal(err)
			}
			x.h.Close()
			before, began := b.moved(), time.Now()
			until(t, "his has a name of its own", func() bool { _, err := raj.Stat(ctx, "/clip (raj).mov"); return err == nil })
			at := "/clip (raj).mov"
			switch how {
			case "moves it":
				at = "/used.mov"
				if err := raj.Rename(ctx, "/clip (raj).mov", at, false, wire.Background); err != nil {
					t.Error(err)
				}
			case "deletes it":
				at = ""
				if err := raj.Remove(ctx, "/clip (raj).mov", wire.Background); err != nil {
					t.Error(err)
				}
			}
			save(t, raj, "/notes.tmp", noise(6, 1000))
			if err := raj.Rename(ctx, "/notes.tmp", "/notes.txt", true, wire.Waiting); err != nil {
				t.Error(err)
			}
			// The clip would take 4 s. Each time something is renamed, a busy disk may take a second.
			if d := time.Since(began); d > 3*time.Second {
				t.Errorf("he had to wait for %v", d)
			}
			sent(t, raj, mia)
			if n := b.moved() - before; n > 4_000_000 {
				t.Errorf("%d bytes went over the line for a change of a few", n)
			}
			want := map[string][]byte{"clip.mov": with(clip, "hers", 100), "notes.txt": noise(6, 1000)}
			if at != "" {
				want[at[1:]] = with(clip, "his", 5_000_000)
			}
			b.has(want)
		})
	}
}

// The box is busy with a file for long, or the line hangs. Whoever wants to
// rename or delete that file hears so in time, and other files are not
// concerned.
func TestNoWaitWithoutEnd(t *testing.T) {
	b := newBox(t, 1000, time.Millisecond)
	raj := b.disk("raj", t.TempDir())
	ctx := bg(t)
	if err := raj.Mkdir(ctx, "/scenes"); err != nil {
		t.Fatal(err)
	}
	save(t, raj, "/other.aep", noise(1, 1000))
	sent(t, raj)
	h, err := raj.Create(ctx, "/scenes/film.mov", wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt(ctx, noise(2, 1000), 0); err != nil {
		t.Fatal(err)
	}
	x := raj.O.At("/scenes/film.mov")
	x.turn.Lock()
	var all sync.WaitGroup
	for what, f := range map[string]func(ctx context.Context) error{
		"renaming it": func(ctx context.Context) error {
			return raj.Rename(ctx, "/scenes/film.mov", "/scenes/a.mov", false, wire.Waiting)
		},
		"putting another one there": func(ctx context.Context) error {
			return raj.Rename(ctx, "/other.aep", "/scenes/film.mov", true, wire.Waiting)
		},
		"renaming its folder": func(ctx context.Context) error { return raj.Rename(ctx, "/scenes", "/old", false, wire.Background) },
		"deleting it":         func(ctx context.Context) error { return raj.Remove(ctx, "/scenes/film.mov", wire.Background) },
	} {
		all.Add(1)
		go func() {
			defer all.Done()
			soon, stop := context.WithTimeout(ctx, 500*time.Millisecond)
			defer stop()
			began := time.Now()
			err := f(soon)
			if d := time.Since(began); err == nil || d > time.Second {
				t.Errorf("%s: %v after %v", what, err, d)
			}
		}()
	}
	done := make(chan struct{})
	go func() { all.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("somebody still waits")
	}
	if err := raj.Rename(ctx, "/other.aep", "/new.aep", false, wire.Waiting); err != nil {
		t.Errorf("another file: %v", err)
	}
	x.turn.Unlock()
	h.Close()
	sent(t, raj)
	b.same("scenes/film.mov", noise(2, 1000))
	b.has(map[string][]byte{"new.aep": noise(1, 1000)})
}

// A program writes a film and then begins again from the start, to the same
// name. In the middle of that our app is killed, or the power goes. What the
// program has written by then arrives, or the older film stays. It is never a
// mixture of both, and nothing waits for the rest of the first one.
func TestStoppedWhileBeginningAgain(t *testing.T) {
	for _, how := range []string{"a new one", "an older one", "one with a change"} {
		for _, power := range []bool{false, true} {
			for _, size := range []int{1_500_000, 4_500_000} {
				t.Run(fmt.Sprintf("%s/power cut %v/%d", how, power, size), func(t *testing.T) {
					t.Parallel()
					b := newBox(t, 16, 2*time.Millisecond) // 2 MB in a second
					home := t.TempDir()
					raj, mia := b.disk("raj", home), b.disk("mia", t.TempDir())
					powerMayGo(raj)
					ctx := bg(t)
					first, second := noise(1, 4_000_000), noise(2, size)
					by := raj
					if how != "a new one" {
						by = mia
					}
					save(t, by, "/film.mov", first)
					if by == raj {
						x := raj.O.At("/film.mov")
						until(t, "a part of it is on the box", func() bool {
							x.mu.Lock()
							defer x.mu.Unlock()
							return x.safe == x.edits && x.sent.Len() > 0
						})
					} else {
						sent(t, mia)
						sees(t, raj, "/film.mov", len(first))
					}
					h, err := raj.Open(ctx, "/film.mov", true, wire.Waiting)
					if err != nil {
						t.Fatal(err)
					}
					if how == "one with a change" {
						if _, err := h.WriteAt(ctx, []byte("a change"), 3_000_000); err != nil {
							t.Fatal(err)
						}
						if err := h.Sync(); err != nil {
							t.Fatal(err)
						}
					}
					if err := h.Truncate(ctx, 0); err != nil {
						t.Fatal(err)
					}
					if _, err := h.WriteAt(ctx, second, 0); err != nil {
						t.Fatal(err)
					}
					if power {
						powerCut(raj, home, rand.New(rand.NewPCG(uint64(size), 7)))
					} else {
						killed(raj)
					}
					raj = b.disk("raj", home)
					sent(t, raj)
					switch got, err := os.ReadFile(filepath.Join(b.dir, "film.mov")); {
					case !power && how != "an older one":
						b.has(map[string][]byte{"film.mov": second})
					case bytes.Equal(got, second):
					case how == "a new one" && os.IsNotExist(err): // the box never had all of it, and here it was emptied
					case how != "a new one" && bytes.Equal(got, first): // nothing was noted yet, or nothing was safe
					default:
						t.Errorf("the film has %d bytes now (%v)", len(got), err)
					}
				})
			}
		}
	}
}

// Raj copies a film. Meanwhile somebody puts another one in its place, and the
// box has no room to keep the first. The copy is one of the two, or it fails.
// It is never the beginning of one and the end of the other.
func TestCopiedWhileReplaced(t *testing.T) {
	for _, kept := range []bool{true, false} {
		t.Run(fmt.Sprintf("kept %v", kept), func(t *testing.T) {
			b := newBox(t, 400, time.Millisecond)
			raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
			ctx := bg(t)
			first, second := noise(1, 30_000_000), noise(2, 30_000_000)
			save(t, mia, "/film.mov", first)
			sent(t, mia)
			sees(t, raj, "/film.mov", len(first))
			var open, begun []*Handle
			for _, class := range []int{wire.Waiting, wire.Background} {
				for _, list := range []*[]*Handle{&open, &begun} {
					h, err := raj.Open(ctx, "/film.mov", false, class)
					if err != nil {
						t.Fatal(err)
					}
					defer h.Close()
					*list = append(*list, h)
				}
			}
			for _, h := range begun {
				if _, err := h.ReadAt(ctx, make([]byte, 1<<20), 0); err != nil {
					t.Fatal(err)
				}
			}
			readAll(t, mia, "/film.mov")
			save(t, mia, "/film.tmp", second)
			if err := mia.Rename(ctx, "/film.tmp", "/film.mov", true, wire.Waiting); err != nil {
				t.Fatal(err)
			}
			sent(t, mia)
			until(t, "raj hears of it", func() bool { i, err := raj.Stat(ctx, "/film.mov"); return err == nil && i.Added && !i.Arriving })
			if !kept {
				if err := os.RemoveAll(filepath.Join(b.dir, ".piccolo", "older")); err != nil {
					t.Fatal(err)
				}
			}
			end := make([]byte, 1<<20)
			for _, h := range begun {
				n, err := h.ReadAt(ctx, end, int64(len(first)-len(end)))
				if kept && (err != nil || !bytes.Equal(end[:n], first[len(first)-len(end):])) {
					t.Errorf("class %d does not read on in the first film (%v)", h.Class(), err)
				}
				if !kept && !Is(err, wire.Changed) && !Is(err, wire.NotFound) {
					t.Errorf("class %d reads %d bytes of another film (%v)", h.Class(), n, err)
				}
			}
			for _, h := range open { // they have seen nothing of the first one
				is := first
				if !kept {
					is = second
				}
				got := make([]byte, len(is))
				if n, err := h.ReadAt(ctx, got, 0); n != len(is) || !bytes.Equal(got, is) {
					t.Errorf("class %d reads %d bytes, and not the right ones (%v)", h.Class(), n, err)
				}
			}
		})
	}
}

// The box carries out the last step of a save, a rename, and its answer gets
// lost. The program gives up and says that it could not save, so the person
// saves again. That is no conflict: nobody else was there.
func TestAnswerLostWhileSaving(t *testing.T) {
	for _, landed := range []bool{true, false} {
		for _, cleans := range []bool{true, false} {
			t.Run(fmt.Sprintf("the box has all of it %v/cleans up %v", landed, cleans), func(t *testing.T) {
				b := newBox(t, 100, 5*time.Millisecond)
				raj := b.disk("raj", t.TempDir())
				ctx := bg(t)
				save(t, raj, "/doc.aep", noise(1, 50_000))
				sent(t, raj)
				readAll(t, raj, "/doc.aep")
				save(t, raj, "/doc.tmp", noise(2, 6_000_000)) // half a second
				if landed {
					sent(t, raj)
				} else {
					x := raj.O.At("/doc.tmp")
					until(t, "a part of it is on the box", func() bool { x.mu.Lock(); defer x.mu.Unlock(); return x.sent.Len() > 0 })
				}
				cut := func(what string) {
					if what == "/v1/move" {
						b.after.Store(nil)
						b.cut(true)
					}
				}
				b.after.Store(&cut)
				soon, stop := context.WithTimeout(ctx, time.Second)
				err := raj.Rename(soon, "/doc.tmp", "/doc.aep", true, wire.Waiting)
				stop()
				if err == nil {
					t.Fatal("the answer was not lost")
				}
				if cleans {
					soon, stop := context.WithTimeout(ctx, 300*time.Millisecond)
					raj.Remove(soon, "/doc.tmp", wire.Waiting)
					stop()
				}
				b.after.Store(nil)
				b.cut(false)
				last := noise(3, 70_000)
				save(t, raj, "/doc.new", last)
				if err := raj.Rename(ctx, "/doc.new", "/doc.aep", true, wire.Waiting); err != nil {
					t.Fatal(err)
				}
				sent(t, raj)
				b.has(map[string][]byte{"doc.aep": last})
			})
		}
	}
}

// The box deletes a document, its answer gets lost and the line stays away for
// longer than he waits. Then he saves the document again.
func TestGoneUnheard(t *testing.T) {
	for _, landed := range []bool{true, false} {
		for _, how := range []string{"in its place", "beside it"} {
			for _, before := range []bool{true, false} {
				t.Run(fmt.Sprintf("the box has all of it %v/%s/an older one on the box %v", landed, how, before), func(t *testing.T) {
					t.Parallel()
					b := newBox(t, 100, 5*time.Millisecond)
					raj := b.disk("raj", t.TempDir())
					ctx := bg(t)
					names(t, raj, "/")
					if before {
						save(t, raj, "/doc.aep", noise(1, 50_000))
						sent(t, raj)
						readAll(t, raj, "/doc.aep")
					}
					save(t, raj, "/doc.aep", noise(2, 6_000_000))
					if landed {
						sent(t, raj)
					} else {
						x := raj.O.At("/doc.aep")
						until(t, "a part of it is on the box", func() bool { x.mu.Lock(); defer x.mu.Unlock(); return x.sent.Len() > 0 })
					}
					cut := func(what string) {
						if what == "/v1/remove" {
							b.after.Store(nil)
							b.cut(true)
						}
					}
					b.after.Store(&cut)
					soon, stop := context.WithTimeout(ctx, time.Second)
					err := raj.Remove(soon, "/doc.aep", wire.Waiting)
					if stop(); err == nil {
						t.Fatal("the answer was not lost")
					}
					b.after.Store(nil)
					b.cut(false)
					last := noise(3, 70_000)
					if how == "beside it" {
						save(t, raj, "/doc.new", last)
						if err := raj.Rename(ctx, "/doc.new", "/doc.aep", true, wire.Waiting); err != nil {
							t.Fatal(err)
						}
					} else {
						save(t, raj, "/doc.aep", last)
					}
					sent(t, raj)
					b.has(map[string][]byte{"doc.aep": last})
				})
			}
		}
	}
}

// The app is started four times in a few seconds. What it asks the box last must
// not look older than what it asked in between, or nothing is sent any more.
func TestStartedAgainAndAgain(t *testing.T) {
	b := newBox(t, 16, time.Millisecond) // 2 MB in a second
	home := t.TempDir()
	raj := b.disk("raj", home)
	film := noise(1, 5_000_000)
	save(t, raj, "/film.mov", film)
	x := raj.O.At("/film.mov")
	until(t, "a part of it is on the box", func() bool {
		x.mu.Lock()
		defer x.mu.Unlock()
		return x.safe == x.edits && x.sent.Len() > 0
	})
	killed(raj)
	raj = b.disk("raj", home) // the second start leaves a note about another file
	names(t, raj, "/")
	b.cut(true)
	save(t, raj, "/x.txt", noise(2, 100))
	y := raj.O.At("/x.txt")
	until(t, "it is noted", func() bool { y.mu.Lock(); defer y.mu.Unlock(); return y.numbers > 0 })
	raj.Close()
	b.cut(false)
	raj = b.disk("raj", home) // the third one sends that file, and nothing tells the fourth
	until(t, "it has gone out", func() bool { return raj.O.At("/x.txt") == nil })
	if raj.O.At("/film.mov") == nil {
		t.Fatal("the film was too fast")
	}
	raj.Close()
	raj = b.disk("raj", home)
	sent(t, raj)
	b.same("film.mov", film)
}

// Raj's program gives a file another name, but Mia's is there already, so his
// goes beside it. Then Mia gives his another name. When his program renames
// "its" file once more, no empty file may come out of it.
func TestPutAsideAndMovedOn(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	names(t, raj, "/")
	his, hers := noise(1, 5000), noise(2, 6000)
	save(t, mia, "/x.aep", his)
	save(t, mia, "/k.aep", hers)
	sent(t, mia)
	until(t, "raj sees both", func() bool { return names(t, raj, "/") == "k.aep|x.aep" })
	raj.T.Drop("/k.aep") // as if he had not heard of it yet
	if err := raj.Rename(bg(t), "/x.aep", "/k.aep", false, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	b.has(map[string][]byte{"k.aep": hers, "k (raj).aep": his})
	until(t, "mia sees it", func() bool { return names(t, mia, "/") == "k (raj).aep|k.aep" })
	if err := mia.Rename(bg(t), "/k (raj).aep", "/other.aep", false, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	until(t, "raj sees that", func() bool { return names(t, raj, "/") == "k.aep|other.aep" })
	err := raj.Rename(bg(t), "/k.aep", "/z.aep", false, wire.Waiting)
	sent(t, raj)
	if err != nil {
		b.has(map[string][]byte{"k.aep": hers, "other.aep": his})
	} else {
		b.has(map[string][]byte{"k.aep": hers, "other.aep": his, "z.aep": his})
	}
}

// Raj's program keeps a file open, and the box has it exactly like that. Then
// Mia saves a newer one in its place, and Raj's program gives its own file
// another name. It has to arrive there.
func TestMovedWhileOpen(t *testing.T) {
	stillWait = 100 * time.Millisecond
	defer func() { stillWait = 5 * time.Second }()
	b := newBox(t, 400, time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	his, hers := noise(1, 5000), noise(2, 6000)
	save(t, raj, "/doc.aep", his)
	sent(t, raj)
	x := starts(t, raj, "/doc.aep")
	x.reads(his)
	if err := x.writes("first", 10); err != nil {
		t.Fatal(err)
	}
	d := raj.O.At("/doc.aep")
	until(t, "the box has it", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.idle })
	if s := raj.O.Sending(); s.Files > 0 {
		t.Errorf("the box has all of it, and he is told it is still being sent: %+v", s)
	}
	his = with(his, "first", 10)
	until(t, "mia sees it", func() bool { return bytes.Equal(readAll(t, mia, "/doc.aep"), his) })
	save(t, mia, "/doc.aep", hers)
	sent(t, mia)
	if err := raj.Rename(bg(t), "/doc.aep", "/mine.aep", false, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	until(t, "nothing is left to be sent", func() bool { return raj.O.Sending().Files == 0 })
	b.has(map[string][]byte{"doc.aep": hers, "mine.aep": his})
	x.h.Close()
	sent(t, raj)
	b.has(map[string][]byte{"doc.aep": hers, "mine.aep": his})
}
