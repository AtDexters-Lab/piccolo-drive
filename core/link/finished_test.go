package link

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// unheard cuts the line as soon as the box has all of the next file, before it
// can say so. wait waits for that. Nobody reads the file until then, because in
// Windows that would keep it from being replaced.
func (b *box) unheard() (wait func()) {
	var once sync.Once
	complete := make(chan struct{})
	breaks := func(p string) {
		if path.Base(p) == "done" {
			once.Do(func() { b.cut(true); close(complete) })
		}
	}
	b.after.Store(&breaks)
	return func() {
		b.t.Helper()
		select {
		case <-complete:
		case <-time.After(15 * time.Second):
			b.t.Fatal("the box never had all of it")
		}
	}
}

// changes is a program that opens a file, writes a word into it and closes it.
func changes(t *testing.T, d *Disk, p, word string, at int) {
	t.Helper()
	ctx := bg(t)
	h, err := d.Open(ctx, p, true, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.WriteAt(ctx, []byte(word), int64(at)); err != nil {
		t.Fatal(err)
	}
}

// The box has all of a film that Raj has changed, and the line breaks before he
// hears of that. He changes it once more. What the box has finished stays until
// something newer has taken its place, also if there is no room for the version
// before.
func TestFinishedStays(t *testing.T) {
	const early = "before the answer after "
	for i := range 20 {
		way := []string{"the app is closed", "the app crashes", "the power goes", early + "a crash", early + "a power cut"}[i%5]
		room, before := i/5%2 == 0, i/10 == 0
		t.Run(fmt.Sprintf("%s, room for older versions %v, a film the box has had before %v", way, room, before), func(t *testing.T) {
			t.Parallel()
			b, home := newBox(t, 100, time.Millisecond), t.TempDir()
			raj := b.disk("raj", home)
			powerMayGo(raj)
			names(t, raj, "/")
			film := noise(1, 3_000_000)
			first := film
			var wait func()
			if before {
				save(t, raj, "/film.mov", film)
				sent(t, raj)
				wait = b.unheard()
				changes(t, raj, "/film.mov", "first", 10)
				first = with(film, "first", 10)
			} else {
				wait = b.unheard()
				save(t, raj, "/film.mov", film)
			}
			has := func() []byte { x, _ := os.ReadFile(filepath.Join(b.dir, "film.mov")); return x }
			if wait(); !bytes.Equal(has(), first) {
				t.Fatal("the box does not have what he saved first")
			}
			second := with(first, "second", 2_000_000)
			late := strings.HasPrefix(way, early)
			if !late {
				time.Sleep(50 * time.Millisecond) // the answer is lost by now
				changes(t, raj, "/film.mov", "second", 2_000_000)
			}
			switch way {
			case "the app is closed":
				raj.Close()
			case "the power goes", early + "a power cut":
				settled(t, raj, "/film.mov")
				home = leftOf(t, raj, home, 1)
				killed(raj)
			default:
				home = leftOf(t, raj, home, 0)
				killed(raj)
			}
			// What was kept for reading has made room for something else.
			kept, _ := filepath.Glob(filepath.Join(home, "*", "parts"))
			for _, x := range kept {
				os.RemoveAll(x)
			}
			if !room {
				older, _ := filepath.Glob(filepath.Join(b.dir, ".piccolo", "older", "*", "*"))
				if len(older) == 0 && before {
					t.Fatal("there is no older version")
				}
				for _, x := range older {
					os.Remove(x)
				}
			}
			var mu sync.Mutex
			var bad []string
			asked, answer := make(chan struct{}), make(chan struct{})
			var again sync.Once
			looks := func(p string) {
				if path.Base(path.Dir(p)) == "new" && late {
					again.Do(func() { close(asked); <-answer })
				}
				if x := has(); !bytes.Equal(x, first) && !bytes.Equal(x, second) {
					mu.Lock()
					bad = append(bad, fmt.Sprintf("after %s it has %d bytes", p, len(x)))
					mu.Unlock()
				}
			}
			b.after.Store(&looks)
			b.cut(false)
			raj = b.disk("raj", home)
			want := second
			if late {
				<-asked
				changes(t, raj, "/film.mov", "second", 2_000_000)
				close(answer)
				if way == early+"a power cut" && before && !room {
					want = first // the box can have something newer than what he saw, and nobody has what that was made from
				}
			}
			sent(t, raj)
			b.has(map[string][]byte{"film.mov": want})
			mu.Lock()
			defer mu.Unlock()
			if len(bad) > 0 {
				t.Errorf("the film was whole on the box, and then %d times not: %s", len(bad), bad[0])
			}
		})
	}
}

// A program has saved a document and closed it, and right after that the app
// crashes. The computer goes on, so all that it wrote is there.
func TestCrashAfterClosing(t *testing.T) {
	for _, before := range []bool{false, true} {
		t.Run(fmt.Sprintf("a document that was there before %v", before), func(t *testing.T) {
			b, ctx, home := newBox(t, 400, time.Millisecond), bg(t), t.TempDir()
			raj := b.disk("raj", home)
			names(t, raj, "/")
			doc := noise(2, 20_000)
			if before {
				save(t, raj, "/doc.aep", noise(1, 30_000))
				sent(t, raj)
				h, err := raj.Open(ctx, "/doc.aep", true, wire.Waiting)
				if err != nil {
					t.Fatal(err)
				}
				if err = h.Truncate(ctx, 0); err == nil {
					_, err = h.WriteAt(ctx, doc, 0)
				}
				if h.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				save(t, raj, "/doc.aep", doc)
			}
			left := leftOf(t, raj, home, 0)
			b.cut(true)
			killed(raj)
			b.cut(false)
			raj = b.disk("raj", left)
			sent(t, raj)
			b.has(map[string][]byte{"doc.aep": doc})
		})
	}
}

// Raj has copied many files while the box was away, and starts the app again.
// Each file that is being made safe holds a thread, and Go ends a program that
// has too many of them.
func TestFewAtATime(t *testing.T) {
	b, home := newBox(t, 400, time.Millisecond), t.TempDir()
	raj := b.disk("raj", home)
	names(t, raj, "/")
	b.cut(true)
	const files = 100
	for i := range files {
		save(t, raj, fmt.Sprintf("/frame%03d.dpx", i), noise(uint64(i), 100))
	}
	crash(raj, false)
	b.cut(false)
	done := diskBusy(raj)
	raj = b.disk("raj", home)
	time.Sleep(500 * time.Millisecond)
	power.Lock()
	n := power.waits[raj.O.dir]
	power.Unlock()
	done()
	if n < 1 || n > 8 {
		t.Errorf("%d of %d files are being made safe at the same moment", n, files)
	}
	sent(t, raj)
	es, _ := os.ReadDir(b.dir)
	if len(es) != files+1 { // and .piccolo
		t.Errorf("the box has %d files", len(es)-1)
	}
}

// The line was away, and now it is back. The app notices that soon, although
// nothing has changed on the box. If the line was away for longer, it asks less
// and less often, but at once when anything else gets through.
func TestBackAtOnce(t *testing.T) {
	for _, long := range []bool{false, true} {
		t.Run(fmt.Sprintf("away for long %v", long), func(t *testing.T) {
			t.Parallel()
			b := newBox(t, 400, time.Millisecond)
			raj := b.disk("raj", t.TempDir())
			names(t, raj, "/")
			b.cut(true)
			until(t, "the app notices", func() bool { return !raj.T.Live() })
			if long {
				time.Sleep(4 * time.Second) // the next time would be 3.5 s from now
			}
			b.cut(false)
			start := time.Now()
			if long {
				if _, err := raj.R.Hello(bg(t)); err != nil {
					t.Fatal(err)
				}
			}
			until(t, "the box is there again", raj.T.Live)
			if took := time.Since(start); took > 1800*time.Millisecond {
				t.Errorf("that took %v", took)
			}
		})
	}
}

// A program has saved by renaming, and right after that the app crashes. What it
// saves after the next start takes the place of its own last one.
func TestCrashAfterRenaming(t *testing.T) {
	b, ctx, home := newBox(t, 400, time.Millisecond), bg(t), t.TempDir()
	raj := b.disk("raj", home)
	names(t, raj, "/")
	saves := func(doc []byte) {
		t.Helper()
		save(t, raj, "/doc.tmp", doc)
		sent(t, raj) // so only the renaming is left
		if err := raj.Rename(ctx, "/doc.tmp", "/doc.aep", true, wire.Waiting); err != nil {
			t.Fatal(err)
		}
	}
	saves(noise(1, 20_000))
	time.Sleep(500 * time.Millisecond)
	for i := range uint64(5) {
		doc := noise(i, 20_000)
		saves(doc)
		left := leftOf(t, raj, home, 0)
		killed(raj)
		home = left
		raj = b.disk("raj", home)
		b.has(map[string][]byte{"doc.aep": doc})
	}
}

// The app crashes in the moment in which a program's new document takes the
// place of one that the box has not heard of yet. So both are there at the next
// start. The newest one gets the name, whichever arrives first, and what the
// program saves then goes there as well.
func TestCrashWhileReplacing(t *testing.T) {
	for _, first := range []string{"older", "newer"} {
		t.Run("the "+first+" one arrives first", func(t *testing.T) {
			b, ctx, home := newBox(t, 400, time.Millisecond), bg(t), t.TempDir()
			raj := b.disk("raj", home)
			names(t, raj, "/")
			b.cut(true)
			docs := [][]byte{noise(1, 20_000), noise(2, 30_000), noise(3, 25_000)}
			save(t, raj, "/doc.aep", docs[0])
			save(t, raj, "/doc.tmp", docs[1])
			older, newer := raj.O.At("/doc.aep"), raj.O.At("/doc.tmp")
			var left string
			power.Lock()
			power.goes[raj.O.dir] = func() {
				if newer.info().Path != "/doc.aep" || left != "" {
					return
				}
				if x := leftOf(t, raj, home, 0); len(kept(t, x, "data")) == 2 {
					left = x
				}
			}
			power.Unlock()
			if err := raj.Rename(ctx, "/doc.tmp", "/doc.aep", true, wire.Waiting); err != nil {
				t.Fatal(err)
			}
			power.Lock()
			delete(power.goes, raj.O.dir)
			power.Unlock()
			if left == "" {
				t.Fatal("the older one was never there together with the newer one")
			}
			killed(raj)

			before, after := older.file, newer.file
			if first == "newer" {
				before, after = after, before
			}
			there, soon := make(chan struct{}), time.Now().Add(time.Second)
			waits := func(_, p string) bool { // the other one waits until the first is there, or the box has ended that
				select {
				case <-there:
					return false
				default:
					return p == "/v1/new/"+after+"/done" && time.Now().Before(soon)
				}
			}
			arrives := func(p string) {
				if p == "/v1/new/"+before+"/done" {
					close(there)
				}
			}
			b.lose.Store(&waits)
			b.after.Store(&arrives)
			b.cut(false)
			raj = b.disk("raj", left)
			sent(t, raj)
			b.same("doc.aep", docs[1])
			save(t, raj, "/doc.tmp", docs[2])
			if err := raj.Rename(ctx, "/doc.tmp", "/doc.aep", true, wire.Waiting); err != nil {
				t.Fatal(err)
			}
			sent(t, raj)
			b.same("doc.aep", docs[2])
		})
	}
}

// The box has all of a film with Raj's last changes, and only the first of them
// is left at his computer after a power cut. Before the box says what it has, the
// app is started once more. In between he goes on with the film as he sees it.
// That counts, and not a mixture that no program has ever seen.
func TestStartedTwice(t *testing.T) {
	for _, when := range []string{"after the first start", "after the second start", "never, but a program has it open"} {
		for _, second := range []string{"the app crashes", "the app is closed", "the computer is started again"} {
			t.Run("he changes it "+when+", "+second, func(t *testing.T) {
				t.Parallel()
				b, ctx, home := newBox(t, 400, time.Millisecond), bg(t), t.TempDir()
				raj := b.disk("raj", home)
				powerMayGo(raj)
				names(t, raj, "/")
				film := noise(1, 3_000_000)
				save(t, raj, "/film.mov", film)
				sent(t, raj)
				h, err := raj.Open(ctx, "/film.mov", true, wire.Waiting)
				if err != nil {
					t.Fatal(err)
				}
				writes := func(word string, at int) {
					t.Helper()
					if _, err := h.WriteAt(ctx, []byte(word), int64(at)); err != nil {
						t.Fatal(err)
					}
				}
				writes("first", 10)
				if err := h.Sync(); err != nil {
					t.Fatal(err)
				}
				saw := with(film, "first", 10)
				done, wait := diskBusy(raj), b.unheard()
				writes("third", 10)
				writes("later", 2_000_000)
				h.Close()
				has := func() []byte { x, _ := os.ReadFile(filepath.Join(b.dir, "film.mov")); return x }
				if wait(); !bytes.Equal(has(), with(with(film, "third", 10), "later", 2_000_000)) {
					t.Fatal("the box does not have what he wrote last")
				}
				left := leftOf(t, raj, home, 1) // the power goes
				done()
				killed(raj)

				// The line is so bad that nothing is heard about the film.
				bad := func(method, p string) bool { return method == "GET" && path.Dir(p) == "/v1/new" }
				good := func(string, string) bool { return false }
				b.lose.Store(&bad)
				b.cut(false)
				raj = b.disk("raj", left)
				if x, err := one(ctx, raj, "/film.mov"); !bytes.Equal(x, saw) {
					t.Fatalf("after the power cut he reads something else (%v)", err)
				}
				if when == "after the first start" {
					changes(t, raj, "/film.mov", "mine!", 1_000_000)
					saw = with(saw, "mine!", 1_000_000)
				}
				time.Sleep(700 * time.Millisecond)
				switch second {
				case "the app crashes":
					x := leftOf(t, raj, left, 0)
					killed(raj)
					left = x
				case "the app is closed":
					raj.Close()
				default:
					raj.Close()
					power.Lock()
					power.cuts[left]++ // so this is another run of the computer
					power.Unlock()
				}
				raj = b.disk("raj", left)
				if x, err := one(ctx, raj, "/film.mov"); !bytes.Equal(x, saw) {
					t.Fatalf("after the second start he reads something else (%v)", err)
				}
				if when == "never, but a program has it open" {
					if h, err = raj.Open(ctx, "/film.mov", true, wire.Waiting); err != nil {
						t.Fatal(err)
					}
					d := raj.O.At("/film.mov")
					b.lose.Store(&good)
					until(t, "the box has said what it has", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return !d.check })
					x := make([]byte, len(film))
					n, err := h.ReadAt(ctx, x, 0)
					if x = x[:n]; !bytes.Equal(x, has()) && !bytes.Equal(x, saw) {
						t.Errorf("the program reads something that nobody has ever written (%v)", err)
					}
					h.Close()
					sent(t, raj)
					return
				}
				if when == "after the second start" {
					changes(t, raj, "/film.mov", "mine!", 1_000_000)
					saw = with(saw, "mine!", 1_000_000)
				}
				b.lose.Store(&good)
				sent(t, raj)
				b.same("film.mov", saw)
			})
		}
	}
}

