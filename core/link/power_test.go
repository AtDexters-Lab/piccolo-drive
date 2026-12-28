package link

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// power knows what a power cut takes away on each computer of a test.
var power struct {
	sync.Mutex
	cuts  map[string]int               // by a computer's folder: how often the power went there
	safe  map[string]map[string][]byte // by folder and file: what was in it when it was made safe last
	went  map[string][]went            // by folder: what was deleted since anything was made safe there
	busy  map[string]chan struct{}     // by folder: the computer's disk is done only after this
	goes  map[string]func()            // by folder: called before anything is deleted there
	opens map[string]func()            // by folder: called before a file of the cache is opened there
	slow  map[string]time.Duration     // by folder: how long it takes until anything is safe there
	waits map[string]int               // by folder: how many files are being made safe there right now
	index map[string][]byte            // by folder: the last list of what is in the cache that was made safe
}

type went struct {
	name     string
	was      []byte
	replaced bool // not deleted: something else took its place
}

func init() {
	power.cuts, power.safe, power.went, power.busy, power.goes, power.slow = map[string]int{}, map[string]map[string][]byte{}, map[string][]went{}, map[string]chan struct{}{}, map[string]func(){}, map[string]time.Duration{}
	power.waits, power.index, power.opens = map[string]int{}, map[string][]byte{}, map[string]func(){}
	really, reallyGoes, reallyOpens := flush, unlink, openFile
	openFile = func(name string, flag int, perm fs.FileMode) (*os.File, error) {
		power.Lock()
		f := power.opens[filepath.Dir(name)]
		power.Unlock()
		if f != nil {
			f()
		}
		return reallyOpens(name, flag, perm)
	}
	unlink = func(name string) error {
		dir := filepath.Dir(name)
		power.Lock()
		f := power.goes[dir]
		power.Unlock()
		if f != nil {
			f()
		}
		power.Lock()
		defer power.Unlock()
		if power.safe[dir] == nil {
			return reallyGoes(name)
		}
		b, _ := os.ReadFile(name)
		err := reallyGoes(name)
		if err == nil {
			power.went[dir] = append(power.went[dir], went{name, b, false})
		}
		return err
	}
	flush = func(name string) error {
		dir := filepath.Dir(name)
		if filepath.Base(name) == "index" { // what was deleted or replaced before does not come back
			err := really(name)
			power.Lock()
			power.went[filepath.Join(filepath.Dir(dir), "sending")] = nil
			power.Unlock()
			return err
		}
		waits := func(n int) {
			power.Lock()
			power.waits[dir] += n
			power.Unlock()
		}
		waits(1)
		defer waits(-1)
		power.Lock()
		at, busy, slow := power.safe[filepath.Dir(name)], power.busy[filepath.Dir(name)], power.slow[filepath.Dir(name)]
		power.Unlock()
		time.Sleep(slow)
		if busy != nil {
			<-busy
		}
		if at == nil {
			return really(name)
		}
		b, _ := os.ReadFile(name)
		err := really(name)
		if err == nil {
			power.Lock()
			at[name] = b
			power.went[filepath.Dir(name)] = nil
			power.Unlock()
		}
		return err
	}
	flushNote = func(f *os.File) error {
		power.Lock()
		slow := power.slow[filepath.Dir(f.Name())]
		power.Unlock()
		time.Sleep(slow)
		if name, ok := strings.CutSuffix(f.Name(), "index.new"); ok { // it takes the place of the older one now
			was, _ := os.ReadFile(name + "index")
			is, _ := os.ReadFile(f.Name())
			dir := filepath.Join(filepath.Dir(filepath.Clean(name)), "sending")
			power.Lock()
			if power.index[dir] = is; power.safe[dir] != nil {
				power.went[dir] = append(power.went[dir], went{name + "index", was, true})
			}
			power.Unlock()
		}
		return f.Sync()
	}
}

// runOf names the run of the computer that has this folder.
func runOf(home string) string {
	power.Lock()
	defer power.Unlock()
	return fmt.Sprint("run ", power.cuts[home])
}

// powerMayGo is called before powerCut, and before anything is written.
func powerMayGo(d *Disk) {
	power.Lock()
	defer power.Unlock()
	if power.safe[d.O.dir] == nil {
		power.safe[d.O.dir] = map[string][]byte{}
	}
}

// diskBusy keeps the computer's disk from making anything safe, until the
// function it returns is called.
func diskBusy(d *Disk) (done func()) {
	x := make(chan struct{})
	power.Lock()
	defer power.Unlock()
	power.busy[d.O.dir] = x
	return func() {
		power.Lock()
		delete(power.busy, d.O.dir)
		power.Unlock()
		close(x)
	}
}

// powerCut ends the app as a power cut does. r decides what is left of all
// that was not made safe.
func powerCut(d *Disk, home string, r *rand.Rand) {
	killed(d)
	power.Lock()
	defer power.Unlock()
	power.cuts[home]++
	index, _ := os.ReadFile(filepath.Join(d.C.dir, "index"))
	// What was deleted or replaced in the last moments can come back.
	back := power.went[d.O.dir]
	for _, x := range slices.Backward(back[r.IntN(len(back)+1):]) {
		if _, err := os.Stat(x.name); x.replaced && x.was == nil {
			os.Remove(x.name)
		} else if x.replaced || err != nil {
			os.WriteFile(x.name, x.was, 0o600)
		}
	}
	power.went[d.O.dir] = nil
	files, _ := filepath.Glob(filepath.Join(home, "*", "*", "*"))
	safe := map[string][]byte{} // whatever is there now has reached the disk
	for _, name := range files {
		switch is, _ := os.ReadFile(name); {
		case filepath.Base(name) == "index" && bytes.Equal(index, power.index[d.O.dir]): // it was made safe
		case filepath.Ext(name) == ".data" || filepath.Ext(name) == ".seg":
			safe[name] = torn(r, power.safe[d.O.dir][name], is)
			os.WriteFile(name, safe[name], 0o600)
		case filepath.Ext(name) == ".now" || filepath.Base(name) == "index" || filepath.Base(name) == "index.new":
			switch r.IntN(3) {
			case 0:
				os.Remove(name)
			case 1:
				os.Truncate(name, 0)
			}
		}
	}
	power.safe[d.O.dir] = safe
}

// torn is what a power cut leaves of a file: each page as it was when it was
// made safe, or something newer, or zeros where nothing was safe.
func torn(r *rand.Rand, was, is []byte) []byte {
	short, long := min(len(was), len(is)), max(len(was), len(is))
	size := []int{len(was), len(is), short + r.IntN(long-short+1)}[r.IntN(3)]
	out := make([]byte, size)
	for at := 0; at < size; at += 4096 {
		if from := [][]byte{was, is}[r.IntN(2)]; at < len(from) {
			copy(out[at:min(at+4096, size)], from[at:])
		}
	}
	return out
}

// made reports whether every byte of got was there at some time.
func made(got []byte, times [][]byte) bool {
	if !slices.ContainsFunc(times, func(x []byte) bool { return len(x) == len(got) }) {
		return false
	}
	for i, c := range got {
		if !slices.ContainsFunc(times, func(x []byte) bool { return i < len(x) && x[i] == c }) {
			return false
		}
	}
	return true
}

