package link

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/url"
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

// A file in the test says itself what it is: which save it came from, and which
// small changes were made to it since.
const (
	paperMagic = "PICCOLO1"
	paperHead  = 32 + 8*mostEdits
	mostEdits  = 24
)

func paper(tag uint64, size int) []byte {
	b := make([]byte, paperHead, paperHead+size)
	copy(b, paperMagic)
	binary.LittleEndian.PutUint64(b[8:], tag)
	binary.LittleEndian.PutUint64(b[16:], uint64(size))
	return append(b, noise(tag, size)...)
}

// tagsOf returns the save and the changes a file holds, or false if it is not
// exactly what somebody made.
func tagsOf(b []byte) ([]uint64, bool) {
	if len(b) < paperHead || string(b[:8]) != paperMagic {
		return nil, false
	}
	tag, size, n := binary.LittleEndian.Uint64(b[8:]), int(binary.LittleEndian.Uint64(b[16:])), int(binary.LittleEndian.Uint64(b[24:]))
	if n > mostEdits || len(b) != paperHead+size || !bytes.Equal(b[paperHead:], noise(tag, size)) {
		return nil, false
	}
	return headOf(b), true
}

// headOf reads the save and the changes from the beginning of a file.
func headOf(b []byte) []uint64 {
	out := []uint64{binary.LittleEndian.Uint64(b[8:])}
	for i := range min(mostEdits, binary.LittleEndian.Uint64(b[24:])) {
		out = append(out, binary.LittleEndian.Uint64(b[32+8*i:]))
	}
	return out
}

// noted writes down a change to a file that has these so far.
func noted(ctx context.Context, h *Handle, has []uint64, x uint64) error {
	n := uint64(len(has) - 1)
	_, err := h.WriteAt(ctx, binary.LittleEndian.AppendUint64(nil, x), int64(32+8*n))
	if err == nil {
		_, err = h.WriteAt(ctx, binary.LittleEndian.AppendUint64(nil, n+1), 24)
	}
	return err
}

// one reads a file from start to end in one version.
func one(ctx context.Context, d *Disk, p string) ([]byte, error) {
	for try := 0; ; try++ {
		h, err := d.Open(ctx, p, false, wire.Waiting)
		if err != nil {
			return nil, err
		}
		ver := func() string {
			if x, r := h.where(); x == nil && r != nil {
				return r.File().Ver
			}
			return "here"
		}
		before := ver()
		var out []byte
		buf := make([]byte, 100_000)
		for {
			n, e := h.ReadAt(ctx, buf, int64(len(out)))
			out = append(out, buf[:n]...)
			if e != nil || n < len(buf) {
				err = e
				break
			}
		}
		after := ver()
		h.Close()
		if before != after && try < 20 {
			continue // it was replaced while we were reading
		}
		if err == io.EOF {
			err = nil
		}
		return out, err
	}
}

// window is an open window of File Explorer. It looks at the folders once, and
// after that it only knows what it is told.
type window struct {
	d     *Disk
	turn  sync.Mutex // as in Windows, news wait until a rename is over and told
	mu    sync.Mutex
	shows map[string]bool
	news  chan []string // "+/1/a" came, "-/1/a" went
	over  bool          // guarded by turn
	log   func(string)
}

// close closes it, or a test with many starts of the app would keep all of them.
func (w *window) close() {
	w.turn.Lock()
	defer w.turn.Unlock()
	w.over = true
	close(w.news)
}

func openWindow(d *Disk, slow func() time.Duration, log func(string)) *window {
	w := &window{d: d, shows: map[string]bool{}, news: make(chan []string, 3000), log: log}
	var tell teller
	tell.watch(d.Now, func(news []News) {
		var all []string
		for _, n := range news {
			if !n.Dir && n.What != Differs {
				all = append(all, [...]string{"+", "-"}[n.What]+n.Path)
			}
		}
		w.turn.Lock()
		defer w.turn.Unlock()
		if !w.over {
			w.news <- all
		}
	})
	d.T.Watch(tell.look)
	for _, dir := range []string{"/", "/1", "/2"} {
		es, _ := d.ReadDir(context.Background(), dir)
		for _, e := range es {
			if !e.Dir {
				w.shows[path.Join(dir, e.Name)] = true
			}
		}
	}
	go func() {
		for all := range w.news {
			time.Sleep(slow())
			for _, x := range all {
				_, err := d.Stat(context.Background(), x[1:])
				w.mu.Lock()
				if x[0] == '-' {
					delete(w.shows, x[1:])
				} else if err == nil { // File Explorer looks whether it is there
					w.shows[x[1:]] = true
				}
				w.mu.Unlock()
				w.log(fmt.Sprintf("window %s (%v)", x, err))
			}
		}
	}()
	return w
}