// What the box has finished stays until something newer has taken its place. But
// when Raj deletes the film, renames it, or a program puts a new one in its
// place before that, it must not stay behind either.
func TestFormerGoes(t *testing.T) {
	for i := range 20 {
		early, crash := i/5%2 == 0, i/10 == 1
		does := []string{"deletes it", "deletes it in File Explorer", "renames it", "saves over it by renaming", "deletes it and saves it again"}[i%5]
		t.Run(fmt.Sprintf("he %s, the box has not heard of the new one yet %v, a crash after that %v", does, early, crash), func(t *testing.T) {
			t.Parallel()
			b, home := newBox(t, 400, time.Millisecond), t.TempDir()
			raj := b.disk("raj", home)
			powerMayGo(raj)
			names(t, raj, "/")
			film := noise(1, 3_000_000)
			save(t, raj, "/film.mov", film)
			sent(t, raj)
			wait := b.unheard()
			changes(t, raj, "/film.mov", "first", 10)
			wait()
			settled(t, raj, "/film.mov")
			left := leftOf(t, raj, home, 1) // the power goes
			killed(raj)

			// He changes it before the box can say that it has all of it. So it
			// starts over, and the new one does not get through yet.
			asked, answer := make(chan struct{}), make(chan struct{})
			var again sync.Once
			waits := func(p string) {
				if path.Dir(p) == "/v1/new" {
					again.Do(func() { close(asked); <-answer })
				}
			}
			b.after.Store(&waits)
			stops := func(method, p string) bool {
				if early {
					return method == "POST" && p == "/v1/new"
				}
				return method == "PUT" && strings.HasPrefix(p, "/v1/new/")
			}
			goes := func(string, string) bool { return false }
			b.lose.Store(&stops)
			b.cut(false)
			raj = b.disk("raj", left)
			<-asked
			changes(t, raj, "/film.mov", "second", 2_000_000)
			d := raj.O.At("/film.mov")
			close(answer)
			until(t, "it starts over", func() bool {
				d.mu.Lock()
				defer d.mu.Unlock()
				return len(d.former) > 0 && (d.known || early)
			})
			want, doc := map[string][]byte{}, noise(7, 40_000)
			ctx, cancel := context.WithTimeout(bg(t), 8*time.Second)
			defer cancel()
			var err error
			switch does {
			case "deletes it":
				err = raj.Remove(ctx, "/film.mov", wire.Waiting)
			case "deletes it in File Explorer":
				err = raj.Remove(ctx, "/film.mov", wire.Background)
			case "renames it":
				err = raj.Rename(ctx, "/film.mov", "/film2.mov", false, wire.Waiting)
				want["film2.mov"] = with(with(film, "first", 10), "second", 2_000_000)
			case "saves over it by renaming":
				save(t, raj, "/film.tmp", doc)
				err = raj.Rename(ctx, "/film.tmp", "/film.mov", true, wire.Waiting)
				want["film.mov"] = doc
			case "deletes it and saves it again":
				if err = raj.Remove(ctx, "/film.mov", wire.Waiting); err == nil {
					save(t, raj, "/film.mov", doc)
				}
				want["film.mov"] = doc
			}
			if err != nil {
				t.Fatal(err)
			}
			if crash {
				x := leftOf(t, raj, left, 0)
				b.cut(true)
				killed(raj)
				b.cut(false)
				b.lose.Store(&goes)
				raj = b.disk("raj", x)
			}
			b.lose.Store(&goes)
			sent(t, raj)
			time.Sleep(700 * time.Millisecond)
			b.has(want)
			rest, _ := os.ReadDir(filepath.Join(b.dir, ".piccolo", "arriving"))
			rest = slices.DeleteFunc(rest, func(e os.DirEntry) bool { return e.IsDir() })
			if len(rest) > 0 {
				t.Errorf("%d files of an upload stay on the box, such as %s", len(rest), rest[0].Name())
			}
		})
	}
}