// Raj's program changes a file in all the ways there are, and at some moment
// the power goes. After that the file on the box has nothing in it that nobody
// wrote, and nothing older than what was made safe. Raj reads the same there.
func TestPowerCut(t *testing.T) {
	stillWait = 60 * time.Millisecond // so the box finishes it now and then while the program has it open
	t.Cleanup(func() { stillWait = 5 * time.Second })
	first, count := uint64(0), uint64(40)
	fmt.Sscanf(os.Getenv("CUTS"), "%d+%d", &first, &count)
	for seed := first; seed < first+count; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 7))
			b := newBox(t, []float64{4, 16, 100, 400}[r.IntN(4)], time.Millisecond)
			home, ctx := t.TempDir(), bg(t)
			raj := b.disk("raj", home)
			powerMayGo(raj)
			var log []string
			defer func() {
				if t.Failed() {
					t.Log(log)
				}
			}()
			note := func(f string, a ...any) { log = append(log, fmt.Sprintf(f, a...)) }
			tag := seed << 32
			some := func(most int) []byte { tag++; return noise(tag, 1+r.IntN(1<<r.IntN(most))) }
			var is []byte
			there := r.IntN(4) > 0
			if there {
				is = some(20)
				mia := b.disk("mia", t.TempDir())
				save(t, mia, "/film.mov", is)
				sent(t, mia)
				mia.Close()
				sees(t, raj, "/film.mov", len(is))
				note("a film of %d bytes", len(is))
			}
			var h *Handle
			open := func() {
				var err error
				if h, err = raj.Open(ctx, "/film.mov", true, wire.Waiting); Is(err, wire.NotFound) {
					h, err = raj.Create(ctx, "/film.mov", wire.Waiting)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			open()
			write := func(at int) {
				x := some(18)
				if _, err := h.WriteAt(ctx, x, int64(at)); err != nil {
					t.Fatal(err)
				}
				is = append(bytes.Clone(is), make([]byte, max(0, at+len(x)-len(is)))...)
				copy(is[at:], x)
				note("%d bytes at %d", len(x), at)
			}
			cut := func(size int) {
				if err := h.Truncate(ctx, int64(size)); err != nil {
					t.Fatal(err)
				}
				is = append(bytes.Clone(is[:min(size, len(is))]), make([]byte, max(0, size-len(is)))...)
				note("%d bytes long", size)
			}
			times := [][]byte{is} // since it was made safe
			all := [][]byte{is}
			again := !there // the program has begun again since then, and the older one may be there instead
			for range r.IntN(24) {
				switch r.IntN(12) {
				case 0, 1, 2, 3:
					write(r.IntN(len(is) + 1))
				case 4:
					write(len(is) + r.IntN(100_000))
				case 5:
					cut(r.IntN(len(is) + 1))
				case 6:
					cut(len(is) + r.IntN(100_000))
				case 7:
					cut(0)
					times, all, again = append(times, is), append(all, is), true
					write(0)
				case 8:
					if err := h.Sync(); err != nil {
						t.Fatal(err)
					}
					note("safe")
					times, again = nil, false
				case 9:
					h.Close()
					note("closed")
					time.Sleep(time.Duration(r.IntN(200)) * time.Millisecond)
					open()
				case 10:
					if x, err := one(ctx, raj, "/film.mov"); err != nil || !bytes.Equal(x, is) {
						t.Fatalf("Raj reads %d bytes (%v), and there are %d", len(x), err, len(is))
					}
				default:
					time.Sleep(time.Duration(r.IntN(300)) * time.Millisecond)
				}
				times, all = append(times, is), append(all, is)
				again = again || len(is) == 0
			}
			switch r.IntN(6) {
			case 0, 1:
				h.Close()
				note("closed")
				time.Sleep(time.Duration(r.IntN(200)) * time.Millisecond)
			case 2: // the box has all of it
				h.Close()
				sent(t, raj)
				note("closed and sent")
				times, all, again = [][]byte{is}, [][]byte{is}, false
			}
			powerCut(raj, home, r)
			raj = b.disk("raj", home)
			sent(t, raj)
			got, err := os.ReadFile(filepath.Join(b.dir, "film.mov"))
			switch {
			case err != nil:
				if !again {
					t.Fatalf("the film is gone: %v", err)
				}
				return
			case again && slices.ContainsFunc(all, func(x []byte) bool { return bytes.Equal(x, got) }):
			case !made(got, times):
				zeros := 0
				for i, c := range got {
					if c == 0 && !slices.ContainsFunc(times, func(x []byte) bool { return i < len(x) && x[i] == 0 }) {
						zeros++
					}
				}
				t.Fatalf("the film has %d bytes, and that is not what was there at any time; %d zeros nobody wrote", len(got), zeros)
			}
			sees(t, raj, "/film.mov", len(got))
			if x, err := one(ctx, raj, "/film.mov"); err != nil || !bytes.Equal(x, got) {
				t.Fatalf("Raj reads %d bytes (%v), and it is not what is on the box, %d bytes", len(x), err, len(got))
			}
		})
	}
}

// A program changes a few bytes of a film now and then, one of them again and
// again. After a power cut the film is as long as before, and complete.
func TestPowerCutInPlace(t *testing.T) {
	for _, further := range []bool{false, true} {
		for i := range uint64(4) {
			t.Run(fmt.Sprintf("something further back is safe %v/%d", further, i), func(t *testing.T) {
				t.Parallel()
				b := newBox(t, 400, time.Millisecond)
				home, r := t.TempDir(), rand.New(rand.NewPCG(i, 8))
				raj := b.disk("raj", home)
				powerMayGo(raj)
				film := noise(1, 3_000_000)
				save(t, raj, "/film.mov", film)
				sent(t, raj)
				x := starts(t, raj, "/film.mov")
				x.reads(film)
				write := func(word string, at int) {
					if err := x.writes(word, at); err != nil {
						t.Fatal(err)
					}
				}
				write("first", 10)
				if further {
					write("end", 2_900_000)
				}
				d := raj.O.At("/film.mov")
				until(t, "the box has the part, and all is safe here", func() bool {
					d.mu.Lock()
					defer d.mu.Unlock()
					return d.known && d.safe == d.edits && d.noted.IsZero() && !d.saving && d.perhaps.Within(0, partSize).Len() > 0
				})
				write("second", 2_500_000)
				write("third", 10)
				powerCut(raj, home, r)
				raj = b.disk("raj", home)
				sent(t, raj)
				got, _ := os.ReadFile(filepath.Join(b.dir, "film.mov"))
				if len(got) != len(film) {
					t.Fatalf("the film had %d bytes and has %d now", len(film), len(got))
				}
				for _, x := range []struct {
					word string
					at   int
				}{{"first", 10}, {"third", 10}, {"end", 2_900_000}, {"second", 2_500_000}} {
					if bytes.HasPrefix(got[x.at:], []byte(x.word)) {
						copy(got[x.at:], film[x.at:x.at+len(x.word)])
					}
				}
				if !bytes.Equal(got, film) {
					t.Fatal("the film has something in it that nobody wrote")
				}
			})
		}
	}
}