// did is what Windows itself says after a program here has done something.
func (w *window) did(err error, all ...string) {
	if err == nil {
		w.news <- all
	}
}

func (w *window) rename(ctx context.Context, from, to string, replace bool, class int) error {
	w.turn.Lock()
	defer w.turn.Unlock()
	err := w.d.Rename(ctx, from, to, replace, class)
	w.did(err, "-"+from, "+"+to)
	return err
}

func (w *window) remove(ctx context.Context, p string, class int) error {
	w.turn.Lock()
	defer w.turn.Unlock()
	err := w.d.Remove(ctx, p, class)
	w.did(err, "-"+p)
	return err
}

func (w *window) list() (all []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for p := range w.shows {
		if !strings.HasPrefix(p, wire.Bin) {
			all = append(all, p)
		}
	}
	slices.Sort(all)
	return
}

// Two people do random things with the same files at the same time, while
// lines break and computers are switched off. Whatever somebody saved must be
// on the disk in the end, unless somebody who saw it has deleted or replaced
// it, and both must see the same.
func TestTwoPeople(t *testing.T) {
	arriveWait = 200 * time.Millisecond
	first, count := uint64(0), uint64(6)
	fmt.Sscanf(os.Getenv("SEEDS"), "%d+%d", &first, &count)
	for seed := first; seed < first+count; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			twoPeople(t, seed)
		})
	}
}

// LINE="20 15" is a line with 20 Mbit/s and 15 ms each way. On a slow one much
// more happens to files that are still on their way. With STILL=50 the box
// finishes a file as soon as the program that has it open does nothing for
// 50 ms, so many files go on after that. That works with every test here.
var lineRate, lineDelay, slack = 3000.0, time.Millisecond, time.Duration(1)

func init() {
	ms := 0
	if n, _ := fmt.Sscan(os.Getenv("LINE"), &lineRate, &ms); n == 2 {
		lineDelay, slack = time.Duration(ms)*time.Millisecond, 10
	}
	if n, _ := fmt.Sscan(os.Getenv("STILL"), &ms); n == 1 {
		stillWait = time.Duration(ms) * time.Millisecond
	}
}

