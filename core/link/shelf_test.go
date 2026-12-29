package link

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

func shows(t *testing.T, s *Shelf, p string) string {
	t.Helper()
	es, err := s.ReadDir(bg(t), p)
	if err != nil {
		t.Fatalf("list %s: %v", p, err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name)
	}
	slices.Sort(out)
	return strings.Join(out, "|")
}

func same(t *testing.T, what string, got, want any) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

func put(t *testing.T, s *Shelf, p string, data []byte) {
	t.Helper()
	h, err := s.Create(bg(t), p, wire.Waiting)
	if err != nil {
		t.Fatalf("create %s: %v", p, err)
	}
	defer h.Close()
	if _, err := h.WriteAt(bg(t), data, 0); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	i, err := h.Info(bg(t))
	if err != nil || i.Path != p {
		t.Fatalf("a new file at %s says it is at %s (%v)", p, i.Path, err)
	}
}

func TestShelf(t *testing.T) {
	a, b := newBox(t, 3000, time.Millisecond), newBox(t, 3000, time.Millisecond)
	a.write("Film/one.mov", noise(1, 300_000))
	b.write("Sound/two.wav", noise(2, 200_000))
	s := &Shelf{}
	var mu sync.Mutex
	var told []string
	s.Watch(func(all []News) {
		mu.Lock()
		defer mu.Unlock()
		for _, n := range all {
			told = append(told, [...]string{"+", "-", "*"}[n.What]+n.Path)
		}
	})
	heard := func(x string) {
		t.Helper()
		until(t, x, func() bool { mu.Lock(); defer mu.Unlock(); return slices.Contains(told, x) })
	}
	pa, pb := s.Add("Anna's disk"), s.Add(`Ben: "disk". `)
	da, db := a.disk("mia", t.TempDir()), b.disk("mia", t.TempDir())
	pa.Set(da)
	same(t, "top", shows(t, s, "/"), `$RECYCLE.BIN|Anna's disk|Ben- -disk-`)
	pb.Rename("Anna's disk")
	same(t, "the same name twice", pb.Name(), "Anna's disk (2)")
	pb.Rename("Ben's disk")
	heard("+/Ben's disk")

	// A disk that has not been reached has a folder that cannot be opened.
	i, err := s.Stat(bg(t), "/ben's DISK")
	same(t, "folder of a disk", i.Path, "/Ben's disk")
	same(t, "it is a folder", i.Dir && !i.Added && err == nil, true)
	var no *Refused
	if _, err := s.ReadDir(bg(t), "/Ben's disk"); err == nil || errors.As(err, &no) {
		t.Fatalf("a disk that is not there: %v", err)
	}
	same(t, "live", s.Live("/Ben's disk/Sound"), false)
	pb.Set(db)
	heard("+/Ben's disk/Sound")
	same(t, "live", s.Live("/Ben's disk/Sound"), true)
	same(t, "Ben's", shows(t, s, "/Ben's disk"), "Sound")

	// Reading, and what a file says about itself.
	h, err := s.Open(bg(t), "/anna's disk/film/ONE.mov", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 300_000)
	if n, err := h.ReadAt(bg(t), got, 0); n != len(got) || err != nil && err != io.EOF || !bytes.Equal(got, noise(1, 300_000)) {
		t.Fatalf("read %d bytes, %v", n, err)
	}
	i, _ = h.Info(bg(t))
	same(t, "path of an open file", i.Path, "/Anna's disk/Film/one.mov")
	h.Close()

	// The top belongs to nobody.
	for what, err := range map[string]error{
		"new folder":         s.Mkdir(bg(t), "/new"),
		"new file":           func() error { _, err := s.Create(bg(t), "/new.txt", wire.Waiting); return err }(),
		"delete a disk":      s.Rmdir(bg(t), "/Anna's disk"),
		"rename a disk":      s.Rename(bg(t), "/Anna's disk", "/Anna", false, wire.Background),
		"disk into a disk":   s.Rename(bg(t), "/Anna's disk", "/Ben's disk/Anna", false, wire.Background),
		"file to the top":    s.Rename(bg(t), "/Anna's disk/Film/one.mov", "/one.mov", false, wire.Background),
		"delete the bin":     s.Rmdir(bg(t), wire.Bin),
		"the owner's file":   s.Remove(bg(t), "/Anna's disk/Film/one.mov", wire.Background),
		"the owner's folder": s.Rmdir(bg(t), "/Ben's disk/Sound"),
	} {
		if !Is(err, wire.NotYours) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	same(t, "a folder that is there", Is(s.Mkdir(bg(t), "/Ben's disk"), wire.Exists), true)

	// Saving, and moving on one disk.
	put(t, s, "/Anna's disk/Film/note.txt", []byte("hello"))
	put(t, s, "/Ben's disk/Sound/list.txt", []byte("songs"))
	sent(t, da, db)
	a.same("Film/note.txt", []byte("hello"))
	if err := s.Rename(bg(t), "/Anna's disk/Film/note.txt", "/Anna's disk/letter.txt", false, wire.Background); err != nil {
		t.Fatal(err)
	}
	a.same("letter.txt", []byte("hello"))
	if err := s.Rename(bg(t), "/Anna's disk/letter.txt", "/Ben's disk/letter.txt", false, wire.Background); err != ErrOtherDisk {
		t.Fatalf("to another disk: %v", err)
	}
	a.same("letter.txt", []byte("hello"))

	// The bin. File Explorer writes a note about a file first, then moves it.
	bin := wire.Bin + "/S-1-5-21-1"
	if _, err := s.Stat(bg(t), bin); !Is(err, wire.NotFound) {
		t.Fatalf("my part of the bin: %v", err)
	}
	if err := s.Mkdir(bg(t), bin); err != nil {
		t.Fatal(err)
	}
	same(t, "again", Is(s.Mkdir(bg(t), bin), wire.Exists), true)
	put(t, s, bin+"/$IABCDE.txt", []byte("where it was"))
	if err := s.Rename(bg(t), "/Ben's disk/Sound/list.txt", bin+"/$RABCDE.txt", false, wire.Background); err != nil {
		t.Fatal(err)
	}
	sent(t, da, db)
	inBins := func(x *box) string {
		found, _ := filepath.Glob(filepath.Join(x.dir, ".piccolo/bins/*/$RECYCLE.BIN/S-1-5-21-1/*"))
		for i := range found {
			found[i] = filepath.Base(found[i])
		}
		return strings.Join(found, "|")
	}
	same(t, "Ben's part", inBins(b), "$RABCDE.txt") // it stayed on its disk
	same(t, "bin", shows(t, s, bin), "$IABCDE.txt|$RABCDE.txt")
	same(t, "top of the bin", shows(t, s, wire.Bin), "S-1-5-21-1")
	same(t, "the bin is not shown twice", shows(t, s, "/Ben's disk"), "Sound")
	if _, err := s.Stat(bg(t), "/Ben's disk/$RECYCLE.BIN/S-1-5-21-1"); !Is(err, wire.NotFound) {
		t.Fatalf("the bin inside a disk: %v", err)
	}
	if err := s.Rename(bg(t), bin+"/$RABCDE.txt", "/Anna's disk/list.txt", false, wire.Background); err != ErrOtherDisk {
		t.Fatalf("from the bin to another disk: %v", err)
	}
	if err := s.Rename(bg(t), bin+"/$RABCDE.txt", "/Ben's disk/Sound/list.txt", false, wire.Background); err != nil {
		t.Fatal(err)
	}
	b.same("Sound/list.txt", []byte("songs"))
	if err := s.Remove(bg(t), bin+"/$IABCDE.txt", wire.Background); err != nil {
		t.Fatal(err)
	}
	if err := s.Rmdir(bg(t), bin); err != nil {
		t.Fatal(err)
	}
	for _, x := range []*box{a, b} {
		if found, _ := filepath.Glob(filepath.Join(x.dir, ".piccolo/bins/*/$RECYCLE.BIN/S-1-5-21-1")); len(found) > 0 {
			t.Fatalf("a part of the bin is left: %v", found)
		}
	}

	// What others do is told with the right place.
	raj := a.disk("raj", t.TempDir())
	shows(t, s, "/Anna's disk/Film")
	save(t, raj, "/Film/raj.txt", []byte("hi"))
	heard("+/Anna's disk/Film/raj.txt")

	size, free := s.Space()
	same(t, "space", size > 0 && free > 0 && free <= size, true)

	pb.Remove()
	same(t, "top", shows(t, s, "/"), `$RECYCLE.BIN|Anna's disk`)
	heard("-/Ben's disk")
}

// TestTakingADiskAway takes a disk away while a program reads from it.
func TestTakingADiskAway(t *testing.T) {
	a := newBox(t, 0.5, 20*time.Millisecond)
	a.write("long.mov", noise(1, 3_000_000))
	s := &Shelf{}
	pl, d := s.Add("Anna's disk"), a.disk("mia", t.TempDir())
	pl.Set(d)
	h, err := s.Open(bg(t), "/Anna's disk/long.mov", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, "/Anna's disk/mine.txt", noise(3, 500_000))
	ended := make(chan error, 1)
	go func() {
		_, err := h.ReadAt(context.Background(), make([]byte, 2_000_000), 0)
		ended <- err
	}()
	time.Sleep(200 * time.Millisecond)
	began := time.Now()
	pl.Remove()
	if err := <-ended; err == nil {
		t.Fatal("the file was read after its disk was taken away")
	}
	d.Close()
	if d := time.Since(began); d > 2*time.Second {
		t.Fatalf("it took %v", d)
	}
	if _, err := h.ReadAt(bg(t), make([]byte, 10), 0); err != errAway {
		t.Fatalf("reading later: %v", err)
	}
	if err := h.Sync(); err != errAway {
		t.Fatalf("saving later: %v", err)
	}
	h.Close()
	if _, err := s.Stat(bg(t), "/Anna's disk"); !Is(err, wire.NotFound) {
		t.Fatalf("its folder: %v", err)
	}
}

// A disk that people can only look at stands next to one they can work on.
func TestShelfReadOnly(t *testing.T) {
	a, b := newBox(t, 3000, time.Millisecond), newBox(t, 3000, time.Millisecond)
	a.write("Film/one.mov", noise(1, 300_000))
	b.write("Sound/two.wav", noise(2, 1000))
	raj := a.disk("raj", t.TempDir())
	s := &Shelf{}
	s.Add("Film").Set(raj)
	put(t, s, "/Film/Film/his.txt", []byte("his notes")) // before that
	sent(t, raj)

	a.s.ReadOnly = true
	s = &Shelf{}
	s.Add("Look").Set(a.disk("mia", t.TempDir()))
	if err := s.Mkdir(bg(t), wire.Bin+"/S-1-5-21-1"); !Is(err, wire.NotYours) {
		t.Errorf("a bin: %v", err)
	}
	if size, free := s.Space(); size == 0 || free != size {
		t.Errorf("Windows would say that there is no room: %d of %d", free, size)
	}
	work := b.disk("mia", t.TempDir())
	s.Add("Work").Set(work)
	n, f := work.Space()
	if size, free := s.Space(); size <= n || free != f {
		t.Errorf("%d of %d are free, and on the one for work %d of %d", free, size, f, n)
	}
	same(t, "one", s.ReadOnly("/Look") && s.ReadOnly("/look/Film") && s.ReadOnly("/Look/Film/new.txt"), true)
	same(t, "the other", s.ReadOnly("/Work") || s.ReadOnly("/Work/Sound") || s.ReadOnly("/") || s.ReadOnly("/nothing") || s.ReadOnly(wire.Bin), false)

	h, err := s.Open(bg(t), "/Look/Film/his.txt", false, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 9)
	if n, err := h.ReadAt(bg(t), got, 0); string(got[:n]) != "his notes" {
		t.Errorf("%q %v", got[:n], err)
	}
	i, err := h.Info(bg(t))
	same(t, "nobody's", i.Mine() || i.By != "" || err != nil, false)
	h.Close()

	for what, err := range map[string]error{
		"new folder":    s.Mkdir(bg(t), "/Look/New"),
		"new file":      func() error { _, err := s.Create(bg(t), "/Look/Film/new.txt", wire.Waiting); return err }(),
		"over a file":   func() error { _, err := s.Open(bg(t), "/Look/Film/his.txt", true, wire.Waiting); return err }(),
		"delete a file": s.Remove(bg(t), "/Look/Film/his.txt", wire.Background),
		"rename a file": s.Rename(bg(t), "/Look/Film/his.txt", "/Look/his.txt", false, wire.Background),
		"put it away":   s.Rename(bg(t), "/Look/Film/his.txt", wire.Bin+"/S-1-5-21-1/x", false, wire.Background),
		"a folder":      s.Rmdir(bg(t), "/Look/Film"),
	} {
		if !Is(err, wire.NotYours) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if err := s.Mkdir(bg(t), wire.Bin+"/S-1-5-21-1"); err != nil {
		t.Errorf("a bin, for the other disk: %v", err)
	}
	put(t, s, "/Work/Sound/list.txt", []byte("songs"))
	sent(t, work)
	b.same("Sound/list.txt", []byte("songs"))
	same(t, "the bin", len(shows(t, s, wire.Bin)) > 0, true)
	for _, x := range []string{"New", "Film/new.txt", "his.txt", wire.Bin} {
		if _, err := os.Stat(filepath.Join(a.dir, x)); err == nil {
			t.Errorf("%s is on the disk", x)
		}
	}
	a.same("Film/his.txt", []byte("his notes"))
}