// A program has a film open and changes it in place. At the moment when the
// box has finished one change, the program makes another one safe. Then the
// power goes. That one is there afterwards.
func TestPowerCutWhileItArrives(t *testing.T) {
	stillWait = 100 * time.Millisecond
	defer func() { stillWait = 5 * time.Second }()
	for _, notes := range []string{"all notes are there", "only the safe ones"} {
		for i := range uint64(3) {
			t.Run(fmt.Sprint(notes, i), func(t *testing.T) {
				b := newBox(t, 400, time.Millisecond)
				home := t.TempDir()
				raj := b.disk("raj", home)
				powerMayGo(raj)
				film := noise(1, 3_000_000)
				save(t, raj, "/film.mov", film)
				sent(t, raj)
				x := starts(t, raj, "/film.mov")
				x.reads(film)
				finished, answer := make(chan struct{}), make(chan struct{})
				var once sync.Once
				hold := func(p string) {
					if filepath.Base(p) == "done" {
						once.Do(func() { close(finished); <-answer })
					}
				}
				b.after.Store(&hold)
				if err := x.writes("first", 10); err != nil {
					t.Fatal(err)
				}
				d := raj.O.At("/film.mov")
				d.mu.Lock()
				before := d.id
				d.mu.Unlock()
				<-finished
				if err := x.writes("second", 2_500_000); err != nil {
					t.Fatal(err)
				}
				if err := x.h.Sync(); err != nil {
					t.Fatal(err)
				}
				close(answer)
				until(t, "the box hears of the next one", func() bool {
					d.mu.Lock()
					defer d.mu.Unlock()
					return d.id != before && d.told
				})
				time.Sleep(time.Duration(i) * 3 * time.Millisecond)
				b.cut(true)
				killed(raj)
				power.Lock()
				power.cuts[home]++
				power.Unlock()
				if notes == "only the safe ones" {
					loose, _ := filepath.Glob(filepath.Join(raj.O.dir, "*.now"))
					for _, x := range loose {
						os.Remove(x)
					}
				}
				b.cut(false)
				raj = b.disk("raj", home)
				sent(t, raj)
				b.same("film.mov", with(with(film, "first", 10), "second", 2_500_000))
			})
		}
	}
}

// Raj saves a document. While his computer's disk makes it safe, the app writes
// a note about something else. When all is safe, the power goes.
func TestPowerCutAfterTwoNotes(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	home := t.TempDir()
	raj := b.disk("raj", home)
	names(t, raj, "/")
	powerMayGo(raj)
	done := diskBusy(raj)
	b.cut(true)
	v1 := noise(1, 20_000)
	save(t, raj, "/doc.aep", v1)
	d := raj.O.At("/doc.aep")
	is := func(ok func() bool) func() bool {
		return func() bool { d.mu.Lock(); defer d.mu.Unlock(); return ok() }
	}
	until(t, "the disk is asked to make it safe, and a note is written about sending it", is(func() bool { return d.next != nil && !d.noted.IsZero() && d.told }))
	done()
	until(t, "it is safe", is(func() bool { return d.safe == d.edits }))
	powerCut(raj, home, rand.New(rand.NewPCG(1, 9)))
	b.cut(false)
	raj = b.disk("raj", home)
	sent(t, raj)
	b.has(map[string][]byte{"doc.aep": v1})
}

// leftOf is a copy of what is in the folder of a computer at this moment, if
// the app crashes (0), if the power goes and only what was made safe is there
// (1), or if some of the rest has reached the disk as well.
func leftOf(t *testing.T, d *Disk, home string, how uint64) string {
	t.Helper()
	left, r := t.TempDir(), rand.New(rand.NewPCG(how, 11))
	power.Lock()
	defer power.Unlock()
	for i := 0; ; i++ {
		err := os.CopyFS(left, os.DirFS(home))
		if err == nil {
			break
		} else if i == 5 || !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		left = t.TempDir() // the app has just deleted one of them
	}
	power.cuts[left] = power.cuts[home]
	if how == 0 {
		return left
	}
	power.cuts[left]++
	names, _ := filepath.Glob(filepath.Join(left, "*", "sending", "*"))
	for _, name := range names {
		switch filepath.Ext(name) {
		case ".data":
			was := power.safe[d.O.dir][filepath.Join(d.O.dir, filepath.Base(name))]
			is, _ := os.ReadFile(name)
			if how == 1 {
				is = was
			}
			os.WriteFile(name, torn(r, was, is), 0o600)
		case ".now", "." + given, "." + lost:
			if how == 1 || r.IntN(2) == 0 {
				os.Remove(name)
			}
		}
	}
	return left
}

