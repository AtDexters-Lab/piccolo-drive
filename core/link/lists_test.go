package link

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// holdLists keeps the lists of the folder for one computer back once they are
// made, until they are let go one by one.
func (b *box) holdLists(who, dir string) (asked *atomic.Int32, let func(n int)) {
	asked, gate := new(atomic.Int32), make(chan struct{}, 1000)
	f := func(from, of string) {
		if from == who && of == dir {
			asked.Add(1)
			<-gate
		}
	}
	b.list.Store(&f)
	let = func(n int) {
		for range n {
			gate <- struct{}{}
		}
	}
	b.t.Cleanup(sync.OnceFunc(func() { let(900) }))
	return asked, let
}

func inList(d *Disk, p string) bool { _, there := d.T.Known(p); return there }

func outdated(d *Disk, dir string) bool {
	d.T.mu.Lock()
	defer d.T.mu.Unlock()
	f := d.T.dirs[fold(dir)]
	return f != nil && f.stale
}

// together makes a folder that both have open.
func together(t *testing.T, b *box, dir string) (raj, mia *Disk) {
	raj, mia = b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	if err := raj.Mkdir(bg(t), dir); err != nil {
		t.Fatal(err)
	}
	until(t, "mia sees the folder", func() bool { _, err := mia.ReadDir(bg(t), dir); return err == nil })
	return raj, mia
}

