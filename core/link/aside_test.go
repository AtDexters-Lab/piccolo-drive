package link

import (
	"bytes"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// change opens what is at p now, reads its beginning, and writes a little into it.
func change(t *testing.T, d *Disk, p string, is []byte) {
	t.Helper()
	ctx := bg(t)
	until(t, "the other one is at "+p, func() bool {
		i, err := d.Stat(ctx, p)
		return err == nil && i.Size == int64(len(is)) && !i.Arriving
	})
	h, err := d.Open(ctx, p, true, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	start := make([]byte, 20)
	if _, err := h.ReadAt(ctx, start, 0); err != nil || !bytes.Equal(start, is[:20]) {
		t.Fatalf("it begins with %x (%v)", start, err)
	}
	if _, err := h.WriteAt(ctx, []byte("again"), 100); err != nil {
		t.Fatal(err)
	}
	h.Close()
	copy(is[100:], "again")
}

// Raj's file is put aside because Mia was faster. A program of his that opens
// hers in this very moment must stay with hers.
func TestOpenedWhilePutAside(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	ctx := bg(t)
	his, hers := noise(1, 5000), noise(2, 6000)
	save(t, raj, "/e.aep", his)
	sent(t, raj)
	until(t, "mia sees it", func() bool { i, err := mia.Stat(ctx, "/e.aep"); return err == nil && !i.Arriving })
	h, err := raj.Open(ctx, "/e.aep", true, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt(ctx, []byte("raj"), 10); err != nil {
		t.Fatal(err)
	}
	copy(his[10:], "raj")
	save(t, mia, "/e.aep", hers)
	sent(t, mia)
	h.Close()
	until(t, "his is put aside", func() bool { return raj.O.At("/e (raj).aep") != nil })
	change(t, raj, "/e.aep", hers)
	sent(t, raj, mia)
	b.same("e (raj).aep", his)
	b.same("e.aep", hers)
}

// Mia moves a file of Raj's that is still arriving, and puts another one there.
func TestOpenedWhileMoved(t *testing.T) {
	b := newBox(t, 8, time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	ctx := bg(t)
	his, hers := noise(1, 4<<20), noise(2, 6000)
	save(t, raj, "/x.mov", his)
	until(t, "mia moves it", func() bool { return mia.Rename(ctx, "/x.mov", "/y.mov", false, wire.Background) == nil })
	save(t, mia, "/x.mov", hers)
	until(t, "raj's app knows where his is", func() bool { return raj.O.At("/y.mov") != nil })
	change(t, raj, "/x.mov", hers)
	sent(t, raj, mia)
	b.same("y.mov", his)
	b.same("x.mov", hers)
}

// Raj has one of the disk's files open. Mia puts another one of his, which is
// still arriving, in its place. What he writes now must not end up in that.
func TestOpenedBeforeItCame(t *testing.T) {
	b := newBox(t, 8, time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	ctx := bg(t)
	his, old := noise(1, 4<<20), noise(2, 6000)
	save(t, raj, "/x.aep", old)
	sent(t, raj)
	until(t, "mia has all of it", func() bool { i, err := mia.Stat(ctx, "/x.aep"); return err == nil && !i.Arriving })
	h, err := raj.Open(ctx, "/x.aep", true, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.ReadAt(ctx, make([]byte, 20), 0); err != nil {
		t.Fatal(err)
	}
	save(t, raj, "/y.mov", his)
	if err := mia.Remove(ctx, "/x.aep", wire.Background); err != nil {
		t.Fatal(err)
	}
	until(t, "mia moves it", func() bool { return mia.Rename(ctx, "/y.mov", "/x.aep", false, wire.Background) == nil })
	until(t, "raj's app knows where it is", func() bool { x := raj.O.At("/x.aep"); return x != nil && x.Entry().Size == int64(len(his)) })
	if _, err := h.WriteAt(ctx, []byte("again"), 100); !Is(err, wire.Busy) {
		t.Errorf("writing into what is there now: %v", err)
	}
	h.Close()
	sent(t, raj, mia)
	b.same("x.aep", his)
}

// A file of ours comes to a name in the very moment a program makes a new one.
func TestMadeWhereOneCame(t *testing.T) {
	b := newBox(t, 8, time.Millisecond)
	raj := b.disk("raj", t.TempDir())
	his := noise(1, 3<<20)
	save(t, raj, "/x.mov", his)
	if _, err := raj.O.Make("/x.mov", nil, "", false); !Is(err, wire.Exists) {
		t.Errorf("making another one: %v", err)
	}
	sent(t, raj)
	b.same("x.mov", his)
}