// Raj's program has a film open and changes it. Meanwhile the app crashes or
// the power goes. What the box has all of by then can be newer than what is
// left here, or older. The newest one stays, and there is no second one.
func TestNewestStays(t *testing.T) {
	stillWait = 2500 * time.Millisecond // the second change comes after the first one has been sent, and before the box finishes it
	t.Cleanup(func() { stillWait = 5 * time.Second })
	film := noise(1, 3_000_000)
	first, third := with(film, "first", 10), with(film, "third", 10)
	for _, newest := range []string{"on the box", "here", "on the box after a second try"} {
		for i := range uint64(6) {
			t.Run(fmt.Sprint(newest, i), func(t *testing.T) {
				t.Parallel()
				b := newBox(t, 400, time.Millisecond)
				home := t.TempDir()
				raj := b.disk("raj", home)
				powerMayGo(raj)
				save(t, raj, "/film.mov", film)
				sent(t, raj)
				finished := make(chan struct{})
				if newest == "here" { // and the answer is lost
					var once sync.Once
					cut := func(p string) {
						if filepath.Base(p) == "done" {
							once.Do(func() { b.cut(true); close(finished) })
						}
					}
					b.after.Store(&cut)
				}
				p := starts(t, raj, "/film.mov")
				p.reads(film)
				writes := func(word string, at int, safe bool) {
					t.Helper()
					err := p.writes(word, at)
					if err == nil && safe {
						err = p.h.Sync()
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				writes("first", 10, true)
				d := raj.O.At("/film.mov")
				is := func(f func() bool) func() bool {
					return func() bool { d.mu.Lock(); defer d.mu.Unlock(); return f() }
				}
				until(t, "the box has that part", is(func() bool { return len(d.sent) > 0 }))
				there, want, done := third, third, func() {}
				switch newest {
				case "on the box":
					done = diskBusy(raj)
					writes("third", 10, false)
				case "here":
					<-finished
					writes("third", 10, true)
					there = first
				default:
					b.cut(true)
					until(t, "it cannot be finished", is(func() bool { return d.check }))
					writes("second", 2_500_000, true)
					done = diskBusy(raj)
					writes("third", 10, false)
					there = with(third, "second", 2_500_000)
					want = there
					b.cut(false)
				}
				until(t, "the box has all of it", func() bool {
					got, _ := os.ReadFile(filepath.Join(b.dir, "film.mov"))
					return bytes.Equal(got, there)
				})
				was, _ := os.Stat(filepath.Join(b.dir, "film.mov"))
				left := leftOf(t, raj, home, i)
				b.cut(true)
				done()
				killed(raj)
				b.after.Store(nil)
				b.cut(false)
				raj = b.disk("raj", left)
				sent(t, raj)
				b.has(map[string][]byte{"film.mov": want})
				if is, _ := os.Stat(filepath.Join(b.dir, "film.mov")); newest != "here" && !is.ModTime().Equal(was.ModTime()) {
					t.Errorf("it was last changed at %v, and now that is %v", was.ModTime(), is.ModTime())
				}
			})
		}
	}
}

// Raj's program saves a document while the save before is still being sent. The
// power goes before the box hears that nobody wants that one any more. It must
// not stay there as a file that never becomes complete.
func TestPowerCutWhileReplacing(t *testing.T) {
	for i := range uint64(6) {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			b := newBox(t, 400, time.Millisecond)
			home := t.TempDir()
			raj, mia := b.disk("raj", home), b.disk("mia", t.TempDir())
			powerMayGo(raj)
			var last atomic.Bool
			lose := func(method, p string) bool {
				return method == "PUT" || method == "DELETE" || last.Load() && p == "/v1/new"
			}
			b.lose.Store(&lose)
			v1, v2 := noise(1, 30_000), noise(2, 20_000)
			save(t, raj, "/doc.aep", v1)
			d := raj.O.At("/doc.aep")
			until(t, "the box knows of it", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.known })
			last.Store(true)
			save(t, raj, "/doc.tmp", v2)
			if err := raj.Rename(bg(t), "/doc.tmp", "/doc.aep", true, wire.Waiting); err != nil {
				t.Fatal(err)
			}
			left := leftOf(t, raj, home, i)
			b.cut(true)
			killed(raj)
			b.lose.Store(nil)
			b.cut(false)
			raj = b.disk("raj", left)
			sent(t, raj)
			until(t, "nothing is on its way any more", func() bool {
				es, err := mia.ReadDir(bg(t), "/")
				return err == nil && !slices.ContainsFunc(es, func(e wire.Entry) bool { return e.Arriving })
			})
			until(t, "nothing is left of what was on its way", func() bool {
				x, _ := os.ReadDir(filepath.Join(b.dir, ".piccolo", "arriving"))
				return len(x) == 0
			})
			if got, err := one(bg(t), mia, "/doc.aep"); err == nil && !bytes.Equal(got, v1) && !bytes.Equal(got, v2) {
				t.Errorf("it has %d bytes that nobody wrote", len(got))
			}
			if n := names(t, mia, "/"); n != "" && n != "doc.aep" {
				t.Errorf("there are %s", n)
			}
		})
	}
}

// The same, and the box has the newer one. After the start a program opens the
// film before the box has said so. From then on it sees the newer one, and what
// it changes is a change of that.
func TestOpenBeforeTheAnswer(t *testing.T) {
	stillWait = 2500 * time.Millisecond
	t.Cleanup(func() { stillWait = 5 * time.Second })
	film := noise(1, 3_000_000)
	for _, writes := range []string{"", "fourth"} {
		for i := range uint64(4) {
			t.Run(fmt.Sprint("writes ", writes, i), func(t *testing.T) {
				t.Parallel()
				b := newBox(t, 400, time.Millisecond)
				home := t.TempDir()
				raj := b.disk("raj", home)
				powerMayGo(raj)
				save(t, raj, "/film.mov", film)
				sent(t, raj)
				p := starts(t, raj, "/film.mov")
				p.reads(film)
				p.writes("first", 10)
				if err := p.h.Sync(); err != nil {
					t.Fatal(err)
				}
				d := raj.O.At("/film.mov")
				until(t, "the box has that part", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return len(d.sent) > 0 })
				done := diskBusy(raj)
				p.writes("third", 10)
				want := with(film, "third", 10)
				until(t, "the box has all of it", func() bool {
					got, _ := os.ReadFile(filepath.Join(b.dir, "film.mov"))
					return bytes.Equal(got, want)
				})
				left := leftOf(t, raj, home, i)
				b.cut(true)
				done()
				killed(raj)
				b.cut(false)
				asked, answer := make(chan struct{}), make(chan struct{})
				var once sync.Once
				hold := func(p string) {
					if filepath.Base(filepath.Dir(p)) == "new" {
						once.Do(func() { close(asked); <-answer })
					}
				}
				b.after.Store(&hold)
				raj = b.disk("raj", left)
				<-asked
				p = starts(t, raj, "/film.mov")
				close(answer)
				if d = raj.O.At("/film.mov"); d != nil { // otherwise it was written down in time that the box has it
					until(t, "the answer is here", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return !d.check })
				}
				if writes != "" {
					p.writes(writes, 2_000_000)
					want = with(want, writes, 2_000_000)
				}
				got := make([]byte, len(film))
				if _, err := p.h.ReadAt(bg(t), got, 0); err != nil || !bytes.Equal(got, want) {
					t.Errorf("the program reads %q there (%v)", got[10:15], err)
				}
				p.h.Close()
				sent(t, raj)
				b.has(map[string][]byte{"film.mov": want})
				if got := readAll(t, raj, "/film.mov"); !bytes.Equal(got, want) {
					t.Errorf("later raj reads %q there", got[10:15])
				}
			})
		}
	}
}