// A program saves straight over a document, or copies one and sets its size
// first, and the app crashes in the middle of that. Nobody has finished it, and
// so the whole document stays, and there is no half copy.
func TestCrashWhileSaving(t *testing.T) {
	for _, after := range []time.Duration{100, 400, 1000} {
		for _, over := range []bool{true, false} {
			t.Run(fmt.Sprintf("over an older one %v, after %d ms", over, after), func(t *testing.T) {
				t.Parallel()
				b, ctx, home := newBox(t, 400, time.Millisecond), bg(t), t.TempDir()
				raj := b.disk("raj", home)
				names(t, raj, "/")
				whole, half := noise(1, 300_000), noise(2, 200_000)
				want := map[string][]byte{}
				var h *Handle
				var err error
				if over {
					save(t, raj, "/doc.aep", whole)
					sent(t, raj)
					want["doc.aep"] = whole
					if h, err = raj.Open(ctx, "/doc.aep", true, wire.Waiting); err == nil {
						err = h.Truncate(ctx, 0)
					}
				} else if h, err = raj.Create(ctx, "/doc.aep", wire.Waiting); err == nil {
					err = h.Truncate(ctx, 300_000)
				}
				if err != nil {
					t.Fatal(err)
				}
				for start, at := time.Now(), 0; time.Since(start) < after*time.Millisecond; at += 1000 {
					if at < len(half) {
						if _, err := h.WriteAt(ctx, half[at:at+1000], int64(at)); err != nil {
							t.Fatal(err)
						}
					}
					time.Sleep(after * time.Millisecond / 220)
				}
				left := leftOf(t, raj, home, 0)
				b.cut(true)
				killed(raj)
				b.cut(false)
				raj = b.disk("raj", left)
				sent(t, raj)
				time.Sleep(100 * time.Millisecond)
				b.has(want)
			})
		}
	}
}