func twoPeople(t *testing.T, seed uint64) {
	b := newBox(t, lineRate, lineDelay)
	who := []string{"raj", "mia"}
	home := []string{t.TempDir(), t.TempDir()}
	ds := make([]*Disk, 2)
	r := rand.New(rand.NewPCG(seed, 99))
	ctx := context.Background()
	var done []string
	note := func(f string, a ...any) {
		x := fmt.Sprintf(f, a...)
		done = append(done, x)
		b.mu.Lock()
		b.log = append(b.log, "    "+x)
		b.mu.Unlock()
	}
	defer func() {
		if t.Failed() {
			b.mu.Lock()
			t.Log("BOX\n" + strings.Join(b.log, "\n"))
			b.mu.Unlock()
		}
	}()
	must := map[uint64]string{}      // what has to be there in the end
	edits := map[uint64]bool{}       // which of these are small changes
	been := map[string][]uint64{}    // what was ever at a place
	lost := make(chan string, 10000) // files that somebody deleted under a change
	asides := map[string]int{}       // how often somebody's file was put aside to a place
	type successor struct {
		at    string
		count int
		tags  []uint64
	}
	var later []successor
	made := map[uint64][]uint64{} // what the program had read that made a small change
	// Programs that have a file open for a while. The first seeds are from the
	// time before them.
	var running [2][]*Handle
	often := rand.New(rand.NewPCG(seed, 5))
	ws := make([]*window, 2)
	connect := func(i int) {
		if running[i] = nil; ws[i] != nil {
			ws[i].close()
		}
		ds[i] = b.disk(who[i], home[i])
		if seed >= 20000 {
			powerMayGo(ds[i])
		}
		quick := rand.New(rand.NewPCG(seed, uint64(i)))
		ws[i] = openWindow(ds[i], func() time.Duration { return time.Duration(quick.IntN(3000)) * time.Microsecond }, func(x string) {
			b.mu.Lock()
			b.log = append(b.log, "    "+who[i]+"'s "+x)
			b.mu.Unlock()
		})
		ds[i].O.Watch(func(e Event) {
			b.mu.Lock()
			b.log = append(b.log, fmt.Sprintf("    %s is told %v %s %s", who[i], e.Kind, e.Path, e.To))
			if e.Kind == Aside {
				asides[who[i]+e.To]++
			}
			b.mu.Unlock()
			if e.Kind == Deleted {
				lost <- e.Path
			}
		})
	}
	connect(0)
	connect(1)
	// The power goes at one of them. That can take what was not made safe yet,
	// and nothing else. From 20000 on.
	powerGoes := func(i int) {
		var doubtful []uint64
		for wait := true; wait; {
			wait, doubtful = false, nil
			ds[i].O.mu.Lock()
			all := slices.Collect(maps.Values(ds[i].O.drafts))
			ds[i].O.mu.Unlock()
			for _, x := range all {
				x.mu.Lock()
				safe, torn := x.safe == x.edits, x.firm != nil && x.safe != x.edits
				x.mu.Unlock()
				if torn { // a change to it could be cut in two, as on any disk; that is for TestPowerCut
					wait = true
					time.Sleep(5 * time.Millisecond)
				} else if b := make([]byte, paperHead); !safe {
					if n, _ := x.ReadAt(ctx, b, 0); n == len(b) {
						doubtful = append(doubtful, headOf(b)...)
					}
				}
			}
		}
		powerCut(ds[i], home[i], often)
		note("the power goes at %s, and %x may be lost", who[i], doubtful)
		for _, x := range doubtful {
			delete(must, x)
		}
	}
	for _, p := range []string{"/1", "/2"} {
		if err := ds[0].Mkdir(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range ds {
		if err := errors.Join(d.Mkdir(ctx, "/$RECYCLE.BIN"), d.Mkdir(ctx, "/$RECYCLE.BIN/S-1")); err != nil {
			t.Fatal(err)
		}
	}
	until(t, "mia sees the folders", func() bool { return strings.HasSuffix(names(t, ds[1], "/"), "1|2") })

	pick := func() string {
		dir := []string{"", "", "/1", "/2"}[r.IntN(4)]
		return dir + "/" + string(rune('a'+r.IntN(5)))
	}
	class := func() int { return []int{wire.Waiting, wire.Background}[r.IntN(2)] }
	// allowed are the answers a person can get because of the other one.
	allowed := func(err error) bool {
		for _, c := range []string{wire.NotFound, wire.Exists, wire.Changed, wire.Newer, wire.NotEmpty, wire.Busy, wire.Gone, wire.NotReady, wire.Bad} {
			if Is(err, c) {
				return true
			}
		}
		return errors.Is(err, os.ErrClosed)
	}
	mark := func() int { b.mu.Lock(); defer b.mu.Unlock(); return len(b.log) }
	// named lists the versions a computer told the box it knows, since then.
	named := func(from int, key string) (out []string) {
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, x := range b.log[from:] {
			if f := strings.Fields(x); len(f) == 4 && f[0] == "POST" && (f[1] == "remove" || f[1] == "move" || f[1] == "new") {
				if q, err := url.ParseQuery(f[2]); err == nil {
					out = append(out, strings.Split(q.Get(key), ",")...)
				}
			}
		}
		return
	}
	// replacing lists what the file on its way from this computer replaces.
	replacing := func(d *Disk, p string) []string {
		if x := d.O.At(p); x != nil {
			return strings.Split(x.seen(), ",")
		}
		return nil
	}
	settled := map[string]bool{} // versions somebody has seen and replaced
	// look is what somebody sees at a place just before replacing it. While a
	// file is on its way and still being changed, it can be half of each.
	look := func(d *Disk, p string) (tags []uint64, ver string) {
		defer func() {
			// A program that swaps the file at p means the one it saved before,
			// even if that was put aside. The next one may replace that.
			d.O.mu.Lock()
			f, me := d.O.sideLocked(p), d.O.me
			d.O.mu.Unlock()
			if f == nil {
				return
			}
			patient, stop := context.WithTimeout(ctx, 20*time.Second*slack)
			defer stop()
			if x, err := one(patient, d, f.Path); err == nil {
				old, _ := tagsOf(x)
				b.mu.Lock()
				later = append(later, successor{me + f.Path, asides[me+f.Path], old})
				b.mu.Unlock()
			}
		}()
		for try := 0; ; try++ {
			i, missed := d.Stat(ctx, p)
			if missed == nil {
				ver = i.Ver
			}
			patient, stop := context.WithTimeout(ctx, 20*time.Second*slack) // both computers are running
			x, err := one(patient, d, p)
			stop()
			if err != nil {
				if !allowed(err) {
					t.Fatalf("looking at %s: %v (%+v)", p, err, i)
				}
				return nil, ver
			}
			if tags, ok := tagsOf(x); ok {
				return tags, ver
			}
			if missed == nil && !i.Arriving || try > 200*int(slack) {
				t.Fatalf("%s reads as %d bytes nobody wrote (%+v)", p, len(x), i)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// spent says that what was seen may be gone now. names are the versions the
	// computer says it knows. If that is not the one that was looked at, the
	// other person has saved between looking and acting.
	spent := func(p string, tags []uint64, ver string, names []string) {
		settled[ver] = true
		for _, v := range names {
			if v != "" && v[0] != '*' && !settled[v] {
				settled[v] = true
				tags = append(tags, been[p]...)
			}
		}
		for _, x := range tags {
			delete(must, x)
		}
	}
	tag := uint64(0)
	next := func() uint64 { tag++; return seed<<32 + tag }
	size := func() int { return r.IntN(1 << r.IntN(21)) }
	bins := 0
	// goesOn has a program of somebody open a file and read it, or change the one
	// it has had open for a while, whatever has happened to that since.
	goesOn := func(i, step int) {
		all := running[i]
		if len(all) == 0 || len(all) < 3 && often.IntN(3) == 0 {
			p := []string{"", "", "/1", "/2"}[often.IntN(4)] + "/" + string(rune('a'+often.IntN(5)))
			h, err := ds[i].Open(ctx, p, true, wire.Waiting)
			note("%d a program of %s opens %s: %v", step, who[i], p, err)
			if err != nil && !allowed(err) {
				t.Fatalf("a program of %s opens %s: %v", who[i], p, err)
			}
			if err == nil {
				if _, err := h.ReadAt(ctx, make([]byte, paperHead), 0); err != nil {
					t.Fatalf("a program of %s cannot read %s: %v", who[i], p, err)
				}
				running[i] = append(all, h)
			}
			return
		}
		k := often.IntN(len(all))
		h := all[k]
		is, err := h.Info(ctx)
		if err == nil {
			b := make([]byte, is.Size)
			if _, err = h.ReadAt(ctx, b, 0); err == nil {
				has, ok := tagsOf(b)
				if !ok {
					t.Fatalf("%d a program of %s has %d bytes open that nobody wrote, at %s", step, who[i], len(b), is.Path)
				}
				if x := next(); len(has) <= mostEdits {
					if err = noted(ctx, h, has, x); err == nil {
						err = h.Sync()
					}
					if err == nil {
						if is, err = h.Info(ctx); err != nil {
							t.Fatalf("%d what a program of %s has just written to: %v", step, who[i], err)
						}
						must[x] = fmt.Sprintf("a program of %s changed what is %s now, in step %d (%x)", who[i], is.Path, step, uint32(x))
						edits[x], made[x] = true, has
						been[is.Path] = append(been[is.Path], x)
					}
				}
			}
		}
		note("%d a program of %s changes what is %s now: %v", step, who[i], is.Path, err)
		if err != nil && !allowed(err) {
			t.Fatalf("%d a program of %s changes what is %s now: %v", step, who[i], is.Path, err)
		}
		if err != nil || often.IntN(4) == 0 {
			h.Close()
			note("%d and closes it", step)
			running[i] = slices.Delete(all, k, k+1)
		}
	}
	for step := range 400 {
		i := r.IntN(2)
		d, p, w := ds[i], pick(), ws[i]
		say := func(what string, err error) {
			t.Helper()
			note("%d %s %s: %v", step, who[i], what, err)
			if err != nil && !allowed(err) {
				t.Fatalf("%d %s %s: %v", step, who[i], what, err)
			}
		}
		from := mark()
		switch k := r.IntN(100); {
		case k < 20: // save by writing over it
			tags, ver := look(d, p)
			x, n := next(), size()
			err := trySave(ctx, d, p, paper(x, n))
			w.did(err, "+"+p)
			say(fmt.Sprintf("saves %x at %s (%d bytes)", uint32(x), p, n), err)
			if spent(p, tags, ver, append(named(from, "base"), replacing(d, p)...)); err == nil {
				must[x] = fmt.Sprintf("%s saved %x at %s in step %d", who[i], uint32(x), p, step)
			}
			been[p] = append(been[p], x)
		case k < 40: // save by writing another file and putting it there
			x, n, tmp := next(), size(), fmt.Sprintf("%s.%d.tmp", p, step)
			err := trySave(ctx, d, tmp, paper(x, n))
			w.did(err, "+"+tmp)
			say(fmt.Sprintf("writes %x to %s (%d bytes)", uint32(x), tmp, n), err)
			if err != nil {
				break
			}
			must[x] = fmt.Sprintf("%s put %x at %s in step %d", who[i], uint32(x), p, step)
			if r.IntN(3) == 0 {
				time.Sleep(time.Duration(r.IntN(400)) * time.Millisecond)
			}
			tags, ver := look(d, p)
			var names []string
			switch r.IntN(3) {
			case 0: // in one step
				from = mark()
				err = w.rename(ctx, tmp, p, true, wire.Waiting)
				names = append(named(from, "over"), replacing(d, p)...)
			case 1: // the older one becomes a backup, which is deleted in the end
				bak := fmt.Sprintf("%s.%d.bak", p, step)
				from = mark()
				err = w.rename(ctx, p, bak, true, wire.Waiting)
				names = named(from, "v")
				note("%d %s renames %s to %s: %v", step, who[i], p, bak, err)
				if err != nil && !Is(err, wire.NotFound) {
					break
				}
				kept := err == nil
				err = w.rename(ctx, tmp, p, false, wire.Waiting)
				if kept && err == nil {
					from = mark()
					err := w.remove(ctx, bak, wire.Waiting)
					names = append(names, named(from, "v")...)
					say("deletes "+bak, err)
				}
			case 2: // the older one is deleted first
				from = mark()
				err = w.remove(ctx, p, wire.Waiting)
				names = named(from, "v")
				note("%d %s deletes %s: %v", step, who[i], p, err)
				if err == nil || Is(err, wire.NotFound) {
					err = w.rename(ctx, tmp, p, false, wire.Waiting)
				}
			}
			say(fmt.Sprintf("renames %s to %s", tmp, p), err)
			if spent(p, tags, ver, names); err == nil {
				been[p] = append(been[p], x)
			}
		case k < 58: // change a few bytes in the middle of it
			h, err := d.Open(ctx, p, true, wire.Waiting)
			if err != nil {
				say("opens "+p, err)
				break
			}
			var head [paperHead]byte
			if _, err = h.ReadAt(ctx, head[:], 0); err == nil {
				if has := headOf(head[:]); len(has) <= mostEdits {
					x := next()
					if r.IntN(3) == 0 {
						time.Sleep(time.Duration(r.IntN(100)) * time.Millisecond)
					}
					if err = noted(ctx, h, has, x); err == nil {
						must[x] = fmt.Sprintf("%s changed %s in step %d (%x)", who[i], p, step, uint32(x))
						edits[x], made[x] = true, has
						been[p] = append(been[p], x)
					}
				}
			}
			h.Close()
			say("changes "+p, err)
		case k < 70:
			look(d, p)
			say("reads "+p, nil)
		case k < 78: // delete it for good
			tags, ver := look(d, p)
			err := w.remove(ctx, p, class())
			say("deletes "+p, err)
			spent(p, tags, ver, named(from, "v"))
		case k < 84: // into the bin
			bins++
			to := fmt.Sprintf("/$RECYCLE.BIN/S-1/$R%d", bins)
			err := w.rename(ctx, p, to, false, class())
			say("puts "+p+" into the bin "+to, err)
			if err == nil && r.IntN(3) == 0 {
				time.Sleep(time.Duration(r.IntN(200)) * time.Millisecond)
				err := w.rename(ctx, to, p, false, wire.Background)
				say("takes it out again", err)
			}
		case k < 93: // move it
			q := pick()
			if q == p {
				break
			}
			tags, ver := look(d, q)
			mine, _ := look(d, p)
			replace := r.IntN(2) == 0
			from = mark()
			err := w.rename(ctx, p, q, replace, class())
			say(fmt.Sprintf("moves %s to %s (replace %v)", p, q, replace), err)
			if replace {
				spent(q, tags, ver, append(named(from, "over"), replacing(d, q)...))
			}
			if err == nil {
				been[q] = append(append(been[q], mine...), been[p]...)
			}
		case k < 97:
			note("wait")
			time.Sleep(time.Duration(r.IntN(500)) * time.Millisecond)
		case k < 98:
			note("the line breaks")
			b.cut(true)
			b.cut(false)
			time.Sleep(20 * time.Millisecond)
		default:
			if seed >= 20000 && often.IntN(2) == 0 {
				powerGoes(i)
			} else if r.IntN(2) == 0 {
				note("%s restarts", who[i])
				d.Close()
			} else {
				crash(d, r.IntN(2) == 0)
				note("%s crashes", who[i])
			}
			connect(i)
		}
		if seed >= 10000 && often.IntN(3) == 0 {
			goesOn(often.IntN(2), step)
		}
	}
	for i := range running {
		for _, h := range running[i] {
			h.Close()
		}
	}
	sent(t, ds[0], ds[1])
	time.Sleep(100 * time.Millisecond)
	sent(t, ds[0], ds[1])

	b.mu.Lock()
	for _, x := range later {
		if asides[x.at] > x.count {
			for _, y := range x.tags {
				delete(must, y)
			}
		}
	}
	b.mu.Unlock()

	// Both see what is there, and nothing is left behind.
	there := map[uint64]string{}
	var files []string
	filepath.WalkDir(b.dir, func(full string, e os.DirEntry, err error) error {
		rel, _ := filepath.Rel(b.dir, full)
		rel = filepath.ToSlash(rel)
		if err != nil || e.IsDir() {
			if rel == ".piccolo/older" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(rel, ".piccolo/") && !strings.HasPrefix(rel, ".piccolo/bins/") {
			if strings.HasPrefix(rel, ".piccolo/arriving/") {
				t.Errorf("left behind: %s", rel)
			}
			return nil
		}
		x, _ := os.ReadFile(full)
		tags, ok := tagsOf(x)
		if !ok {
			t.Errorf("%s has %d bytes nobody wrote", rel, len(x))
		}
		for k, y := range tags {
			there[y] = rel
			if had := made[y]; had != nil && !slices.Equal(had, tags[:k]) {
				t.Errorf("MIXED UP: the change %x is in %s, after %x, and was made to %x", uint32(y), rel, tags[:k], had)
			}
		}
		if !strings.HasPrefix(rel, ".piccolo/") {
			files = append(files, "/"+rel)
		}
		return nil
	})
	slices.Sort(files)
	for i, d := range ds {
		var got []string
		until(t, who[i]+" sees what is on the disk", func() bool {
			got = got[:0]
			for _, dir := range []string{"/", "/1", "/2"} {
				es, err := d.ReadDir(ctx, dir)
				if err != nil {
					return false
				}
				for _, e := range es {
					if !e.Dir {
						got = append(got, strings.TrimSuffix(dir, "/")+"/"+e.Name)
					}
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, files) {
				time.Sleep(50 * time.Millisecond)
				return false
			}
			return true
		})
		var shown []string
		for wait := time.Now(); time.Since(wait) < 3*time.Second*slack; time.Sleep(20 * time.Millisecond) {
			if shown = ws[i].list(); slices.Equal(shown, files) {
				break
			}
		}
		if !slices.Equal(shown, files) {
			t.Errorf("WINDOW: %s's window shows %q, and there are %q", who[i], shown, files)
		}
		for _, p := range files {
			want, _ := os.ReadFile(filepath.Join(b.dir, p))
			x, err := one(ctx, d, p)
			for wait := time.Now(); (err != nil || !bytes.Equal(x, want)) && time.Since(wait) < 3*time.Second*slack; x, err = one(ctx, d, p) {
				time.Sleep(20 * time.Millisecond) // the last change may not have been heard of yet
			}
			if err != nil || !bytes.Equal(x, want) {
				t.Errorf("%s reads %s: %d bytes, %v; on the disk are %d", who[i], p, len(x), err, len(want))
			}
		}
		var left []string
		for wait := time.Now(); time.Since(wait) < 10*time.Second; time.Sleep(20 * time.Millisecond) { // Windows deletes nothing that is open
			left, _ = filepath.Glob(filepath.Join(home[i], "*", "sending", "*"))
			if left = slices.DeleteFunc(left, d.C.Holds); len(left) == 0 { // what it has sent is kept as a copy
				break
			}
		}
		if len(left) > 0 {
			for _, x := range left {
				b, _ := os.ReadFile(x)
				t.Errorf("%s has left behind %s: %.600q", who[i], filepath.Base(x), b)
			}
		}
	}
	close(lost)
	for p := range lost {
		for _, x := range been[p] {
			if edits[x] {
				delete(must, x)
			}
		}
	}
	for x, what := range must {
		if _, ok := there[x]; !ok {
			t.Errorf("LOST: %s", what)
		}
	}
}