// The same, but the program changes the file before the box has answered. Then
// what the program has seen counts, together with its change, and nothing of
// what the box has beyond that.
func TestChangeBeforeTheAnswer(t *testing.T) {
	stillWait = 2500 * time.Millisecond
	t.Cleanup(func() { stillWait = 5 * time.Second })
	film := noise(1, 3_000_000)
	for _, way := range []string{"writes", "writes more and cuts it off", "cuts it off", "makes it empty"} {
		for i := range uint64(3) {
			t.Run(fmt.Sprint(way, i), func(t *testing.T) {
				t.Parallel()
				b := newBox(t, 400, time.Millisecond)
				home := t.TempDir()
				raj := b.disk("raj", home)
				powerMayGo(raj)
				save(t, raj, "/film.mov", film)
				sent(t, raj)
				p := starts(t, raj, "/film.mov")
				p.writes("first", 10)
				if err := p.h.Sync(); err != nil {
					t.Fatal(err)
				}
				d := raj.O.At("/film.mov")
				until(t, "the box has that part", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return len(d.sent) > 0 })
				done := diskBusy(raj)
				p.writes("second", 2_500_000)
				p.writes("the end", len(film))
				newer := append(with(with(film, "first", 10), "second", 2_500_000), "the end"...)
				until(t, "the box has all of it", func() bool {
					got, _ := os.ReadFile(filepath.Join(b.dir, "film.mov"))
					return bytes.Equal(got, newer)
				})
				left := leftOf(t, raj, home, 1) // only what was made safe
				b.cut(true)
				done()
				killed(raj)
				b.cut(false)
				asked, answer := make(chan struct{}), make(chan struct{})
				var once sync.Once
				hold := func(p string) {
					if filepath.Base(filepath.Dir(p)) == "new" {
						once.Do(func() { close(asked); <-answer })
					}
				}
				b.after.Store(&hold)
				raj = b.disk("raj", left)
				<-asked
				p = starts(t, raj, "/film.mov")
				want := with(film, "first", 10)
				sees := func(when string) {
					got := make([]byte, len(newer)+10)
					n, err := p.h.ReadAt(bg(t), got, 0)
					if got = got[:n]; err != nil && err != io.EOF || !bytes.Equal(got, want) {
						t.Errorf("%s the program reads %d bytes there and not the %d it should (%v)", when, n, len(want), err)
					}
				}
				sees("before that")
				cut := func(size int) {
					if err := p.h.Truncate(bg(t), int64(size)); err != nil {
						t.Fatal(err)
					}
				}
				switch way {
				case "writes":
					p.writes("third", 1_200_000)
					want = with(want, "third", 1_200_000)
				case "writes more and cuts it off":
					p.writes("too much", len(film))
					cut(len(film))
				case "cuts it off":
					cut(1_000_000)
					want = want[:1_000_000]
				case "makes it empty":
					cut(0)
					p.writes("new", 0)
					want = []byte("new")
				}
				close(answer)
				d = raj.O.At("/film.mov")
				until(t, "the answer is here", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return !d.check })
				sees("after the answer")
				if i > 0 {
					p.writes("last", 0)
					want = with(append(bytes.Clone(want), "last"...)[:max(4, len(want))], "last", 0)
				}
				sees("later")
				p.h.Close()
				sent(t, raj)
				b.has(map[string][]byte{"film.mov": want})
				if got := readAll(t, raj, "/film.mov"); !bytes.Equal(got, want) {
					t.Errorf("later raj reads something else there, %d bytes instead of %d", len(got), len(want))
				}
			})
		}
	}
}

// Raj's program changes a film at two places. A moment later, or as soon as
// the program has closed it, the app crashes, and starts again. Both changes
// are there.
func TestCrashWhileChanging(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprint("closed ", closed), func(t *testing.T) {
			b := newBox(t, 400, time.Millisecond)
			home := t.TempDir()
			raj := b.disk("raj", home)
			film := noise(1, 3_000_000)
			save(t, raj, "/film.mov", film)
			sent(t, raj)
			x := starts(t, raj, "/film.mov")
			x.reads(film)
			for at, word := range map[int]string{10: "first", 2_500_000: "second"} {
				if err := x.writes(word, at); err != nil {
					t.Fatal(err)
				}
				film = with(film, word, at)
			}
			d := raj.O.At("/film.mov")
			if closed {
				x.h.Close()
			} else {
				until(t, "it is noted", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.jotted == d.edits })
			}
			left := leftOf(t, raj, home, 0)
			b.cut(true)
			killed(raj)
			b.cut(false)
			raj = b.disk("raj", left)
			sent(t, raj)
			b.has(map[string][]byte{"film.mov": film})
		})
	}
}

// Raj's program makes a film empty, to write it anew. The app crashes in the
// middle of that. Then the film is empty, or as it was before.
func TestCrashWhileCutting(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	home := t.TempDir()
	raj := b.disk("raj", home)
	film := noise(1, 3_000_000)
	save(t, raj, "/film.mov", film)
	sent(t, raj)
	x := starts(t, raj, "/film.mov")
	x.reads(film)
	b.cut(true)
	if err := x.writes("first", 1000); err != nil {
		t.Fatal(err)
	}
	if err := x.h.Sync(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	left := ""
	power.Lock()
	power.goes[raj.O.dir] = func() { // the next note is there, and so the last one goes
		once.Do(func() { left = leftOf(t, raj, home, 0) })
	}
	power.Unlock()
	if err := x.h.Truncate(bg(t), 0); err != nil {
		t.Fatal(err)
	}
	killed(raj)
	if left == "" {
		t.Fatal("nothing was noted")
	}
	b.cut(false)
	raj = b.disk("raj", left)
	sent(t, raj)
	got, _ := os.ReadFile(filepath.Join(b.dir, "film.mov"))
	if len(got) != 0 && !bytes.Equal(got, film) && !bytes.Equal(got, with(film, "first", 1000)) {
		t.Errorf("the film has %d bytes now, and it begins with %q", len(got), got[:min(len(got), 12)])
	}
}

// A program here changes a film in place, and as soon as the box has that part
// the power goes. The part was not safe here yet, so after that only the box
// knows of it. What Raj sees then is what everybody gets, also when the film
// becomes longer later.
func TestBoxKnowsMore(t *testing.T) {
	for _, before := range []bool{true, false} {
		for _, way := range []string{"in the middle", "at the end, and later it writes further back", "at the end, and later it makes it longer"} {
			t.Run(fmt.Sprintf("%s, a film the box has had before %v", way, before), func(t *testing.T) {
				t.Parallel()
				b := newBox(t, 400, time.Millisecond)
				home := t.TempDir()
				raj := b.disk("raj", home)
				powerMayGo(raj)
				names(t, raj, "/")
				film := append(noise(1, 1_000_000), append(make([]byte, 500_000), noise(2, 500_000)...)...)
				var h *Handle
				var err error
				write := func(data []byte, at int) {
					t.Helper()
					if _, err := h.WriteAt(bg(t), data, int64(at)); err != nil {
						t.Fatal(err)
					}
				}
				if before {
					save(t, raj, "/film.mov", film)
					sent(t, raj)
					if h, err = raj.Open(bg(t), "/film.mov", true, wire.Waiting); err != nil {
						t.Fatal(err)
					}
				} else {
					if h, err = raj.Create(bg(t), "/film.mov", wire.Waiting); err != nil {
						t.Fatal(err)
					}
					write(film[:1_000_000], 0)
					write(film[1_500_000:], 1_500_000)
				}
				write([]byte("first"), 10)
				if err := h.Sync(); err != nil {
					t.Fatal(err)
				}
				d := raj.O.At("/film.mov")
				has := func(at int64) func() bool {
					return func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.known && d.sent.From(at) > 0 }
				}
				until(t, "the box has that", has(10))
				done := diskBusy(raj)
				at := 1_200_000
				if way != "in the middle" {
					at = len(film) + 100_000
				}
				write([]byte("second"), at)
				until(t, "the box has that as well", has(int64(at)))
				left := leftOf(t, raj, home, 1) // only what was made safe
				b.cut(true)
				done()
				killed(raj)
				b.cut(false)

				asked, answer := make(chan struct{}), make(chan struct{})
				var once sync.Once
				hold := func(p string) {
					if filepath.Base(filepath.Dir(p)) == "new" {
						once.Do(func() { close(asked); <-answer })
					}
				}
				b.after.Store(&hold)
				raj = b.disk("raj", left)
				<-asked
				if h, err = raj.Open(bg(t), "/film.mov", true, wire.Waiting); err != nil {
					t.Fatal(err)
				}
				want := with(film, "first", 10)
				sees := func(when string) {
					t.Helper()
					got := make([]byte, 4_000_000)
					n, err := h.ReadAt(bg(t), got, 0)
					if got = got[:n]; err != nil && err != io.EOF || !bytes.Equal(got, want) {
						t.Errorf("%s the program reads %d bytes and not the %d it should (%v)", when, n, len(want), err)
					}
				}
				sees("at the start")
				close(answer)
				d = raj.O.At("/film.mov")
				until(t, "the box has answered", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.landed || !d.check })
				switch way {
				case "at the end, and later it writes further back":
					write([]byte("third"), 2_500_000)
					want = append(append(want, make([]byte, 500_000)...), "third"...)
				case "at the end, and later it makes it longer":
					if err := h.Truncate(bg(t), 2_500_000); err != nil {
						t.Fatal(err)
					}
					want = append(want, make([]byte, 500_000)...)
				}
				sees("later")
				h.Close()
				sent(t, raj)
				b.same("film.mov", want)
				if got := readAll(t, raj, "/film.mov"); !bytes.Equal(got, want) {
					t.Errorf("Raj reads %d bytes that differ from the %d he should", len(got), len(want))
				}
			})
		}
	}
}

