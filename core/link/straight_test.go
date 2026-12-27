package link

import (
	"bytes"
	"log"
	"sync"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
	"github.com/AtDexters-Lab/piccolo-drive/internal/slowline"
)

// TestStraight has the straight line, the relay or both break while a program
// reads and saves.
func TestStraight(t *testing.T) {
	if !slowline.Own(t) {
		return
	}
	defer func(was bool) { straight = was }(straight)
	straight = true
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	b := newBox(t, 60, 10*time.Millisecond)
	film, clip := noise(1, 90<<20), noise(2, 12<<20)
	b.write("film.mov", film)
	b.write("other.mov", clip)
	d := b.disk("raj", t.TempDir())
	names(t, d, "/")

	at := int64(0)
	// read goes on in the film and returns the longest time that a program had
	// to wait.
	read := func(how string, n int, most time.Duration) {
		t.Helper()
		h, err := d.Open(bg(t), "/film.mov", false, wire.Waiting)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		longest := time.Duration(0)
		buf := make([]byte, 1<<20)
		for range n {
			began := time.Now()
			if k, err := h.ReadAt(bg(t), buf, at); err != nil || !bytes.Equal(buf[:k], film[at:at+int64(k)]) {
				t.Fatalf("%s: %d bytes at %d MB, %v", how, k, at>>20, err)
			}
			longest = max(longest, time.Since(began))
			at += 1 << 20
		}
		t.Logf("%s: at most %v for one of %d MB", how, longest.Round(time.Millisecond), n)
		if longest > most {
			t.Errorf("%s: that is too long", how)
		}
	}
	relayed := func() int64 { down, up := b.line.Moved(); return down + up }

	was := relayed()
	read("straight", 10, 3*time.Second)
	if n := relayed() - was; n > 200_000 {
		t.Errorf("%d bytes went through the relay", n)
	}

	b.air.Broken.Store(true)
	save(t, d, "/while it breaks.mov", clip)
	read("the straight line breaks", 30, 6*time.Second)
	if d.Straight() {
		t.Error("it should be the usual way now")
	}
	sent(t, d)
	b.same("while it breaks.mov", clip)

	b.air.Broken.Store(false)
	until(t, "it goes straight again", d.Straight)
	was = relayed()
	read("straight again", 10, 3*time.Second)
	if n := relayed() - was; n > 200_000 {
		t.Errorf("%d bytes went through the relay", n)
	}

	b.line.Break(true)
	save(t, d, "/without the relay.mov", clip)
	read("the relay is gone", 15, 3*time.Second)
	sent(t, d)
	b.same("without the relay.mov", clip)
	if !d.Straight() || !d.T.Live() {
		t.Error("nobody needs the relay for this")
	}
	b.line.Break(false)

	b.cut(true)
	save(t, d, "/without anything.mov", clip)
	time.Sleep(12 * time.Second)
	if d.T.Live() || d.Straight() {
		t.Error("nothing is there, and nobody has noticed")
	}
	b.cut(false)
	began := time.Now()
	read("everything was gone", 5, 12*time.Second)
	until(t, "it goes straight again", d.Straight)
	t.Logf("straight again after %v", time.Since(began).Round(time.Millisecond))
	sent(t, d)
	b.same("without anything.mov", clip)
}

// TestBreakWhileSaving has the straight line die in the middle of a large save.
// Programs that read something else meanwhile do not wait behind it.
func TestBreakWhileSaving(t *testing.T) {
	if !slowline.Own(t) {
		return
	}
	defer func(was bool) { straight = was }(straight)
	straight = true
	b := newBox(t, 60, 10*time.Millisecond)
	film, big := noise(1, 20<<20), noise(2, 50<<20)
	b.write("film.mov", film)
	d := b.disk("raj", t.TempDir())
	names(t, d, "/")
	save(t, d, "/big.mov", big)
	until(t, "it is going out", func() bool { d.O.mu.Lock(); defer d.O.mu.Unlock(); return d.O.sentUp > 8<<20 })
	b.air.Broken.Store(true)
	broke := time.Now()
	var all sync.WaitGroup
	for i := range 5 {
		all.Go(func() {
			time.Sleep(time.Duration(i) * 700 * time.Millisecond)
			began, at := time.Now(), int64(3*i+2)<<20
			h, err := d.Open(bg(t), "/film.mov", false, wire.Waiting)
			if err != nil {
				t.Error(err)
				return
			}
			defer h.Close()
			buf := make([]byte, 64<<10)
			if n, err := h.ReadAt(bg(t), buf, at); err != nil || !bytes.Equal(buf[:n], film[at:at+int64(n)]) {
				t.Errorf("%d bytes at %d MB, %v", n, at>>20, err)
			}
			if _, err := d.R.Stat(bg(t), "/film.mov"); err != nil {
				t.Error(err)
			}
			took := time.Since(began).Round(time.Millisecond)
			if t.Logf("a program that reads %v after the break waits %v", began.Sub(broke).Round(100*time.Millisecond), took); took > 6*time.Second {
				t.Error("that is too long")
			}
		})
	}
	all.Wait()
	sent(t, d)
	b.same("big.mov", big)
}
