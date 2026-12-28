package link

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// In Windows a virus scanner looks at every file before a program gets it, and
// it does so for two files at a time. When both are on our drive, it waits for
// us. If we wait for it at that moment to open a file of ours, everything on the
// computer stands still (Dec 28, for eight minutes).

// beforeFiles has f called before the cache of d opens or deletes a file.
func beforeFiles(d *Disk, f func()) {
	power.Lock()
	defer power.Unlock()
	power.opens[d.C.dir], power.goes[d.C.dir] = f, f
}

// holdUp makes everything we do with files of the cache wait until the function
// it returns is called.
func holdUp(t *testing.T, d *Disk) (letGo func()) {
	until := make(chan struct{})
	letGo = sync.OnceFunc(func() { close(until) })
	beforeFiles(d, func() { <-until })
	t.Cleanup(letGo)
	return letGo
}

// forget takes away what the cache has in memory.
func forget(d *Disk) {
	d.C.mu.Lock()
	defer d.C.mu.Unlock()
	clear(d.C.hot)
	d.C.hotLRU.Init()
}

// again is a computer whose app has read some files, and was started again.
func again(t *testing.T, b *box, home string, names ...string) *Disk {
	d := b.disk("Raj", home)
	for _, n := range names {
		readAll(t, d, n)
	}
	until(t, "all of it is on the disk", func() bool { return len(d.C.writes) == 0 })
	d.Close()
	return b.disk("Raj", home)
}

// in runs f and fails if that takes longer than limit.
func in(t *testing.T, limit time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("%s takes longer than %v", what, limit)
	}
}

func TestScannerWaitsForUs(t *testing.T) {
	b := newBox(t, 400, 5*time.Millisecond)
	films := map[string][]byte{"/a.mov": noise(1, 3<<20), "/b.mov": noise(2, 20<<20), "/c.mov": noise(3, 1<<20)}
	for n, x := range films {
		b.write(n, x)
	}
	b.write("/new.mov", noise(4, 1<<20))
	d := again(t, b, t.TempDir(), "/a.mov", "/b.mov", "/c.mov")
	letGo := holdUp(t, d)
	in(t, 10*time.Second, "reading while no file of ours can be opened", func() {
		var all sync.WaitGroup
		for n, want := range films {
			all.Go(func() {
				if got, err := tryRead(bg(t), d, n); err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s: %d bytes, %v", n, len(got), err)
				}
			})
		}
		all.Wait()
	})
	began := time.Now()
	if len(readAll(t, d, "/new.mov")) != 1<<20 || time.Since(began) > 2*time.Second {
		t.Errorf("another file took %v", time.Since(began))
	}
	letGo()
	until(t, "they are open after all", func() bool { d.C.mu.Lock(); defer d.C.mu.Unlock(); return d.C.opened > 0 })
	forget(d)
	was := d.C.Stats()
	for n, want := range films {
		if !bytes.Equal(readAll(t, d, n), want) {
			t.Errorf("%s is wrong when it comes from here", n)
		}
	}
	if is := d.C.Stats(); is.Net != was.Net || is.Disk == was.Disk {
		t.Errorf("%d bytes came from the box again, %d from here", is.Net-was.Net, is.Disk-was.Disk)
	}
}