// The power goes while the box has a part of a film that was not safe here yet,
// so after that the film is empty. Raj's program writes further back, or makes
// it longer. While that is being noted, the box tells what it has. That part
// must not come back: the program has seen nothing there.
func TestGrowsWhileTheBoxAnswers(t *testing.T) {
	for _, way := range []string{"it writes further back", "it makes the film longer"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			b := newBox(t, 400, time.Millisecond)
			home := t.TempDir()
			raj := b.disk("raj", home)
			powerMayGo(raj)
			names(t, raj, "/")
			h, err := raj.Create(bg(t), "/film.mov", wire.Waiting)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.Sync(); err != nil {
				t.Fatal(err)
			}
			done := diskBusy(raj)
			if _, err := h.WriteAt(bg(t), noise(1, 600_000), 0); err != nil {
				t.Fatal(err)
			}
			d := raj.O.At("/film.mov")
			until(t, "the box has that", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.known && d.sent.From(0) > 0 })
			left := leftOf(t, raj, home, 1) // only what was made safe
			b.cut(true)
			done()
			killed(raj)
			b.cut(false)

			asked, answer := make(chan struct{}), make(chan struct{})
			var once sync.Once
			hold := func(p string) {
				if filepath.Base(filepath.Dir(p)) == "new" {
					once.Do(func() { close(asked); <-answer })
				}
			}
			b.after.Store(&hold)
			raj = b.disk("raj", left)
			<-asked
			if h, err = raj.Open(bg(t), "/film.mov", true, wire.Waiting); err != nil {
				t.Fatal(err)
			}
			d = raj.O.At("/film.mov")
			if d.Entry().Size != 0 {
				t.Fatalf("the film has %d bytes after the power cut", d.Entry().Size)
			}
			slow := func(d time.Duration) {
				power.Lock()
				defer power.Unlock()
				power.slow[raj.O.dir] = d
			}
			slow(500 * time.Millisecond) // a note takes that long
			written, want := make(chan error, 1), make([]byte, 400_000)
			go func() {
				if way == "it makes the film longer" {
					written <- h.Truncate(bg(t), 400_000)
					return
				}
				_, err := h.WriteAt(bg(t), []byte("second"), 400_000)
				written <- err
			}()
			if way == "it writes further back" {
				want = append(want, "second"...)
			}
			until(t, "the program writes", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.writing })
			close(answer)
			until(t, "the box has answered", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return !d.check })
			slow(0)
			if err := <-written; err != nil {
				t.Fatal(err)
			}
			h.Close()
			sent(t, raj)
			b.same("film.mov", want)
		})
	}
}

// Raj's computer is busy with something else, and it takes seconds until
// anything is safe on its disk. While a program renames something, the driver
// lets nobody open anything, so that must not wait for the disk for long.
func TestRenameOnASlowDisk(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	raj := b.disk("raj", t.TempDir())
	names(t, raj, "/")
	slow := func(d time.Duration) {
		power.Lock()
		defer power.Unlock()
		power.slow[raj.O.dir] = d
	}
	v := noise(1, 300_000)
	save(t, raj, "/doc.tmp", v)
	slow(5 * time.Second)
	start := time.Now()
	if err := raj.Rename(bg(t), "/doc.tmp", "/doc.aep", true, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 2500*time.Millisecond {
		t.Errorf("renaming took %v", took)
	}
	slow(0)
	sent(t, raj)
	b.has(map[string][]byte{"doc.aep": v})
}

// Raj's program saves a project the usual way: into a file beside it, which it
// then puts in the place of the older one. As soon as the program is told that
// this is done, the power can go: the new project is there.
func TestSavedIsSaved(t *testing.T) {
	for _, line := range []bool{true, false} {
		for _, before := range []string{"nothing", "an older one", "one that is on its way"} {
			t.Run(fmt.Sprintf("%s before, a line %v", before, line), func(t *testing.T) {
				t.Parallel()
				b := newBox(t, 4, time.Millisecond)
				home := t.TempDir()
				raj := b.disk("raj", home)
				powerMayGo(raj)
				names(t, raj, "/")
				switch before {
				case "an older one":
					save(t, raj, "/doc.aep", noise(1, 1000))
					sent(t, raj)
				case "one that is on its way":
					save(t, raj, "/doc.aep", noise(1, 3_000_000))
					x := raj.O.At("/doc.aep")
					until(t, "the box knows of it", func() bool { x.mu.Lock(); defer x.mu.Unlock(); return x.known })
				}
				v := noise(2, 300_000)
				save(t, raj, "/doc.tmp", v)
				if !line {
					b.cut(true)
				}
				if err := raj.Rename(bg(t), "/doc.tmp", "/doc.aep", true, wire.Waiting); err != nil {
					t.Fatal(err)
				}
				left := leftOf(t, raj, home, 1)
				b.cut(true)
				killed(raj)
				b.cut(false)
				raj = b.disk("raj", left)
				sent(t, raj)
				until(t, "nothing is on its way any more", func() bool {
					es, err := raj.ReadDir(bg(t), "/")
					return err == nil && !slices.ContainsFunc(es, func(e wire.Entry) bool { return e.Arriving })
				})
				b.has(map[string][]byte{"doc.aep": v})
			})
		}
	}
}

// Raj's program saves a big project the usual way: into a file beside it, which
// it then puts in the place of the older one. That takes a while, so by then a
// part of it is safe on his computer's disk, and the disk is still busy with
// the rest when the power goes. That part does not replace the older project.
func TestPowerCutDuringABigSave(t *testing.T) {
	b := newBox(t, 8, time.Millisecond)
	home := t.TempDir()
	raj := b.disk("raj", home)
	powerMayGo(raj)
	v1, v2 := noise(1, 500_000), noise(2, 4_000_000)
	save(t, raj, "/doc.aep", v1)
	sent(t, raj)
	h, err := raj.Create(bg(t), "/doc.tmp", wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt(bg(t), v2[:2_000_000], 0); err != nil {
		t.Fatal(err)
	}
	if err := raj.O.At("/doc.tmp").note(flushed); err != nil { // as the app does every few seconds
		t.Fatal(err)
	}
	done := diskBusy(raj)
	if _, err := h.WriteAt(bg(t), v2[2_000_000:], 2_000_000); err != nil {
		t.Fatal(err)
	}
	h.Close()
	ctx, stop := context.WithCancel(bg(t))
	renamed := make(chan error, 1)
	go func() { renamed <- raj.Rename(ctx, "/doc.tmp", "/doc.aep", true, wire.Waiting) }()
	time.Sleep(700 * time.Millisecond)
	left := leftOf(t, raj, home, 1)
	b.cut(true)
	stop()
	done()
	killed(raj)
	<-renamed
	b.cut(false)
	raj = b.disk("raj", left)
	sent(t, raj)
	if got := readAll(t, raj, "/doc.aep"); !bytes.Equal(got, v1) && !bytes.Equal(got, v2) {
		t.Errorf("the project has %d bytes now; the older one had %d and the new one %d", len(got), len(v1), len(v2))
	}
}

// Raj saves a document without a line. The app crashes before his computer's
// disk has made it safe, and starts again. Then either the line comes back, the
// box gets the document, and the power goes: he must not read what is left of
// it here. Or he restarts his computer in good order: then nothing is lost.
func TestPowerCutAfterACrash(t *testing.T) {
	for i := range uint64(6) {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			b := newBox(t, 400, time.Millisecond)
			crashed, home := t.TempDir(), t.TempDir()
			raj := b.disk("raj", crashed)
			names(t, raj, "/")
			powerMayGo(raj)
			done := diskBusy(raj)
			b.cut(true)
			v1 := noise(1, 20_000)
			save(t, raj, "/doc.aep", v1)
			d := raj.O.At("/doc.aep")
			until(t, "it is noted", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.told && !d.noted.IsZero() })
			if err := os.CopyFS(home, os.DirFS(crashed)); err != nil { // what is there when it crashes
				t.Fatal(err)
			}
			done()
			killed(raj)
			b.cut(false)
			raj = b.disk("raj", home)
			powerMayGo(raj)
			if i%2 == 0 {
				sent(t, raj)
				powerCut(raj, home, rand.New(rand.NewPCG(i, 10)))
			} else {
				raj.Close()
				power.Lock()
				power.cuts[home]++
				power.Unlock()
			}
			raj = b.disk("raj", home)
			sent(t, raj)
			if got := readAll(t, raj, "/doc.aep"); !bytes.Equal(got, v1) {
				t.Errorf("raj reads %d bytes that nobody wrote", len(got))
			}
			b.has(map[string][]byte{"doc.aep": v1})
		})
	}
}