// Raj copies many files into a folder with many others that Mia has open too.
// The box is not asked for the long list all the time, and Raj sees what Mia
// saves there while he is still copying.
func TestFewLists(t *testing.T) {
	b := newBox(t, 20, 2*time.Millisecond)
	const n, before = 800, 1200
	if err := os.Mkdir(filepath.Join(b.dir, "Stills"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range before {
		if err := os.WriteFile(filepath.Join(b.dir, "Stills", fmt.Sprintf("%04d.png", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	names(t, raj, "/Stills")
	names(t, mia, "/Stills")
	var by sync.Map
	count := func(who, _ string) { n, _ := by.LoadOrStore(who, new(atomic.Int32)); n.(*atomic.Int32).Add(1) }
	b.list.Store(&count)
	arrived := func() int { all, _ := os.ReadDir(filepath.Join(b.dir, "Stills")); return len(all) - before }
	start := time.Now()
	for i := range n {
		save(t, raj, fmt.Sprintf("/Stills/%04d.jpg", i), noise(uint64(i), 4000))
	}
	until(t, "some are there", func() bool { return arrived() > n/5 })
	save(t, mia, "/Stills/notes.txt", []byte("the third one is best"))
	until(t, "raj sees what mia has saved", func() bool { return inList(raj, "/Stills/notes.txt") })
	if arrived() > n {
		t.Error("only when everything had been copied")
	}
	sent(t, raj, mia)
	took := time.Since(start)
	for _, d := range []*Disk{raj, mia} {
		until(t, "everything is in the list", func() bool { return len(names(t, d, "/Stills")) == 9*(before+n)+len("notes.txt") })
	}
	by.Range(func(who, x any) bool {
		got := int(x.(*atomic.Int32).Load())
		t.Logf("%s asked for %d lists in %v", who, got, took.Round(time.Millisecond))
		if most := 12 + int(5*took.Seconds()); got > most {
			t.Errorf("%s asked for more than %d", who, most)
		}
		return true
	})
}

// A program makes many files while the box needs long for its list. It does
// not have to wait for that. Somebody who only looks for a file does: it may be
// the one the box has told us about.
func TestNewFilesDoNotWait(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	raj, mia := together(t, b, "/Stills")
	looks := b.disk("lea", t.TempDir())
	if _, err := looks.ReadDir(bg(t), "/Stills"); err != nil {
		t.Fatal(err)
	}
	save(t, raj, "/Stills/0.tif", []byte("frame"))
	sent(t, raj)
	until(t, "all is quiet", func() bool { return !outdated(raj, "/Stills") && inList(looks, "/Stills/0.tif") })
	asked, let := b.holdLists("raj-pc", "/Stills")
	save(t, mia, "/Stills/a.jpg", []byte("a"))
	until(t, "raj's computer asks what is there", func() bool { return asked.Load() == 1 })
	save(t, mia, "/Stills/b.jpg", []byte("b"))
	until(t, "it hears that this is not all", func() bool { return outdated(raj, "/Stills") })
	start := time.Now()
	for i := range 3 {
		save(t, raj, fmt.Sprintf("/Stills/%d.tif", i+1), []byte("frame"))
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("three small files took %v", took)
	}
	let(100)
	until(t, "everything is in the list", func() bool { return names(t, raj, "/Stills") == "0.tif|1.tif|2.tif|3.tif|a.jpg|b.jpg" })

	put := func(name string) {
		if err := mia.Rename(bg(t), "/"+name, "/Stills/"+name, false, wire.Waiting); err != nil {
			t.Fatal(err)
		}
	}
	save(t, mia, "/c.jpg", []byte("c"))
	save(t, mia, "/d.jpg", []byte("d"))
	sent(t, mia)
	until(t, "all is quiet", func() bool { return !outdated(looks, "/Stills") && inList(looks, "/Stills/b.jpg") })
	asked, let = b.holdLists("lea-pc", "/Stills")
	put("c.jpg")
	until(t, "lea's computer asks what is there", func() bool { return asked.Load() >= 1 })
	put("d.jpg")
	until(t, "it hears that this is not all", func() bool { return outdated(looks, "/Stills") })
	time.AfterFunc(200*time.Millisecond, func() { let(100) })
	if _, err := looks.Stat(bg(t), "/Stills/c.jpg"); err != nil {
		t.Errorf("lea's program does not find what mia has saved: %v", err)
	}
}

// Something changes while a list is on its way that does not have it. Mia's
// window shows it in the end, although nobody asks for it.
func TestChangeWhileAsking(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	raj, mia := together(t, b, "/Stills")
	asked, let := b.holdLists("mia-pc", "/Stills")
	save(t, raj, "/Stills/a.jpg", []byte("a"))
	until(t, "mia's computer asks what is there", func() bool { return asked.Load() == 1 })
	save(t, raj, "/Stills/b.jpg", []byte("b"))
	sent(t, raj)
	until(t, "it hears that this is not all", func() bool { return outdated(mia, "/Stills") })
	let(100)
	until(t, "mia's window has both", func() bool { return inList(mia, "/Stills/a.jpg") && inList(mia, "/Stills/b.jpg") })
}

// The same with what Mia changes herself: a list that is older does not take
// it back, not even for a moment.
func TestOwnChangeWhileAsking(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	raj, mia := together(t, b, "/Stills")
	save(t, mia, "/Stills/old.jpg", []byte("old"))
	save(t, mia, "/Stills/draft.jpg", []byte("draft"))
	sent(t, mia)
	until(t, "all is quiet", func() bool { return !outdated(mia, "/Stills") })
	asked, let := b.holdLists("mia-pc", "/Stills")
	save(t, raj, "/Stills/a.jpg", []byte("a"))
	until(t, "mia's computer asks what is there", func() bool { return asked.Load() == 1 })
	save(t, mia, "/Stills/new.jpg", []byte("new"))
	sent(t, mia)
	if err := mia.Remove(bg(t), "/Stills/old.jpg", wire.Waiting); err != nil {
		t.Fatal(err)
	}
	if err := mia.Rename(bg(t), "/Stills/draft.jpg", "/Stills/final.jpg", false, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	let(1)
	until(t, "the older list has come", func() bool { return inList(mia, "/Stills/a.jpg") })
	if got := names(t, mia, "/Stills"); got != "a.jpg|final.jpg|new.jpg" {
		t.Errorf("mia sees %s", got)
	}
	let(100)
	until(t, "the box says the same", func() bool { return asked.Load() > 1 && !outdated(mia, "/Stills") })
	if got := names(t, mia, "/Stills"); got != "a.jpg|final.jpg|new.jpg" {
		t.Errorf("in the end mia sees %s", got)
	}
}

// The line breaks before a list has come. When it is back, Mia's window shows
// what is there, although nothing else has changed.
func TestListAfterOutage(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	raj, mia := together(t, b, "/Stills")
	asked, let := b.holdLists("mia-pc", "/Stills")
	save(t, raj, "/Stills/a.jpg", []byte("a"))
	sent(t, raj)
	until(t, "mia's computer asks what is there", func() bool { return asked.Load() == 1 })
	b.cut(true)
	until(t, "mia's computer has noticed", func() bool { return !mia.T.Live() && outdated(mia, "/Stills") })
	let(100)
	b.cut(false)
	until(t, "mia's window has it", func() bool { return inList(mia, "/Stills/a.jpg") })
}

// A program writes the new version of a film beside the older one, and puts it in
// its place when the box has all of it already. Nobody finds the older one there
// again, not even before the next list comes.
func TestReplacedWhenComplete(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	raj := b.disk("raj", t.TempDir())
	ctx := bg(t)
	stillWait = 100 * time.Millisecond
	defer func() { stillWait = 5 * time.Second }()
	save(t, raj, "/scene.mov", noise(1, 100<<10))
	save(t, raj, "/new.tmp", noise(3, 1000)) // left from before
	sent(t, raj)
	newer := noise(2, 90<<10)
	h, err := raj.Open(ctx, "/new.tmp", true, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt(ctx, newer, 0); err != nil {
		t.Fatal(err)
	}
	x := raj.O.At("/new.tmp")
	until(t, "the box has all of it", func() bool { x.mu.Lock(); defer x.mu.Unlock(); return x.idle })
	names(t, raj, "/")
	b.holdLists("raj", "/")
	if err := raj.Rename(ctx, "/new.tmp", "/scene.mov", true, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	h.Close()
	until(t, "it is a normal file", func() bool { return raj.O.At("/scene.mov") == nil })
	if got := readAll(t, raj, "/scene.mov"); !bytes.Equal(got, newer) {
		t.Errorf("there are %d bytes, want the %d of the newer one", len(got), len(newer))
	}
	raj.Stay("/scene.mov", true)
	if i, err := raj.Where(ctx, "/scene.mov"); err != nil || i.Size != int64(len(newer)) {
		t.Errorf("it has %d bytes, %v", i.Size, err)
	}
}