// Without the box there is only what we have here, however long that takes.
func TestScannerWhileTheBoxIsAway(t *testing.T) {
	b := newBox(t, 400, 0)
	want := noise(1, 1<<20)
	b.write("/a.mov", want)
	d := again(t, b, t.TempDir(), "/a.mov")
	h, err := d.Open(bg(t), "/a.mov", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	letGo := holdUp(t, d)
	b.cut(true)
	defer b.cut(false)
	time.AfterFunc(time.Second, letGo)
	began, got := time.Now(), make([]byte, len(want))
	if n, err := h.ReadAt(bg(t), got, 0); err != nil || !bytes.Equal(got, want) {
		t.Errorf("%d bytes, %v", n, err)
	}
	if d := time.Since(began); d < 900*time.Millisecond || d > 2*time.Second {
		t.Errorf("that took %v", d)
	}
}

// Nor may anything wait that takes a file of ours away.
func TestDeletingTakesLong(t *testing.T) {
	b := newBox(t, 400, 0)
	a, c := noise(1, 20<<20), noise(2, 1<<20)
	b.write("/a.mov", a)
	b.write("/c.mov", c)
	home := t.TempDir()
	d := again(t, b, home, "/a.mov", "/c.mov")
	readAll(t, d, "/a.mov")
	readAll(t, d, "/c.mov")
	forget(d)
	letGo := holdUp(t, d)
	in(t, 3*time.Second, "making room", func() {
		if d.C.Shrink(1<<40) == 0 {
			t.Error("there was nothing to delete")
		}
	})
	in(t, 5*time.Second, "reading while old files are being deleted", func() {
		if !bytes.Equal(readAll(t, d, "/a.mov"), a) || !bytes.Equal(readAll(t, d, "/c.mov"), c) {
			t.Error("that is something else")
		}
	})
	letGo()
	segs := func() (n int) {
		all, _ := os.ReadDir(d.C.dir)
		for _, x := range all {
			if strings.HasSuffix(x.Name(), ".seg") {
				n++
			}
		}
		return n
	}
	until(t, "they are gone", func() bool { d.C.mu.Lock(); defer d.C.mu.Unlock(); return len(d.C.going) == 0 })
	until(t, "nothing is left of them", func() bool { d.C.mu.Lock(); n := d.C.segLRU.Len(); d.C.mu.Unlock(); return segs() == n })
	forget(d)
	readAll(t, d, "/a.mov")
	until(t, "it is written again", func() bool { return segs() == 2 && len(d.C.writes) == 0 })
	forget(d)
	was := d.C.Stats()
	if !bytes.Equal(readAll(t, d, "/a.mov"), a) {
		t.Error("it is wrong when it comes from here")
	}
	if is := d.C.Stats(); is.Net != was.Net {
		t.Errorf("%d bytes came from the box again", is.Net-was.Net)
	}
}

// Files that are opened, read, dropped and written again at the same time.
func TestCacheAtOnce(t *testing.T) {
	b := newBox(t, 2000, 0)
	const n = 6
	var want [n][]byte
	for i := range want {
		want[i] = noise(uint64(i), 17<<20+i)
		b.write(string(rune('a'+i))+".mov", want[i])
	}
	d := b.disk("Raj", t.TempDir())
	var count atomic.Int64
	beforeFiles(d, func() {
		if count.Add(1)%7 == 0 {
			time.Sleep(150 * time.Millisecond) // longer than anybody waits
		}
	})
	stop := time.Now().Add(4 * time.Second)
	var all sync.WaitGroup
	for w := range 8 {
		all.Go(func() {
			for i := w; time.Now().Before(stop); i++ {
				k, buf := i%n, make([]byte, 300<<10)
				h, err := d.Open(bg(t), "/"+string(rune('a'+k))+".mov", false, wire.Waiting)
				if err != nil {
					t.Error(err)
					return
				}
				for j := range 6 {
					off := int64((i*7919 + j*104729) * 4099 % (len(want[k]) - len(buf)))
					if _, err := h.ReadAt(bg(t), buf, off); err != nil || !bytes.Equal(buf, want[k][off:off+int64(len(buf))]) {
						t.Errorf("wrong at %d of %d: %v", off, k, err)
					}
				}
				h.Close()
			}
		})
	}
	all.Go(func() {
		for time.Now().Before(stop) {
			time.Sleep(60 * time.Millisecond)
			d.C.Shrink(20 << 20)
			forget(d)
		}
	})
	all.Wait()
	d.C.mu.Lock()
	var used int64
	for _, e := range d.C.segs {
		used += popcount(e.Value.(*segment).have) * blockSize
	}
	if used != d.C.used {
		t.Errorf("%d bytes are used, and it says %d", used, d.C.used)
	}
	d.C.mu.Unlock()
	if s := d.C.Stats(); s.Disk == 0 {
		t.Error("nothing came from the disk")
	}
}

// What the scanner reads is here before Windows gets the file.
func TestPrepare(t *testing.T) {
	b := newBox(t, 400, 0)
	sizes := map[string]int{"/film.MOV": 5 << 20, "/picture.psd": 5<<20 + 10_000, "/sound.wav": 300_000, "/note.txt": 100, "/empty.txt": 0}
	for n, size := range sizes {
		b.write(n, noise(1, size))
	}
	d := b.disk("Raj", t.TempDir())
	open := func(n string) *Handle {
		t.Helper()
		h, err := d.Open(bg(t), n, false, wire.Waiting)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(h.Close)
		return h
	}
	files := map[string]*Handle{}
	for n, size := range sizes {
		h, was := open(n), d.C.Stats()
		files[n] = h
		if err := h.Prepare(bg(t)); err != nil {
			t.Errorf("%s: %v", n, err)
		}
		is := d.C.Stats()
		want := map[string]int64{"/film.MOV": blockSize, "/picture.psd": 2*blockSize + 10_000}[n]
		if want == 0 {
			want = int64(size)
		}
		if got := is.Net - was.Net; got != want {
			t.Errorf("%s: %d bytes came, want %d", n, got, want)
		}
	}
	for n, size := range sizes {
		h, is, buf := files[n], d.C.Stats(), make([]byte, 64<<10)
		if n, err := h.ReadAt(bg(t), buf, 0); size > 0 && (n == 0 || err != nil && err != io.EOF) {
			t.Error(n, err)
		}
		if off := int64(size - len(buf)); off > 0 && n != "/film.MOV" {
			if _, err := h.ReadAt(bg(t), buf, off); err != nil {
				t.Error(err)
			}
		}
		if now := d.C.Stats(); now.Fetched != is.Fetched {
			t.Errorf("%s: %d bytes were still missing", n, now.Fetched-is.Fetched)
		}
	}
	b.write("/later.mov", noise(3, 1<<20))
	until(t, "the new film is in the list", func() bool { _, err := d.Stat(bg(t), "/later.mov"); return err == nil })
	h := open("/later.mov")
	b.cut(true)
	defer b.cut(false)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	in(t, 2*time.Second, "waiting for the box", func() {
		if err := h.Prepare(ctx); err == nil {
			t.Error("the box is away, and nobody says so")
		}
	})
	if err := open("/film.MOV").Prepare(ctx); err != nil {
		t.Errorf("what is here needs no box: %v", err)
	}
}

// The same for what somebody else is still sending. Of a film the beginning is
// enough. The end of anything else comes before the rest, but if that takes too
// long, the scanner gets only a moment for it.
func TestPrepareWhatIsArriving(t *testing.T) {
	for _, mbit := range []float64{40, 4} {
		t.Run(fmt.Sprint(mbit, " Mbit"), func(t *testing.T) {
			t.Parallel()
			b := newBox(t, mbit, 5*time.Millisecond)
			raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
			size := int64(mbit*1e6/8*12) &^ 1023 // twelve seconds each
			all := map[string][]byte{"/a.mov": noise(1, int(size)), "/b.wav": noise(2, int(size))}
			for _, n := range []string{"/a.mov", "/b.wav"} {
				h, err := raj.Create(bg(t), n, wire.Waiting)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.WriteAt(bg(t), all[n], 0); err != nil {
					t.Fatal(err)
				}
				h.Close()
			}
			for _, n := range []string{"/a.mov", "/b.wav"} {
				until(t, "mia sees "+n, func() bool { i, err := mia.Stat(bg(t), n); return err == nil && i.Arriving && i.Size == size })
				h, err := mia.Open(bg(t), n, false, wire.Waiting)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Close()
				if err := h.Prepare(bg(t)); err != nil {
					t.Fatal(err)
				}
				if i, err := mia.Stat(bg(t), n); err != nil || !i.Arriving {
					t.Errorf("%s has all come before mia may have it: %v", n, err)
				}
				for _, off := range []int64{0, lastRead(int(size))} {
					if off > 0 && n == "/a.mov" {
						continue
					}
					var got int
					var err error
					buf := make([]byte, scanned)
					for _, limit := range []time.Duration{300 * time.Millisecond, 300 * time.Millisecond, 10 * time.Second} {
						in(t, limit, fmt.Sprintf("reading %s at %d", n, off), func() { got, err = h.ReadAt(bg(t), buf, off) })
						if off == 0 || mbit > 10 || err == nil || err == io.EOF {
							break
						} // a scanner tries once more, and then it is the program's turn
					}
					if !bytes.Equal(buf[:got], all[n][off:min(size, off+scanned)]) {
						t.Errorf("%s at %d: %d bytes, %v", n, off, got, err)
					}
				}
			}
		})
	}
}

// lastRead is where a scanner reads the end of a file of this size.
func lastRead(size int) int64 { return int64(size+4095)&^4095 - scanned }

// scans does with an open file what a scanner does, when only its beginning is here.
func scans(t *testing.T, h *Handle, want []byte) {
	t.Helper()
	in(t, 500*time.Millisecond, "what a scanner does", func() {
		buf := make([]byte, scanned)
		if _, err := h.ReadAt(bg(t), buf, 0); err != nil || !bytes.Equal(buf, want[:scanned]) {
			t.Errorf("the beginning: %v", err)
		}
		for range 2 {
			if _, err := h.ReadAt(bg(t), buf, lastRead(len(want))); err == nil || err == io.EOF {
				t.Errorf("the end: %v", err)
			}
		}
	})
}

// When the end does not come, a scanner gets only a moment for it, both times it
// asks. Then the program is next, and it waits.
func TestPrepareWithoutTheEnd(t *testing.T) {
	was := endWait
	endWait = 300 * time.Millisecond
	defer func() { endWait = was }()
	b := newBox(t, 100, 5*time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	id, want := newID(), noise(1, 3<<20-100)
	send := func(from, to int64) {
		if _, err := raj.R.Send(bg(t), id, raj.O.count.Add(1), from, int64(len(want)), true, io.NewSectionReader(bytes.NewReader(want), from, to-from)); err != nil {
			t.Error(err)
		}
	}
	if _, err := raj.R.New(bg(t), id, "/b.wav", int64(len(want)), time.Now().UnixMilli(), false, "", ""); err != nil {
		t.Fatal(err)
	}
	send(0, 1<<20)
	until(t, "mia sees it", func() bool { i, err := mia.Stat(bg(t), "/b.wav"); return err == nil && i.Arriving })
	h, err := mia.Open(bg(t), "/b.wav", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	in(t, 2*time.Second, "opening it", func() {
		if err := h.Prepare(bg(t)); err != nil {
			t.Error(err)
		}
	})
	scans(t, h, want)
	began, done, end, buf := time.Now(), make(chan struct{}), lastRead(len(want)), make([]byte, scanned)
	go func() { defer close(done); time.Sleep(500 * time.Millisecond); send(1<<20, int64(len(want))) }()
	if n, err := h.ReadAt(bg(t), buf, end); !bytes.Equal(buf[:n], want[end:]) || time.Since(began) < 400*time.Millisecond {
		t.Errorf("the program gets %d bytes of the end after %v: %v", n, time.Since(began), err)
	}
	<-done
}

// A file whose beginning has not arrived is one somebody else still uses.
func TestPrepareWhatHasNotBegun(t *testing.T) {
	was := startWait
	startWait = 700 * time.Millisecond
	defer func() { startWait = was }()
	b := newBox(t, 1, 0)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	h, err := raj.Create(bg(t), "/a.mov", wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt(bg(t), noise(1, 4<<20), 0); err != nil {
		t.Fatal(err)
	}
	h.Close()
	until(t, "mia sees it", func() bool { i, err := mia.Stat(bg(t), "/a.mov"); return err == nil && i.Arriving })
	m, err := mia.Open(bg(t), "/a.mov", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	began := time.Now()
	if err := m.Prepare(bg(t)); !Is(err, wire.Busy) || time.Since(began) < startWait || time.Since(began) > 2*startWait {
		t.Errorf("after %v opening it says %v", time.Since(began), err)
	}
	b.cut(true)
	defer b.cut(false)
	until(t, "she notices it", func() bool { return !mia.T.Live() }) // a direct line only falls silent
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := m.Prepare(ctx); err == nil || Is(err, wire.Busy) {
		t.Errorf("the box is away, and opening it says %v", err)
	}
}

// Windows renames nothing while a file is being opened. So what an opening needs
// does not wait behind a long copy.
func TestPrepareComesFirst(t *testing.T) {
	b := newBox(t, 40, 5*time.Millisecond)
	b.write("/long.mov", noise(1, 60<<20))
	for i := range 6 {
		b.write(fmt.Sprintf("/%d.mov", i), noise(uint64(10+i), 2<<20))
	}
	d := b.disk("Raj", t.TempDir())
	long, err := d.Open(bg(t), "/long.mov", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer long.Close()
	ctx, stop := context.WithCancel(bg(t))
	copied, done := atomic.Int64{}, make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 1<<20)
		for ctx.Err() == nil {
			n, err := long.ReadAt(ctx, buf, copied.Load())
			copied.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	until(t, "the copy to run", func() bool { return copied.Load() > 5<<20 })
	var longest time.Duration
	for i := range 6 {
		h, err := d.Open(bg(t), fmt.Sprintf("/%d.mov", i), false, wire.Waiting)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		began := time.Now()
		if err := h.Prepare(bg(t)); err != nil {
			t.Fatal(err)
		}
		longest = max(longest, time.Since(began))
	}
	if longest > 1500*time.Millisecond {
		t.Errorf("one of them took %v", longest)
	}
	t.Logf("at most %v, with %d MB copied meanwhile", longest, copied.Load()>>20)
	stop()
	<-done
}

// closeFiles closes what the cache has open and empties its memory, as reading a
// few GB of something else does.
func closeFiles(d *Disk) {
	forget(d)
	d.C.mu.Lock()
	defer d.C.mu.Unlock()
	for _, e := range d.C.segs {
		if s := e.Value.(*segment); s.f != nil && s.refs == 0 {
			s.f.Close()
			s.f = nil
			d.C.opened--
		}
	}
}

// The box has another file there by now, and no room for the older one. This
// computer has all of it, but it takes a moment to open.
func TestOnlyHere(t *testing.T) {
	b := newBox(t, 200, time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	was := noise(1, 3_000_000)
	names := []string{"/read.aep", "/changed.aep"}
	open := map[string]*Handle{}
	for _, n := range names {
		save(t, mia, n, was)
		sent(t, mia)
		sees(t, raj, n, len(was))
		readAll(t, raj, n)
		h, err := raj.Open(bg(t), n, n == "/changed.aep", wire.Waiting)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := h.ReadAt(bg(t), make([]byte, 100), 0); n != 100 {
			t.Fatal(err)
		}
		open[n] = h
	}
	until(t, "they are on his disk", func() bool { return len(raj.C.writes) == 0 && raj.C.Stats().Used >= 2*int64(len(was)) })
	for _, n := range names {
		save(t, mia, "/new.tmp", noise(2, 60_000))
		if err := mia.Rename(bg(t), "/new.tmp", n, true, wire.Waiting); err != nil {
			t.Fatal(err)
		}
	}
	sent(t, mia)
	os.RemoveAll(filepath.Join(b.dir, ".piccolo", "older"))
	closeFiles(raj)

	letGo := holdUp(t, raj)
	ctx, cancel := context.WithTimeout(bg(t), 500*time.Millisecond)
	defer cancel()
	if _, err := open["/read.aep"].ReadAt(ctx, make([]byte, 100), 1_000_000); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("nobody knows yet whether it is here, and reading says: %v", err)
	}
	letGo()
	until(t, "it is open", func() bool { raj.C.mu.Lock(); defer raj.C.mu.Unlock(); return raj.C.openings == 0 })
	closeFiles(raj)
	beforeFiles(raj, func() { time.Sleep(300 * time.Millisecond) })

	got := make([]byte, 1<<20)
	if n, err := open["/read.aep"].ReadAt(bg(t), got, 1_000_000); err != nil || !bytes.Equal(got, was[1_000_000:1_000_000+len(got)]) {
		t.Errorf("who reads it gets %d bytes: %v", n, err)
	}
	open["/read.aep"].Close()
	if _, err := open["/changed.aep"].WriteAt(bg(t), []byte("his"), 100); err != nil {
		t.Fatal(err)
	}
	open["/changed.aep"].Close()
	sent(t, raj)
	want := bytes.Clone(was)
	copy(want[100:], "his")
	until(t, "what he has changed is on the box", func() bool {
		got, err := os.ReadFile(filepath.Join(b.dir, "changed (raj).aep"))
		return err == nil && bytes.Equal(got, want)
	})
}

// But if it cannot be opened, the box has the last word, and not after a long wait.
func TestNotHereAfterAll(t *testing.T) {
	b := newBox(t, 200, time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	save(t, mia, "/a.aep", noise(1, 3_000_000))
	sent(t, mia)
	sees(t, raj, "/a.aep", 3_000_000)
	readAll(t, raj, "/a.aep")
	h, err := raj.Open(bg(t), "/a.aep", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.ReadAt(bg(t), make([]byte, 100), 0)
	until(t, "it is on his disk", func() bool { return len(raj.C.writes) == 0 && raj.C.Stats().Used >= 3_000_000 })
	save(t, mia, "/new.tmp", noise(2, 60_000))
	if err := mia.Rename(bg(t), "/new.tmp", "/a.aep", true, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	sent(t, mia)
	os.RemoveAll(filepath.Join(b.dir, ".piccolo", "older"))
	closeFiles(raj)
	all, _ := filepath.Glob(filepath.Join(raj.C.dir, "*.seg"))
	beforeFiles(raj, func() {
		time.Sleep(300 * time.Millisecond)
		for _, n := range all {
			os.Remove(n)
		}
	})
	in(t, 3*time.Second, "hearing that it has gone", func() {
		if _, err := h.ReadAt(bg(t), make([]byte, 1000), 1_000_000); !Is(err, wire.Changed) && !Is(err, wire.NotFound) {
			t.Errorf("reading says %v", err)
		}
	})
}

// crowded is a computer with three films that were sent. They are empty, and count
// as 6 GB each. One of them has to stay. There are free GB left on its disk, and
// deleting a file takes slow.
func crowded(t *testing.T, free float64, slow time.Duration) (d *Disk, has func() string) {
	b, home := newBox(t, 4000, 0), t.TempDir()
	var left atomic.Int64
	left.Store(1 << 50)
	used := func() (n int64) {
		all, _ := filepath.Glob(filepath.Join(home, "*", "*", "*"))
		for _, name := range all {
			if strings.HasPrefix(filepath.Base(name), "sent-") {
				n += 6 << 30
			} else if fi, err := os.Stat(name); err == nil {
				n += fi.Size()
			}
		}
		return n
	}
	d, err := Connect(b.link, "Raj", "raj-pc", home, Options{Keep: 1 << 40, Run: "one", Free: func() int64 { return left.Load() - used() }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { empty(d) })
	d.C.stay("/stay.mov", "stay")
	for _, ver := range []string{"stay", "a", "b"} {
		f, err := os.OpenFile(filepath.Join(d.O.dir, "sent-"+ver+".data"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		d.C.Adopt(ver, f, 6<<30, true)
		time.Sleep(20 * time.Millisecond) // the clock of Windows is not finer than that
	}
	power.Lock()
	power.goes[d.O.dir] = func() { time.Sleep(slow) }
	power.Unlock()
	left.Store(18<<30 + int64(free*(1<<30)))
	return d, func() (all string) {
		for _, ver := range []string{"stay", "a", "b"} {
			if _, err := d.C.whole(ver); err == nil {
				all += ver + " "
			}
		}
		return all
	}
}

// One film of 6 GB is enough here. However long it takes until that has gone, no
// other one makes way, and nobody hears that there is no room.
func TestNoMoreThanNeeded(t *testing.T) {
	t.Run("a program saves", func(t *testing.T) {
		t.Parallel()
		d, has := crowded(t, 2.5, 2500*time.Millisecond)
		if err := trySave(bg(t), d, "/new.aep", noise(1, 200_000)); err != nil {
			t.Errorf("a program hears %v", err)
		}
		if all := has(); all != "stay b " {
			t.Errorf("here are still %q", all)
		}
	})
	t.Run("a proxy", func(t *testing.T) {
		t.Parallel()
		d, has := crowded(t, 5, 1500*time.Millisecond)
		if !d.Room(1<<30) || !d.Room(1<<30) {
			t.Error("6 GB have just made way, and there is no room for 1 GB")
		}
		if !d.room.could(nil, 17<<30) || d.room.could(nil, 19<<30) {
			t.Error("there could be room for 18 GB")
		}
		if all := has(); all != "stay b " {
			t.Errorf("here are still %q", all)
		}
		if d.Room(20 << 30) {
			t.Error("there is room for 20 GB, although one film has to stay")
		}
		if all := has(); all != "stay " {
			t.Errorf("then here are still %q", all)
		}
	})
}

// Raj copies 24 sound files, and his computer is only at the first of them, or has
// gone to sleep. A program of Mia's opens them, one for each of 12 processors.
// Another one reads a film that is all there, and that goes on as before.
func TestOthersGoOn(t *testing.T) {
	b := newBox(t, 100, 5*time.Millisecond)
	b.write("/film.mov", noise(1, 30<<20))
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	for i := range 24 {
		if _, err := raj.R.New(bg(t), newID(), fmt.Sprintf("/%d.wav", i), 8<<20, time.Now().UnixMilli(), false, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	until(t, "mia sees them", func() bool { i, err := mia.Stat(bg(t), "/23.wav"); return err == nil && i.Arriving })
	film, err := mia.Open(bg(t), "/film.mov", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer film.Close()
	ctx, stop := context.WithCancel(bg(t))
	var all sync.WaitGroup
	for i := range 24 {
		all.Go(func() {
			h, err := mia.Open(ctx, fmt.Sprintf("/%d.wav", i), false, wire.Waiting)
			if err != nil {
				t.Error(err)
				return
			}
			defer h.Close()
			if err := h.Prepare(ctx); err == nil {
				t.Error("nothing of it has arrived, and it is open")
			}
		})
	}
	asked := func() (n int) { mia.C.mu.Lock(); defer mia.C.mu.Unlock(); return mia.C.lates }
	until(t, "they wait", func() bool { return asked() >= 16 })
	for i := range 20 {
		began := time.Now()
		if _, err := film.ReadAt(bg(t), make([]byte, 256<<10), int64(i)<<20); err != nil || time.Since(began) > time.Second {
			t.Errorf("a part of the film came after %v: %v", time.Since(began), err)
		}
	}
	if n := asked(); n != 16 {
		t.Errorf("the box is asked for %d of them", n)
	}
	stop()
	all.Wait()
	until(t, "nobody asks the box any more", func() bool { return asked() == 0 })
	mia.C.mu.Lock()
	defer mia.C.mu.Unlock()
	for id, w := range mia.C.wants {
		if w.file.Arriving {
			t.Errorf("%v is still wanted", id)
		}
	}
}

// Whoever still waits for a part gets it, also when somebody else has given up who
// wanted the same part, or the next one in the same request.
func TestOneOfTwoGivesUp(t *testing.T) {
	b := newBox(t, 100, 5*time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	id, want := newID(), noise(1, 1<<20)
	if _, err := raj.R.New(bg(t), id, "/a.mov", 1<<20, time.Now().UnixMilli(), false, "", ""); err != nil {
		t.Fatal(err)
	}
	until(t, "mia sees it", func() bool { i, err := mia.Stat(bg(t), "/a.mov"); return err == nil && i.Arriving })
	h, err := mia.Open(bg(t), "/a.mov", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	mia.C.mu.Lock()
	mia.C.meter.rate, mia.C.meter.first = 50e6, 20*time.Millisecond // so it asks for some parts at once
	mia.C.mu.Unlock()
	got, done := make([]byte, 1000), make(chan error)
	mia.C.Ahead(h.reader.File(), 0, 2, wire.Waiting, nil)
	go func() { _, err := h.ReadAt(bg(t), got, 0); done <- err }()
	until(t, "one waits", func() bool {
		mia.C.mu.Lock()
		defer mia.C.mu.Unlock()
		for id, w := range mia.C.wants {
			if id.n == 0 && w.waiters == 1 {
				return len(w.run) == 2
			}
		}
		return false
	})
	for _, off := range []int64{0, blockSize, 0, blockSize} {
		ctx, cancel := context.WithTimeout(bg(t), 50*time.Millisecond)
		if _, err := h.ReadAt(ctx, make([]byte, 1000), off); err == nil {
			t.Error("it has not arrived yet")
		}
		cancel()
		time.Sleep(30 * time.Millisecond)
		mia.C.mu.Lock()
		if mia.C.lates != 1 {
			t.Errorf("one still waits, and the box is asked for %d", mia.C.lates)
		}
		mia.C.mu.Unlock()
	}
	// The same with a part that is not asked for yet, because others are first.
	mia.C.mu.Lock()
	mia.C.lates += 16
	mia.C.mu.Unlock()
	next := make([]byte, 1000)
	go func() { _, err := h.ReadAt(bg(t), next, 3*blockSize); done <- err }()
	until(t, "one waits for that", func() bool {
		mia.C.mu.Lock()
		defer mia.C.mu.Unlock()
		for id, w := range mia.C.wants {
			if id.n == 3 {
				return w.waiters == 1 && !w.flying
			}
		}
		return false
	})
	ctx, cancel := context.WithTimeout(bg(t), 50*time.Millisecond)
	defer cancel()
	h.ReadAt(ctx, make([]byte, 1000), 3*blockSize)
	mia.C.mu.Lock()
	mia.C.lates -= 16
	mia.C.dispatchLocked()
	mia.C.mu.Unlock()

	began := time.Now()
	if _, err := raj.R.Send(bg(t), id, raj.O.count.Add(1), 0, 1<<20, false, io.NewSectionReader(bytes.NewReader(want), 0, 1<<20)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-done; err != nil || time.Since(began) > 2*time.Second {
			t.Errorf("the other one gets it after %v: %v", time.Since(began), err)
		}
	}
	if !bytes.Equal(got, want[:1000]) || !bytes.Equal(next, want[3*blockSize:3*blockSize+1000]) {
		t.Error("it is wrong")
	}
}

// The end was late when the file was opened, and no scanner has asked for it:
// another one is installed, or it knows the file already. Whatever a program reads
// in the same way gets there as soon as it is here, and nothing is kept from it
// when all of the file has arrived.
func TestNoScannerAsks(t *testing.T) {
	was := endWait
	endWait = 50 * time.Millisecond
	defer func() { endWait = was }()
	b := newBox(t, 16, 5*time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	want := noise(1, 6<<20-100) // so its last 64 KB are read as a scanner does it
	save(t, raj, "/a.wav", want)
	arriving := func() bool {
		i, err := mia.Stat(bg(t), "/a.wav")
		return err == nil && i.Arriving && i.Size == int64(len(want))
	}
	until(t, "mia sees it", arriving)
	var open [2]*Handle
	for i := range open {
		h, err := mia.Open(bg(t), "/a.wav", false, wire.Waiting)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		open[i] = h
	}
	end, buf := lastRead(len(want)), make([]byte, scanned)
	for _, h := range open {
		if err := h.Prepare(bg(t)); err != nil {
			t.Fatal(err)
		}
		if h.noEnd.Load() != 2 {
			t.Fatal("the end was not late")
		}
	}
	open[1].late = time.Now().Add(-scanWait) // it was opened a while ago
	if n, err := open[1].ReadAt(bg(t), buf, end); !bytes.Equal(buf[:n], want[end:]) {
		t.Fatalf("another program gets %d bytes of the end: %v", n, err)
	}
	if n, err := open[0].ReadAt(bg(t), buf, end); !bytes.Equal(buf[:n], want[end:]) {
		t.Errorf("the end is here by now, and a scanner gets %d bytes: %v", n, err)
	}
	if !arriving() {
		t.Error("all of it has arrived, so this says nothing")
	}
}

// A program that may only write has changed a file, so the rest of it is still on
// the box when another one opens it.
func TestPrepareWhatIsBeingChanged(t *testing.T) {
	b := newBox(t, 400, 0)
	mia := b.disk("mia", t.TempDir())
	save(t, mia, "/a.wav", noise(1, 6<<20))
	sent(t, mia)
	raj := b.disk("raj", t.TempDir())
	w, err := raj.Open(bg(t), "/a.wav", true, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.WriteAt(bg(t), []byte("changed"), 3<<20); err != nil {
		t.Fatal(err)
	}
	h, err := raj.Open(bg(t), "/a.wav", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if err := h.Prepare(bg(t)); err != nil {
		t.Fatal(err)
	}
	b.cut(true)
	defer b.cut(false)
	for _, off := range []int64{0, 6<<20 - scanned} {
		ctx, cancel := context.WithTimeout(bg(t), 300*time.Millisecond)
		if _, err := h.ReadAt(ctx, make([]byte, scanned), off); err != nil {
			t.Errorf("a scanner would have to wait for what is at %d: %v", off, err)
		}
		cancel()
	}
	gone(raj)
	if h, err = raj.Open(bg(t), "/a.wav", false, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	forget(raj)
	raj.C.Shrink(1 << 40)
	in(t, 3*time.Second, "opening it while the box is away", func() {
		if err := h.Prepare(bg(t)); err == nil {
			t.Error("the rest of it is not here, and nobody says so")
		}
	})
}

// gone makes the box one that has been away for a minute.
func gone(d *Disk) {
	d.T.mu.Lock()
	defer d.T.mu.Unlock()
	d.T.live, d.T.lost = false, time.Now().Add(-time.Minute)
}

// An opening outlasts a short break of the line, as a read does. If the box has
// been away for longer, it says so soon.
func TestPrepareOutlastsABreak(t *testing.T) {
	b := newBox(t, 100, 5*time.Millisecond)
	var open [2]*Handle
	d := b.disk("Mia", t.TempDir())
	for i, n := range []string{"/a.wav", "/b.wav"} {
		b.write(n, noise(uint64(i), 5<<20))
		until(t, "it is in the list", func() bool { _, err := d.Stat(bg(t), n); return err == nil })
		h, err := d.Open(bg(t), n, false, wire.Waiting)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		open[i] = h
	}
	b.cut(true)
	defer b.cut(false)
	until(t, "she knows that the box is away", func() bool { return !d.T.Live() })
	time.AfterFunc(2500*time.Millisecond, func() { b.cut(false) })
	began := time.Now()
	if err := open[0].Prepare(bg(t)); err != nil || time.Since(began) < 2*time.Second {
		t.Errorf("after %v: %v", time.Since(began), err)
	}
	d.C.mu.Lock()
	for _, n := range []int64{0, 19} {
		if !d.C.hereLocked(blockID{open[0].reader.File().Ver, n}) {
			t.Errorf("it is open, and part %d is not here", n)
		}
	}
	d.C.mu.Unlock()
	b.cut(true)
	gone(d)
	began = time.Now()
	if err := open[1].Prepare(bg(t)); err == nil || time.Since(began) < 1500*time.Millisecond || time.Since(began) > 3*time.Second {
		t.Errorf("the box has been away for a minute. After %v: %v", time.Since(began), err)
	}
}

// Of a sound file only the beginning is here, and the box has been away for longer.
// Somebody can still open it and listen to what is here, also while a program is
// changing it. A scanner does not have to wait for the end.
func TestPrepareWhatIsHereInPart(t *testing.T) {
	b := newBox(t, 200, 0)
	d := b.disk("Mia", t.TempDir())
	want := map[string][]byte{"/a.wav": noise(1, 5<<20-100), "/changing.wav": noise(2, 5<<20-100)}
	for n, x := range want {
		save(t, d, n, x)
	}
	sent(t, d)
	forget(d)
	d.C.Shrink(1 << 40)
	for n := range want {
		h, err := d.Open(bg(t), n, true, wire.Waiting)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if _, err := d.C.Read(bg(t), h.reader.File(), make([]byte, scanned), 0); err != nil {
			t.Fatal(err)
		}
		if n == "/changing.wav" {
			if _, err := h.WriteAt(bg(t), []byte("changed"), 3<<20); err != nil {
				t.Fatal(err)
			}
		}
	}
	b.cut(true)
	defer b.cut(false)
	gone(d)
	var all sync.WaitGroup
	for n, x := range want {
		all.Go(func() {
			h, err := d.Open(bg(t), n, false, wire.Waiting)
			if err != nil {
				t.Error(err)
				return
			}
			defer h.Close()
			began := time.Now()
			if err := h.Prepare(bg(t)); err != nil || time.Since(began) > 3*time.Second {
				t.Errorf("opening %s took %v: %v", n, time.Since(began), err)
			}
			d.T.mu.Lock()
			d.T.live = true // the line may die without a word, and then nobody knows it
			d.T.mu.Unlock()
			scans(t, h, x)
		})
	}
	all.Wait()
}

// A program reads 1 MB of a film that has not arrived so far. That is one request
// to the box, and nothing of it stays there when the program gives up.
func TestOneRequestForARead(t *testing.T) {
	b := newBox(t, 100, 5*time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	if _, err := raj.R.New(bg(t), newID(), "/a.mov", 200<<20, time.Now().UnixMilli(), false, "", ""); err != nil {
		t.Fatal(err)
	}
	until(t, "mia sees it", func() bool { i, err := mia.Stat(bg(t), "/a.mov"); return err == nil && i.Arriving })
	h, err := mia.Open(bg(t), "/a.mov", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	asked := func() (n int) { mia.C.mu.Lock(); defer mia.C.mu.Unlock(); return mia.C.lates }
	ctx, cancel := context.WithTimeout(bg(t), 500*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := h.ReadAt(ctx, make([]byte, 1<<20), 20<<20); done <- err }()
	until(t, "it asks", func() bool { return asked() > 0 })
	time.Sleep(100 * time.Millisecond)
	if n := asked(); n != 1 {
		t.Errorf("the box is asked %d times", n)
	}
	if err := <-done; err == nil {
		t.Error("nothing of it has arrived, and the program has it")
	}
	forgets := func() {
		t.Helper()
		in(t, time.Second, "forgetting it", func() {
			for asked() > 0 {
				time.Sleep(time.Millisecond)
			}
		})
	}
	forgets()

	// What is only guessed stays out of it: that may be 2 MB, or never arrive.
	mia.C.mu.Lock()
	mia.C.flying += 14 // the line is busy, so guesses have to wait
	mia.C.mu.Unlock()
	mia.C.Ahead(h.reader.File(), 41, 48, wire.Ahead, nil)
	ctx, cancel = context.WithTimeout(bg(t), 200*time.Millisecond)
	defer cancel()
	go func() { _, err := h.ReadAt(ctx, make([]byte, 1000), 40*blockSize); done <- err }()
	until(t, "it asks", func() bool { return asked() > 0 })
	mia.C.mu.Lock()
	for id, w := range mia.C.wants {
		if w.flying && len(w.run) != 1 {
			t.Errorf("the request for part 40 has part %d in it", id.n)
		}
	}
	mia.C.flying -= 14
	mia.C.mu.Unlock()
	<-done
	forgets()
}

// A film is still being made. Mia's player wants its last part, and the line breaks.
// When it is back, something else of hers is the first to get that part, which has
// grown meanwhile. The player gets it too.
func TestOvertaken(t *testing.T) {
	b := newBox(t, 100, 5*time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	want, id := noise(1, 200_000), newID()
	if _, err := raj.R.New(bg(t), id, "/render.mov", -1, time.Now().UnixMilli(), false, "", ""); err != nil {
		t.Fatal(err)
	}
	send := func(from, to int64) {
		if _, err := raj.R.Send(bg(t), id, raj.O.count.Add(1), from, -1, false, io.NewSectionReader(bytes.NewReader(want), from, to-from)); err != nil {
			t.Fatal(err)
		}
		until(t, "mia sees it", func() bool { i, err := mia.Stat(bg(t), "/render.mov"); return err == nil && i.Size == to })
	}
	open := func() *Handle {
		h, err := mia.Open(bg(t), "/render.mov", false, wire.Waiting)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(h.Close)
		return h
	}
	send(0, 100_000)
	player, got, done := open(), make([]byte, 50_000), make(chan error, 1)
	b.cut(true)
	go func() { _, err := player.ReadAt(bg(t), got, 0); done <- err }()
	until(t, "the player has tried some times", func() bool {
		mia.C.mu.Lock()
		defer mia.C.mu.Unlock()
		for _, w := range mia.C.wants {
			return w.tries == 4 // the next time is in 2.4 s
		}
		return false
	})
	b.cut(false)
	send(100_000, 200_000)
	if _, err := open().ReadAt(bg(t), make([]byte, 50_000), 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		t.Error("the player was first, so this says nothing")
	default:
	}
	in(t, 5*time.Second, "the player", func() {
		if err := <-done; err != nil || !bytes.Equal(got, want[:50_000]) {
			t.Errorf("the player gets something else: %v", err)
		}
	})
}

// A file of ours vanishes while it is not open. What comes after that must not
// bring it back with nothing in it.
func TestFileOfOursVanishes(t *testing.T) {
	b := newBox(t, 400, 0)
	want := noise(1, 16<<20)
	b.write("/a.mov", want)
	b.write("/b.mov", want)
	file := func(d *Disk, p string) string {
		i, err := d.Stat(bg(t), p)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(d.C.dir, segID{i.Ver, 0}.file())
	}
	there := func(name string) bool { _, err := os.Stat(name); return err == nil }
	read := func(d *Disk, p string, part int64) bool {
		h, err := d.Open(bg(t), p, false, wire.Waiting)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		got := make([]byte, 1000)
		_, err = h.ReadAt(bg(t), got, part*blockSize)
		return err == nil && bytes.Equal(got, want[part*blockSize:part*blockSize+1000])
	}
	written := func(d *Disk, p string) bool {
		i, _ := d.Stat(bg(t), p)
		d.C.mu.Lock()
		defer d.C.mu.Unlock()
		e := d.C.segs[segID{i.Ver, 0}]
		return e != nil && e.Value.(*segment).have != 0
	}
	vanishes := func(t *testing.T, d *Disk, vanish func()) {
		if !read(d, "/a.mov", 3) {
			t.Fatal("wrong at first")
		}
		until(t, "it is written", func() bool { return written(d, "/a.mov") })
		closeFiles(d)
		vanish()
		name := file(d, "/a.mov")
		until(t, "it has gone", func() bool { return !there(name) })
		part := int64(20)
		until(t, "something is written again", func() bool { part++; return read(d, "/a.mov", part) && there(name) && written(d, "/a.mov") })
		forget(d)
		for _, n := range []int64{3, 21, part} {
			if !read(d, "/a.mov", n) {
				t.Errorf("a program gets something else than what is in part %d", n)
			}
		}
	}
	t.Run("somebody deletes it", func(t *testing.T) {
		d := b.disk("Raj", t.TempDir())
		defer d.Close()
		vanishes(t, d, func() { os.Remove(file(d, "/a.mov")) })
	})
	// The same disk gets a new link, so its cache is closed and opened again. One
	// file the first one was still deleting, and after that it stops.
	t.Run("we were still deleting it", func(t *testing.T) {
		home := t.TempDir()
		d := again(t, b, home, "/a.mov", "/b.mov") // so it deletes that one first
		letGo := holdUp(t, d)
		d.C.Shrink(1 << 40)
		time.Sleep(100 * time.Millisecond)
		d.Close()
		beforeFiles(d, nil)
		was := d.C
		d = b.disk("Raj", home)
		defer d.Close()
		if !read(d, "/b.mov", 3) {
			t.Fatal("wrong at first")
		}
		until(t, "it is written", func() bool { return written(d, "/b.mov") })
		vanishes(t, d, letGo)
		until(t, "the first one is done", func() bool { was.mu.Lock(); defer was.mu.Unlock(); return !was.emptying })
		if !there(file(d, "/b.mov")) {
			t.Error("the first one has deleted what the second one has made")
		}
	})
}

// Windows does not delete what somebody else has open, such as a scanner. That
// takes a moment, so it tries again.
func TestDeletingTakesSomeTries(t *testing.T) {
	b := newBox(t, 400, 0)
	b.write("/a.mov", noise(1, 16<<20))
	d := again(t, b, t.TempDir(), "/a.mov")
	all, _ := filepath.Glob(filepath.Join(d.C.dir, "*.seg"))
	inside := filepath.Join(all[0], "inside") // a folder that is not empty stays, on every system
	os.Remove(all[0])
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	d.C.Shrink(1 << 40)
	time.Sleep(300 * time.Millisecond)
	if n := d.C.Size(); n != 16<<20 {
		t.Errorf("it still takes room, and it says %d bytes", n)
	}
	os.Remove(inside)
	until(t, "it has gone", func() bool {
		all, _ := filepath.Glob(filepath.Join(d.C.dir, "*.seg"))
		return len(all) == 0 && d.C.Size() == 0
	})
}

// A part that is damaged on this computer comes from the box again, and is
// counted once.
func TestDamagedHere(t *testing.T) {
	b, home := newBox(t, 400, 0), t.TempDir()
	want := noise(1, 16<<20)
	b.write("/a.mov", want)
	d := again(t, b, home, "/a.mov")
	d.Close()
	all, _ := filepath.Glob(filepath.Join(d.C.dir, "*.seg"))
	for _, n := range all {
		f, err := os.OpenFile(n, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteAt([]byte("damaged"), 5*blockSize+1000)
		f.Close()
	}
	d = b.disk("Raj", home)
	if len(all) != 1 || !bytes.Equal(readAll(t, d, "/a.mov"), want) {
		t.Error("it is wrong")
	}
	until(t, "all of it is on the disk again", func() bool { return len(d.C.writes) == 0 && d.C.Stats().Used == 16<<20 })
	if n := d.C.Stats().Net; n != blockSize {
		t.Errorf("%d bytes came from the box", n)
	}
}