// A program goes on with a file that the box has all of by now, and the app is
// killed before it has noted that. The box never hears of the last change, so
// Raj's own computer must not show it either.
func TestKilledWhileGoingOn(t *testing.T) {
	stillWait = 100 * time.Millisecond
	defer func() { stillWait = 5 * time.Second }()
	b := newBox(t, 400, time.Millisecond)
	first, home := t.TempDir(), t.TempDir()
	raj := b.disk("raj", first)
	ctx := bg(t)
	save(t, raj, "/scene.mov", noise(1, 100<<10))
	sent(t, raj)
	h, err := raj.Open(ctx, "/scene.mov", true, wire.Waiting)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Truncate(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt(ctx, noise(2, 90<<10), 0); err != nil {
		t.Fatal(err)
	}
	d := raj.O.At("/scene.mov")
	until(t, "the box has all of it", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.idle })
	if _, err := h.WriteAt(ctx, []byte("new"), 1000); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(home, os.DirFS(first)); err != nil { // what is there when it is killed
		t.Fatal(err)
	}
	b.cut(true)
	killed(raj)
	b.cut(false)
	raj = b.disk("raj", home)
	sent(t, raj)
	got := readAll(t, raj, "/scene.mov")
	if is, err := os.ReadFile(filepath.Join(b.dir, "scene.mov")); err != nil || !bytes.Equal(got, is) {
		t.Errorf("Raj reads something else than the others: %q and %q, %v", got[1000:1003], is[1000:1003], err)
	}
}

// Raj saves a document, and a moment later the box has it. Then the power goes,
// before his computer has written down that the file need not be sent any more,
// and before anything of it was safe there. The document stays on the box.
func TestPowerCutAfterSaving(t *testing.T) {
	for i := range uint64(12) {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			b := newBox(t, 400, time.Millisecond)
			home := t.TempDir()
			raj := b.disk("raj", home)
			powerMayGo(raj)
			names(t, raj, "/")
			v1 := noise(1, 20_000)
			save(t, raj, "/doc.aep", v1)
			sent(t, raj)
			b.has(map[string][]byte{"doc.aep": v1})
			powerCut(raj, home, rand.New(rand.NewPCG(i, 9)))
			raj = b.disk("raj", home)
			sent(t, raj)
			time.Sleep(200 * time.Millisecond)
			b.has(map[string][]byte{"doc.aep": v1})
			if got := readAll(t, raj, "/doc.aep"); !bytes.Equal(got, v1) {
				t.Errorf("Raj reads %d bytes", len(got))
			}
		})
	}
}

// Windows does not cut a file while a virus scanner looks at it. The size the
// program chose stays, also when the app is started again.
func TestCutRefused(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	home := t.TempDir()
	raj := b.disk("raj", home)
	names(t, raj, "/")
	b.cut(true)
	save(t, raj, "/list.txt", noise(1, 50_000))
	d := raj.O.At("/list.txt")
	x := starts(t, raj, "/list.txt")
	d.resize(20_000)
	d.mu.Lock()
	d.stale = true
	d.mu.Unlock()
	x.h.Close()
	if err := d.note(quick); err != nil {
		t.Fatal(err)
	}
	killed(raj)
	b.cut(false)
	raj = b.disk("raj", home)
	sent(t, raj)
	b.same("list.txt", noise(1, 50_000)[:20_000])
}