// This computer's disk takes some seconds for whatever is written, also for the
// list of what programs have seen. Nobody waits that long for a renaming.
func TestRenameWhileNoting(t *testing.T) {
	b, ctx := newBox(t, 400, time.Millisecond), bg(t)
	raj := b.disk("raj", t.TempDir())
	names(t, raj, "/")
	save(t, raj, "/doc.tmp", noise(1, 20_000))
	save(t, raj, "/other.tmp", noise(2, 20_000))
	sent(t, raj)
	raj.O.memory.mu.Lock() // remember holds it while it writes
	time.AfterFunc(6*time.Second, raj.O.memory.mu.Unlock)
	start, other := time.Now(), make(chan time.Duration, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		raj.Rename(ctx, "/other.tmp", "/other.aep", true, wire.Waiting)
		other <- time.Since(start)
	}()
	if err := raj.Rename(ctx, "/doc.tmp", "/doc.aep", true, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	if o := <-other; took > 2*time.Second || o > 4*time.Second { // each of them waits for up to a second
		t.Errorf("one program's renaming took %v, and that of another one %v", took, o)
	}
}

// The line is away for some seconds while Raj saves. As soon as anything has got
// through again, his document goes to the box as well.
func TestSendsAfterABreak(t *testing.T) {
	b, home := newBox(t, 400, time.Millisecond), t.TempDir()
	raj := b.disk("raj", home)
	names(t, raj, "/")
	b.cut(true)
	doc := noise(1, 50_000)
	save(t, raj, "/doc.aep", doc)
	time.Sleep(4 * time.Second) // it has tried four times by now, and the next time would be in 2 to 3 seconds
	b.cut(false)
	back := time.Now()
	if _, err := raj.O.r.Hello(bg(t)); err != nil { // anything else
		t.Fatal(err)
	}
	sent(t, raj)
	if took := time.Since(back); took > 1500*time.Millisecond {
		t.Errorf("it is on the box %v after the line was there again", took)
	}
	b.same("doc.aep", doc)
}