// Raj's program has read a file. His app starts again, as for an update, and
// the program goes on. Meanwhile Mia has saved the same file. Nothing of
// either is lost. After a restart of the computer that program is not there
// any more, and whoever saves then has seen the file as it is.
func TestAppStartsAgain(t *testing.T) {
	put := func(d *Disk, data []byte) error { // as most programs save
		ctx := bg(t)
		if err := trySave(ctx, d, "/doc.tmp", data); err != nil {
			return err
		}
		return d.Rename(ctx, "/doc.tmp", "/doc.aep", true, wire.Waiting)
	}
	over := func(d *Disk, data []byte) error { return trySave(bg(t), d, "/doc.aep", data) }
	for _, x := range []struct {
		how   string
		saves func(d *Disk, data []byte) error
	}{{"by renaming", put}, {"in place", over}} {
		for _, first := range []bool{false, true} { // his was put aside once already
			for _, reboot := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/put aside before %v/new run %v", x.how, first, reboot), func(t *testing.T) {
					b := newBox(t, 400, time.Millisecond)
					home := t.TempDir()
					raj, mia := b.disk("raj", home), b.disk("mia", t.TempDir())
					v1, v2, v3, v4 := noise(1, 50_000), noise(2, 60_000), noise(3, 70_000), noise(4, 80_000)
					save(t, raj, "/doc.aep", v1)
					sent(t, raj)
					sees(t, mia, "/doc.aep", len(v1))
					readAll(t, mia, "/doc.aep")
					readAll(t, raj, "/doc.aep")
					again := func() {
						raj.Close()
						if reboot {
							power.Lock()
							power.cuts[home]++
							power.Unlock()
						}
					}
					if !first {
						again()
					}
					if err := put(mia, v2); err != nil {
						t.Fatal(err)
					}
					sent(t, mia)
					want := map[string][]byte{"doc.aep": v2, "doc (raj).aep": v3}
					if first {
						sees(t, raj, "/doc.aep", len(v2))
						if err := x.saves(raj, v4); err != nil {
							t.Fatal(err)
						}
						sent(t, raj)
						b.has(map[string][]byte{"doc.aep": v2, "doc (raj).aep": v4})
						again()
						if reboot {
							want = map[string][]byte{"doc.aep": v3, "doc (raj).aep": v4}
						}
					} else if reboot {
						want = map[string][]byte{"doc.aep": v3}
					}
					raj = b.disk("raj", home)
					sees(t, raj, "/doc.aep", len(v2))
					if err := x.saves(raj, v3); err != nil {
						t.Fatal(err)
					}
					sent(t, raj, mia)
					b.has(want)
				})
			}
		}
	}
}

// Raj and Mia have both saved the same project, and Mia was first. So his has to
// be put aside. In the middle of that his app crashes, just before it has
// written down what it is doing. His project is still there after that.
func TestCrashWhilePuttingAside(t *testing.T) {
	b := newBox(t, 4, time.Millisecond)
	home := t.TempDir()
	raj, mia := b.disk("raj", home), b.disk("mia", t.TempDir())
	v0, v1, v2 := noise(1, 1000), noise(2, 400_000), noise(3, 2000)
	save(t, raj, "/doc.aep", v0)
	sent(t, raj)
	sees(t, mia, "/doc.aep", len(v0))
	for _, d := range []*Disk{raj, mia} {
		if got := readAll(t, d, "/doc.aep"); !bytes.Equal(got, v0) {
			t.Fatal("they do not see the same")
		}
	}
	again := func(d *Disk, data []byte) {
		save(t, d, "/doc.tmp", data)
		if err := d.Rename(bg(t), "/doc.tmp", "/doc.aep", true, wire.Waiting); err != nil {
			t.Fatal(err)
		}
	}
	again(raj, v1)
	d := raj.O.At("/doc.aep")
	until(t, "the box knows of his", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.known && d.safe == d.edits })
	d.mu.Lock()
	id := d.id
	d.mu.Unlock()
	lose := func(method, p string) bool { return method == "DELETE" } // the line is bad as well
	b.lose.Store(&lose)
	left, crash := "", make(chan struct{})
	power.Lock()
	power.goes[raj.O.dir] = func() {
		d.mu.Lock()
		now := d.id
		d.mu.Unlock()
		if left != "" || now == id {
			return
		}
		b.cut(true)
		defer close(crash)
		left = leftOf(t, raj, home, 0) // it has just been written down, so without that:
		notes, _ := filepath.Glob(filepath.Join(left, "*", "sending", d.file+".*.*"))
		for _, x := range notes {
			if is, _ := os.ReadFile(x); !bytes.Contains(is, []byte(`"id":"`+id+`"`)) {
				os.Remove(x)
			}
		}
	}
	power.Unlock()
	again(mia, v2)
	select {
	case <-crash:
	case <-time.After(20 * time.Second):
		t.Fatal("nothing was put aside")
	}
	killed(raj)
	b.lose.Store(nil)
	b.cut(false)
	sent(t, mia)
	raj = b.disk("raj", left)
	sent(t, raj)
	if got := readAll(t, raj, "/doc.aep"); !bytes.Equal(got, v2) {
		t.Errorf("doc.aep is not the one Mia has saved, but has %d bytes", len(got))
	}
	if got, err := one(bg(t), raj, "/doc (raj).aep"); err != nil || !bytes.Equal(got, v1) {
		t.Errorf("his own project has %d bytes (%v); there are %s", len(got), err, names(t, raj, "/"))
	}
}

// Raj's app starts, and what it was still sending has to be put aside at once.
// He is told, even if his window was not there yet.
func TestToldAtTheStart(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	home := t.TempDir()
	raj, mia := b.disk("raj", home), b.disk("mia", t.TempDir())
	names(t, raj, "/")
	b.cut(true)
	save(t, raj, "/doc.aep", noise(1, 1000))
	raj.Close()
	b.cut(false)
	save(t, mia, "/doc.aep", noise(2, 2000))
	sent(t, mia)
	raj = b.disk("raj", home)
	sent(t, raj)
	told := make(chan Event, 10)
	raj.O.Watch(func(e Event) { told <- e })
	select {
	case e := <-told:
		if e.Kind != Aside || e.To != "/doc (raj).aep" {
			t.Errorf("he is told %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Error("he is told nothing")
	}
}

// Both change the same file, and the box has had to throw away the version
// that Raj's change belongs to. His computer has all of it, so there is one
// copy, and he hears of it once.
func TestVersionThrownAway(t *testing.T) {
	b := newBox(t, 200, time.Millisecond)
	raj, mia := b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())
	ctx := bg(t)
	v1, v2 := noise(1, 3_000_000), noise(2, 60_000)
	save(t, mia, "/doc.aep", v1)
	sent(t, mia)
	sees(t, raj, "/doc.aep", len(v1))
	readAll(t, raj, "/doc.aep")
	var mu sync.Mutex
	var told []string
	raj.O.Watch(func(e Event) {
		mu.Lock()
		defer mu.Unlock()
		told = append(told, fmt.Sprint(e.Kind == Aside, e.Path, e.To))
	})
	x := starts(t, raj, "/doc.aep")
	x.reads(v1)
	if err := trySave(ctx, mia, "/doc.tmp", v2); err != nil {
		t.Fatal(err)
	}
	if err := mia.Rename(ctx, "/doc.tmp", "/doc.aep", true, wire.Waiting); err != nil {
		t.Fatal(err)
	}
	sent(t, mia)
	os.RemoveAll(filepath.Join(b.dir, ".piccolo", "older"))
	if err := x.writes("his", 100); err != nil {
		t.Fatal(err)
	}
	x.h.Close()
	sent(t, raj)
	b.has(map[string][]byte{"doc.aep": v2, "doc (raj).aep": with(v1, "his", 100)})
	mu.Lock()
	defer mu.Unlock()
	if want := fmt.Sprint(true, "/doc.aep", "/doc (raj).aep"); len(told) != 1 || told[0] != want {
		t.Errorf("he is told %q", told)
	}
}
