package link

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/AtDexters-Lab/piccolo-drive/core/ranges"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Outbox holds files that were written on this computer and are not complete
// on the box yet. Programs write at the speed of this computer's own disk; the
// parts go out in the background, also after a restart.
type Outbox struct {
	r   *Remote
	t   *Tree
	c   *Cache
	dir string
	me  string
	run string // of this computer; see Options
	ctx context.Context

	mu     sync.Mutex
	drafts map[string]*Draft // by folded path
	opens  map[*open]struct{}
	queue  []*place      // parts that wait until there is room on the line
	going  int           // parts that are going out right now
	taken  int64         // their bytes
	urgent int           // how many of the last ones in a row were parts that somebody waits for
	waited bool          // somebody waits for a part of a file here
	asks   chan struct{} // for the files the box is being told or asked about
	ends   chan struct{} // for the files the box is completing; its disk makes them safe together, so more take hardly longer
	disk   chan struct{} // for the files this computer's disk is making safe; each of them holds a thread
	wg     sync.WaitGroup
	up     meter
	flying int64
	sentUp int64
	seen   map[string]*File // by folded path: what programs here read or wrote there last
	sides  map[string]*side // by folded path
	learnt map[string]bool  // where one of them has changed since it was written down
	forgot bool             // all of it has to be written down again
	memory memory
	count  atomic.Int64 // numbers what is sent, so the box can tell what is late
	held   int          // files that have to wait for the next start; set there
	event  func(Event)
	untold []Event // nobody was listening yet
	follow func(from, to string)
	wrote  atomic.Int64 // when a program here has last written something

	// What programs are to be told, one after the other and while nothing is
	// held. Adding to it never waits.
	says sync.Mutex // taken last
	news []func()
	more chan struct{}
}

// Event is something that happened to a file because of somebody else.
type Event struct {
	Kind EventKind
	Path string
	To   string
}

type EventKind int

const (
	Aside   EventKind = iota // somebody else's file has its name; ours is To now
	Deleted                  // somebody deleted or replaced it while it was being sent
)

// lock is a mutex that one can stop waiting for. Whoever holds it may be asking
// the box something, and that can take a while.
type lock chan struct{}

func newLock() lock { return make(lock, 1) }

func (l lock) Lock()   { l <- struct{}{} }
func (l lock) Unlock() { <-l }

func (l lock) within(ctx context.Context) error {
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Draft is one file on its way out.
type Draft struct {
	o *Outbox

	file string // the name of its files on this computer
	key  string // where it is in the list; guarded by the list's mutex
	of   *open  // what programs have open when they have this open

	turn lock       // held while its place on the box is being changed; taken first
	data sync.Mutex // held while its content on this computer changes; taken before mu
	end  int64      // how long the file on this computer is; guarded by data

	flushing  sync.Mutex // held while this computer's disk makes its content safe; taken before mu
	paper     sync.Mutex // taken last
	notes     []note     // what is written down about it; guarded by paper
	forgotten bool       // nothing more is to be written down; guarded by paper

	// The disk of this computer can take seconds when it is busy, so nothing
	// waits for it while holding mu.
	mu      sync.Mutex
	id      string   // the name of the upload on the box
	stay    bool     // it is still needed here after it was sent; see Disk.Stay
	former  []string // names it had there before; they go once it is there under this one, unless the box has all of one
	path    string
	strange bool // somebody else has put it there, and no program here has read it there since; see means
	f       *os.File
	size    int64
	named   int64 // the size the box was told
	high    int64 // the end of what was really written
	mtime   int64
	timeSet bool // a program chose the time itself
	dirty   ranges.Ranges
	base    *File  // the version it changes
	keep    int64  // how much of base still shows where nothing was written
	firm    *shape // what a power cut does not take away; nil if that is nothing
	next    *shape // the same as soon as this computer's disk is done; see note
	apart   bool   // it has a name of its own since it was put aside, and base is one of the box's older versions
	over    string // the versions it may replace, as wire.Seen reads them; if another one is there, somebody else was faster
	replace bool

	writers int
	created time.Time
	touched time.Time
	pending map[int64]time.Time // parts that must go out, and when they were last written
	flying  map[int64]bool      // parts that go out next; true: it is on its way
	cursor  int64
	wanted  []int64 // parts that somebody at the other end waits for, and the ones after them
	sent    ranges.Ranges
	perhaps ranges.Ranges // what the box may have: we tried to send it
	known   bool          // the box knows about it
	told    bool          // the box may know about it: we tried to tell it
	check   bool          // ask the box what it has, after a restart
	asked   bool          // the box was told that this is all; what happens from here on is new
	asSize  int64
	asTime  int64
	least   int64         // the smallest size since then
	fresh   ranges.Ranges // written since then
	idle    bool          // the box has it exactly like this already, but a program has it open
	rewrote bool          // parts the box has were changed since
	later   bool          // it was changed after the box was told that this is all
	behind  bool          // the newest note still speaks of an upload that the box has all of
	found   bool          // this computer was started again, and the box has not said yet if it has all of it and perhaps something newer
	blind   bool          // the same, and nobody knows which parts the box has in their newest form
	again   bool          // a program opened it for writing since the box knows about it
	away    bool          // somebody has put it into their recycle bin
	placed  int64         // answers to requests before this one do not say where it is
	landed  bool          // it is a normal file on the box now
	gone    bool          // deleted, or replaced by another one
	entry   wire.Entry
	trouble string
	edits   int64 // counts what a restart has to find again
	safe    int64 // the count that is safe on this computer's disk
	jotted  int64 // the count that is written down, safe or not
	saving  bool
	saved   time.Time // when it was made safe last
	took    time.Duration
	writing bool      // a program's data is on its way to this computer's disk
	stale   bool      // its content here has bytes behind the end that should be gone
	numbers int64     // counts the notes
	noted   time.Time // when the last one was written that is not safe yet; zero if they all are
	sureID  string    // the upload's name in the newest note that outlives a power cut
	safeID  string    // the same for the newest one that knows of content that does
	signal  chan struct{}
}

const partSize = 1 << 20

// stillWait is how long a program must leave a file alone that it has open,
// until the others see what it has changed as one new version.
var stillWait = 5 * time.Second

// OpenOutbox continues what is in dir.
func OpenOutbox(ctx context.Context, r *Remote, t *Tree, c *Cache, dir, me, run string) (*Outbox, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	o := &Outbox{r: r, t: t, c: c, dir: dir, me: me, run: run, ctx: ctx, drafts: map[string]*Draft{}, opens: map[*open]struct{}{}, seen: map[string]*File{}, sides: map[string]*side{}, learnt: map[string]bool{}, asks: make(chan struct{}, 8), ends: make(chan struct{}, 32), disk: make(chan struct{}, 8), more: make(chan struct{}, 1)}
	o.count.Store(time.Now().UnixNano()) // higher than before this computer was restarted
	go func() {
		for {
			select {
			case <-o.more:
				o.says.Lock()
				all := o.news
				o.news = nil
				o.says.Unlock()
				for _, f := range all {
					f()
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	o.recall()
	o.wg.Add(1)
	go o.remembers()
	return o, o.reload()
}

// Watch calls f when something happened that people should hear of, also for
// what has happened since the start.
func (o *Outbox) Watch(f func(Event)) {
	o.mu.Lock()
	o.event = f
	o.mu.Unlock()
	o.say(o.hear)
}

func (o *Outbox) say(f func()) {
	o.says.Lock()
	o.news = append(o.news, f)
	o.says.Unlock()
	select {
	case o.more <- struct{}{}:
	default:
	}
}

func (o *Outbox) tell(e Event) {
	o.say(func() {
		o.mu.Lock()
		o.untold = append(o.untold, e)
		o.mu.Unlock()
		o.hear()
	})
}

func (o *Outbox) hear() {
	o.mu.Lock()
	f, all := o.event, o.untold
	if f != nil {
		o.untold = nil
	}
	o.mu.Unlock()
	if f != nil {
		for _, e := range all {
			f(e)
		}
	}
}

// elsewhere tells programs that a file of ours is not at from any more, but at
// to. Either can be "".
func (o *Outbox) elsewhere(from, to string) {
	if from != "" && to != "" {
		o.done(from, to)
	}
	o.say(func() {
		for _, p := range []string{from, to} {
			if p != "" {
				go o.t.Look(o.ctx, p)
			}
		}
	})
}

// putLocked changes where a draft is in the list. The key "" takes it out. If
// another one is there, that one is hidden from now on.
func (o *Outbox) putLocked(d *Draft, key string) {
	if o.drafts[d.key] == d {
		delete(o.drafts, d.key)
	}
	d.key, d.of.draft = key, d
	if key == "" {
		d.of.draft = nil
		return
	}
	if x := o.drafts[key]; x != nil {
		x.key = x.hidden()
		o.drafts[x.key] = x
	}
	o.drafts[key] = d
}

// hidden is the key of a draft that cannot be found by its path. Programs only
// see what the box says about it.
func (d *Draft) hidden() string { return "\x00" + d.file }

// hide is for what somebody else has put at p, when a program here has deleted
// or renamed what it knows there. The next thing it does is to put its own there.
func (o *Outbox) hide(p string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if x := o.drafts[fold(p)]; x != nil {
		x.mu.Lock()
		defer x.mu.Unlock()
		if x.strange {
			o.putLocked(x, x.hidden())
		}
	}
}

// means reports whether x is what a program here means that uses its name. If
// somebody else has put it there, a program that has read another file there
// means that one, until it has read this one.
func (o *Outbox) means(x *Draft, class int) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.strange || class != wire.Waiting {
		return true
	}
	f := o.sideLocked(x.path)
	if f == nil {
		f = o.seen[fold(x.path)]
	}
	return f == nil || wire.Seen(x.seenLocked(), f.Ver)
}

// readAs notes that a program here has read what has this name.
func (d *Draft) readAs(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.strange && fold(d.path) == fold(name) {
		d.strange = false
	}
}

type savedDraft struct {
	File    string   `json:"file"`
	ID      string   `json:"id"`
	Path    string   `json:"path"`
	MTime   int64    `json:"mtime"`
	Over    string   `json:"over,omitempty"`
	Replace bool     `json:"replace,omitempty"`
	Rewrote bool     `json:"rewrote,omitempty"`
	Former  []string `json:"former,omitempty"`
	Note    int64    `json:"note,omitempty"`
	Count   int64    `json:"count,omitempty"`
	Run     string   `json:"run,omitempty"`   // of this computer; see Options
	Firm    *shape   `json:"firm,omitempty"`  // see Draft
	Now     *shape   `json:"now,omitempty"`   // what it is as long as this computer runs, if that is not the same
	Stale   bool     `json:"stale,omitempty"` // see Draft
	Found   bool     `json:"found,omitempty"` // see Draft
	Stay    bool     `json:"stay,omitempty"`
}

// shape is what a file consists of: what programs wrote here, and how much of
// the version they change shows where they wrote nothing.
type shape struct {
	Size  int64         `json:"size"`
	Dirty ranges.Ranges `json:"dirty,omitempty"`
	Base  *File         `json:"base,omitempty"`
	Keep  int64         `json:"keep,omitempty"`
	Later bool          `json:"later,omitempty"` // it can be newer than what the box has all of; otherwise that is never older
}

func (d *Draft) shapeLocked() *shape {
	return &shape{Size: d.size, Dirty: slices.Clone(d.dirty), Base: d.base, Keep: d.keep, Later: d.later}
}

// on is what s is as a change of a version that has all that was there when the
// box was told that this is all. It returns nil if s is not newer than that.
func (s *shape) on(f *File) *shape {
	if s == nil || !s.Later {
		return nil
	}
	return &shape{Size: s.Size, Dirty: s.Dirty, Base: f, Keep: min(s.Keep, f.Size)}
}

// cut is what is left of it once a program has made the file shorter.
func (s *shape) cut(size int64) *shape {
	if s == nil || size >= s.Size {
		return s
	}
	if size == 0 {
		return nil
	}
	s.Dirty.Cut(size, s.Size)
	s.Size, s.Keep = size, min(s.Keep, size)
	return s
}

// left is what there is of a file after a start. Its content here ends at end.
// It returns nil if that is nothing, so the version on the box stays.
func (x *savedDraft) left(run string, end int64) *shape {
	same := run != "" && x.Run == run
	from := x.Firm
	if same && x.Now != nil {
		from = x.Now
	}
	if from == nil {
		return nil
	}
	s := *from
	s.Dirty = slices.Clone(s.Dirty)
	if same && s.Keep == 0 && !x.Stale && end > 0 {
		// Nothing shows through from an older version, so all that is there was
		// written by programs, also what was not noted any more.
		s.Size, s.Dirty = max(s.Size, end), ranges.Ranges{{0, end}}
	}
	if n := len(s.Dirty); n > 0 && s.Dirty[n-1][1] > end {
		s.Dirty.Cut(end, s.Dirty[n-1][1]) // this computer's disk has lost what it had called safe
	}
	return &s
}

// reload finds what was not sent yet. A file of which anything cannot be read
// right now stays as it is until the next start: with an older note, its end
// would be missing.
func (o *Outbox) reload() error {
	names, err := os.ReadDir(o.dir)
	if err != nil {
		return err
	}
	keep, over, held := map[string]bool{}, map[string]bool{}, map[string]error{}
	newest, notes := map[string]savedDraft{}, map[string][]note{}
	soon := time.Now().Add(2 * time.Second)
	ended := o.ended()
	for _, n := range names {
		file, rest, _ := strings.Cut(n.Name(), ".")
		number, kind, _ := strings.Cut(rest, ".")
		switch {
		case rest == given || rest == lost:
			over[file] = over[file] || rest == given
			o.end(file, rest, nil)
		case kind == "json" || kind == "now":
			k, _ := strconv.ParseInt(number, 10, 64)
			x := note{k, kind == "json", filepath.Join(o.dir, n.Name())}
			notes[file] = append(notes[file], x)
			b, err := patiently(soon, func() ([]byte, error) { return os.ReadFile(x.name) })
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				held[file] = err
			}
			// After a power cut the newest one can be empty. Then an older one counts.
			var y savedDraft
			if err == nil && json.Unmarshal(b, &y) == nil && y.File == file && y.Note >= newest[file].Note {
				newest[file] = y
			}
		}
	}
	// The latest comes last, so it is the one to be seen if two have the same name.
	for _, x := range slices.SortedFunc(maps.Values(newest), func(a, b savedDraft) int { return cmp.Compare(a.Count, b.Count) }) {
		file := x.File
		if held[file] != nil || o.c.Holds(filepath.Join(o.dir, file+".data")) {
			continue // if the cache has it, the box has all of it, and only its notes were still to go
		}
		// After a power cut the box may have something newer than what is here,
		// also after further starts, until it has said what it has.
		doubt := x.Found || x.Count > ended && (x.Run != o.run || o.run == "")
		var end int64
		f, err := patiently(soon, func() (f *os.File, err error) {
			if f, err = os.OpenFile(filepath.Join(o.dir, file+".data"), os.O_RDWR, 0o600); err != nil {
				return nil, err
			}
			if end, err = f.Seek(0, io.SeekEnd); err != nil {
				f.Close()
			}
			return f, err
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			held[file] = err
			continue
		}
		o.count.Store(max(o.count.Load(), x.Count+1<<24)) // this computer's clock may have been set back; no start takes less than 17 ms
		var s *shape
		if err == nil {
			if !over[x.ID] {
				s = x.left(o.run, end)
			}
			if s == nil {
				f.Close()
			}
		}
		if s == nil {
			for _, id := range append(x.Former, x.ID) {
				o.end(id, lost, nil)
			}
			continue
		}
		keep[file] = true
		d := o.blank(file, x.Path, f, &open{})
		d.end = end
		d.id, d.former = x.ID, x.Former
		d.size, d.high, d.mtime, d.timeSet, d.dirty, d.base, d.keep, d.over, d.replace = s.Size, s.Size, x.MTime, true, s.Dirty, s.Base, s.Keep, x.Over, x.Replace
		d.firm, d.found, d.stale, d.stay = x.Firm, doubt, x.Stale || doubt, x.Stay
		d.created, d.noted = time.Now().Add(-time.Hour), time.Now()
		d.safe = d.edits - 1 // if only the app was started again, some of it may not be safe yet
		for _, y := range notes[file] {
			d.notes, d.numbers = append(d.notes, y), max(d.numbers, y.n)
		}
		// The box may know about it, even if we did not get to note that, and
		// perhaps it has all of it by now.
		d.told, d.known, d.check, d.asked, d.asSize, d.least, d.asTime = true, true, true, true, d.size, d.size, d.mtime
		d.allPendingLocked()
		if d.rewrote, d.blind = x.Rewrote, x.Rewrote; s.Later {
			// Nobody knows any more in which parts it is newer than what the box
			// has all of, and how short it was in between.
			d.found, d.later, d.fresh, d.least, d.asSize = x.Found, true, slices.Clone(d.dirty), d.keep, -1
		}
		o.mu.Lock()
		o.putLocked(d, fold(d.path))
		o.mu.Unlock()
		o.wg.Add(1)
		go d.run()
	}
	for file, err := range held {
		log.Printf("%s has to wait for the next start: %v", cmp.Or(newest[file].Path, file), err)
		keep[file] = true
	}
	o.held = len(held)
	for _, n := range names {
		file, rest, _ := strings.Cut(n.Name(), ".")
		if full := filepath.Join(o.dir, n.Name()); !keep[file] && rest != given && rest != lost && !o.c.Holds(full) {
			remove(full)
		}
	}
	return nil
}

// patiently opens or reads a file that somebody else may have open for a
// moment, such as a virus scanner in Windows.
func patiently[T any](until time.Time, try func() (T, error)) (T, error) {
	for ; ; time.Sleep(50 * time.Millisecond) {
		x, err := try()
		if err == nil || errors.Is(err, fs.ErrNotExist) || time.Now().After(until) {
			return x, err
		}
	}
}

func (o *Outbox) blank(file, p string, f *os.File, of *open) *Draft {
	now := time.Now()
	return &Draft{o: o, file: file, of: of, turn: newLock(), id: file, path: p, f: f, mtime: now.UnixMilli(), created: now, touched: now, saved: now, edits: 1, named: -1,
		pending: map[int64]time.Time{}, flying: map[int64]bool{}, signal: make(chan struct{}, 1)}
}

// At finds the file being written at p.
func (o *Outbox) At(p string) *Draft {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.drafts[fold(p)]
}

// In lists the files being written in a folder, or below it.
func (o *Outbox) In(dir string, below bool) []*Draft {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []*Draft
	k := fold(dir)
	for p, d := range o.drafts {
		if fold(path.Dir(p)) == k || below && strings.HasPrefix(p, strings.TrimSuffix(k, "/")+"/") {
			out = append(out, d)
		}
	}
	return out
}

// Make starts a file. base is the version it changes, or nil if it starts
// empty; over is the version it replaces, if any. The caller holds one place
// as a writer.
func (o *Outbox) Make(p string, base *File, over string, replace bool) (*Draft, error) {
	return o.make(&open{}, nil, p, base, over, replace)
}

// errTurned says that a file is not what the caller knows any more: another
// program here has just changed it or given it another name.
var errTurned = errors.New("this file has changed")

// change starts to write to a file that is open here and complete on the box.
// at is what the caller knows of it.
func (o *Outbox) change(of *open, at *Info, base *File, over string) (*Draft, error) {
	return o.make(of, at, at.Path, base, over, true)
}

func (o *Outbox) make(of *open, at *Info, p string, base *File, over string, replace bool) (*Draft, error) {
	id := newID()
	f, err := os.OpenFile(filepath.Join(o.dir, id+".data"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	d := o.blank(id, p, f, of)
	d.writers, d.base, d.over, d.replace = 1, base, over, replace || base != nil
	if base != nil {
		d.size, d.keep = base.Size, base.Size
	}
	o.mu.Lock()
	switch {
	case of.draft != nil || of.at != at:
		err = errTurned
	case o.drafts[fold(p)] != nil:
		err = exists(p)
	default:
		o.putLocked(d, fold(p))
	}
	o.mu.Unlock()
	if err != nil {
		f.Close()
		remove(f.Name())
		return nil, err
	}
	o.wg.Add(1)
	go d.run()
	return d, nil
}

func (d *Draft) poke() {
	select {
	case d.signal <- struct{}{}:
	default:
	}
}

// Join adds a writer. It returns false if the file is a normal one now.
func (d *Draft) Join() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.landed || d.gone {
		return false
	}
	d.writers++
	d.again = d.again || d.told
	return true
}

// Leave removes a writer. When the last one leaves, the file is complete.
func (d *Draft) Leave() {
	d.mu.Lock()
	d.writers--
	d.touched = time.Now()
	d.mu.Unlock()
	d.poke()
}

func (d *Draft) Entry() wire.Entry {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.entryLocked()
}

func (d *Draft) entryLocked() wire.Entry {
	return wire.Entry{Name: path.Base(d.path), Size: d.size, MTime: d.mtime, Added: true, By: d.o.me}
}

func (d *Draft) info() Info {
	d.mu.Lock()
	defer d.mu.Unlock()
	return Info{d.path, d.entryLocked()}
}

// gap is how far beyond the end a program may write before the file here
// becomes a sparse one.
const gap = 32 << 20

func (d *Draft) WriteAt(p []byte, off int64) (int, error) {
	d.data.Lock()
	defer d.data.Unlock()
	f, err := d.begin(off, off+int64(len(p)))
	if err != nil {
		return 0, err
	}
	if off > d.end+gap {
		sparse(f)
	}
	n, err := f.WriteAt(p, off)
	d.end = max(d.end, off+int64(n))
	d.mu.Lock()
	defer d.mu.Unlock()
	d.writing = false
	if n > 0 {
		d.idle = false // the box may have made it a normal file meanwhile
		d.edits++
		end := off + int64(n)
		if d.asked {
			d.fresh.Add(off, end)
		}
		d.dirty.Add(off, end)
		d.size, d.high = max(d.size, end), max(d.high, end)
		now := time.Now()
		d.touched = now
		if !d.timeSet {
			d.mtime = now.UnixMilli()
		}
		for k := off / partSize; k <= (end-1)/partSize; k++ {
			d.pending[k] = now
			d.cursor = min(d.cursor, k)
		}
	}
	return n, err
}

// begin is called before a part changes. If the box may have that part already,
// that is noted first, in case the app or this computer stops in between.
func (d *Draft) begin(from, to int64) (*os.File, error) {
	d.mu.Lock()
	if d.landed || d.gone {
		d.mu.Unlock()
		return nil, os.ErrClosed
	}
	d.writing = true
	f, touched, behind, err := d.f, d.touchLocked(from, to), d.behind, error(nil)
	d.mu.Unlock()
	if touched {
		err = d.note(sure)
	} else if behind {
		err = d.note(passing) // or after a crash the box would seem to have this change
	}
	if err != nil {
		d.mu.Lock()
		d.writing = false
		d.mu.Unlock()
	}
	return f, err
}

// touchLocked reports whether it has to be noted that parts the box may have
// already are going to change.
func (d *Draft) touchLocked(from, to int64) bool {
	d.idle = false
	all := d.asked || d.check // the box may have all of it already
	if !all && to > d.size && d.perhaps.Within(d.size, to).Len() > 0 {
		d.againLocked() // the same as in ask, but behind the end, where it does no harm until the file grows
	}
	if !d.told || all && d.later || !all && (d.rewrote || d.perhaps.Within(from, to).Len() == 0) {
		return false
	}
	d.rewrote, d.later = true, all
	return true
}

func (d *Draft) Truncate(size int64) error {
	d.data.Lock()
	defer d.data.Unlock()
	d.mu.Lock()
	was, over := d.size, d.landed || d.gone
	d.mu.Unlock()
	if over {
		return os.ErrClosed
	}
	if size == was {
		return nil
	}
	f, err := d.begin(min(size, was), max(size, was))
	if err != nil {
		return err
	}
	noted, cut, stale := d.resize(size), false, false
	if size < was {
		if fi, e := f.Stat(); e == nil && fi.Size() > size {
			cut = true
			d.mu.Lock()
			stale, d.stale = d.stale, true // until it is really cut
			d.mu.Unlock()
			if noted {
				d.note(sure) // first, because the last note tells of what goes now
			}
			err = f.Truncate(size)
		}
	}
	d.mu.Lock()
	d.writing = false
	if cut {
		d.stale = stale || err != nil
	}
	d.mu.Unlock()
	if cut && noted {
		d.note(quick)
	}
	return err
}

// resize reports whether there is a note that tells of the former size.
func (d *Draft) resize(size int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if size < d.size {
		d.least = min(d.least, size)
		d.fresh.Cut(size, d.size)
		if d.told && !d.asked && (d.check || d.perhaps.Within(size, d.size).Len() > 0) {
			d.againLocked() // what the box has there must not come back if the file grows again
		}
		d.dirty.Cut(size, d.size)
		for k := range d.pending {
			if k*partSize >= size {
				delete(d.pending, k)
			}
		}
		d.keep = min(d.keep, size)
		d.high = min(d.high, size)
		d.firm, d.next = d.firm.cut(size), d.next.cut(size)
	}
	d.size, d.idle = size, false
	d.edits++
	d.touched = time.Now()
	if !d.timeSet {
		d.mtime = d.touched.UnixMilli()
	}
	return d.numbers > 0
}

// SetTime returns false if the file is a normal one by now.
func (d *Draft) SetTime(ms int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.landed || d.gone {
		return false
	}
	d.mtime, d.timeSet = ms, true
	d.edits++
	return true
}

// changes reports whether an older version still shows through.
func (d *Draft) changes() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.base != nil
}

// ReadAt reads what was written here and, for a changed file, the older
// version around it.
func (d *Draft) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	d.mu.Lock()
	if d.landed || d.gone && d.f == nil {
		d.mu.Unlock()
		return 0, os.ErrClosed
	}
	if off >= d.size {
		d.mu.Unlock()
		return 0, io.EOF
	}
	p = p[:min(int64(len(p)), d.size-off)]
	end := off + int64(len(p))
	f, base, here, gaps := d.f, d.base, d.dirty.Within(off, end), d.dirty.Gaps(off, min(end, d.keep))
	d.mu.Unlock()
	clear(p)
	for _, x := range here {
		if _, err := f.ReadAt(p[x[0]-off:x[1]-off], x[0]); err != nil {
			return 0, err
		}
	}
	if base != nil {
		for _, x := range gaps {
			if _, err := d.o.c.Read(ctx, base, p[x[0]-off:x[1]-off], x[0]); err != nil && err != io.EOF {
				return 0, err
			}
		}
	}
	return len(p), nil
}

// Why an upload ends:
const (
	given = "drop" // a program here does not want the file any more, so it goes even if the box has all of it by now
	lost  = "lost" // it goes on under another name, or this computer has lost it; whatever the box has all of stays
)

// end makes the box forget an upload, even if that takes until the next start
// of this computer. After that it calls done, unless it is nil.
func (o *Outbox) end(id, why string, done func()) {
	o.wg.Add(1)
	go func() {
		defer o.wg.Done()
		name := filepath.Join(o.dir, id+"."+why)
		os.WriteFile(name, nil, 0o600)
		for pause := 200 * time.Millisecond; ; pause = min(2*pause, 30*time.Second) {
			err := o.r.Abandon(o.ctx, id, why == lost)
			var no *Refused
			if err == nil || errors.As(err, &no) {
				if done != nil {
					done()
				}
				os.Remove(name)
				return
			}
			if o.r.rest(o.ctx, pause); o.ctx.Err() != nil {
				return
			}
		}
	}()
}

// againLocked starts the upload over under a new name.
func (d *Draft) againLocked() {
	if d.told {
		// The older one stays until this one takes its place, so nobody sees
		// the file disappear.
		d.over, d.replace = d.seenLocked(), true
		d.former = append(d.former, d.id)
	}
	d.newLocked()
	d.allPendingLocked()
	d.fresh = nil
}

func (d *Draft) dropFormerLocked() {
	for _, id := range d.former {
		d.o.end(id, lost, nil)
	}
	d.former = nil
}

// notLaterLocked says of all that is known here that it is not newer than what
// the box has all of. It returns where it was said to be newer.
func (d *Draft) notLaterLocked() (was []*bool) {
	all := []*bool{&d.later}
	for _, s := range []*shape{d.firm, d.next} {
		if s != nil {
			all = append(all, &s.Later)
		}
	}
	for _, x := range all {
		if *x {
			*x, was = false, append(was, x)
		}
	}
	return was
}

// newLocked gives the upload a name the box has never heard.
func (d *Draft) newLocked() {
	d.id, d.told, d.known, d.check, d.asked, d.rewrote, d.found, d.blind, d.again = newID(), false, false, false, false, false, false, false, false
	d.notLaterLocked()
	d.named = -1
	d.edits++
	d.sent, d.perhaps = nil, nil
}

func (d *Draft) allPendingLocked() {
	d.pending = map[int64]time.Time{}
	d.cursor, d.idle = 0, false
	for _, x := range d.dirty {
		for k := x[0] / partSize; k <= (x[1]-1)/partSize; k++ {
			d.pending[k] = time.Time{}
		}
	}
}

// missingLocked adds the parts the box does not have to the ones to send.
func (d *Draft) missingLocked() {
	for _, x := range d.dirty {
		for k := x[0] / partSize; k <= (x[1]-1)/partSize; k++ {
			if _, ok := d.pending[k]; ok || d.goesLocked(k) {
				continue
			}
			for _, y := range d.dirty.Within(k*partSize, (k+1)*partSize) {
				if d.sent.Gaps(y[0], y[1]).Len() > 0 {
					d.pending[k] = time.Time{}
					d.cursor = min(d.cursor, k)
				}
			}
		}
	}
}

// quietLocked reports whether the program has finished writing.
func (d *Draft) quietLocked() bool {
	return d.writers == 0 && time.Since(d.touched) > 250*time.Millisecond
}

// declaredLocked reports whether the final size is known. A program that sets
// the size first and then fills the file, as File Explorer does, tells us.
func (d *Draft) declaredLocked() bool { return d.quietLocked() || d.size > d.high }

// tellLocked is the size the box is told, -1 if a program is changing it. One
// that only has the file open is not.
func (d *Draft) tellLocked() int64 {
	if d.size != d.named {
		if d.named = -1; d.declaredLocked() {
			d.named = d.size
		}
	}
	return d.named
}

// pickLocked chooses the next part to send: first what somebody at the other
// end waits for, then the beginning and the end, where programs look first,
// then the rest in order.
func (d *Draft) pickLocked() (k int64, ok bool) {
	quiet := d.quietLocked()
	ready := func(k int64) bool {
		t, ok := d.pending[k]
		return ok && !d.goesLocked(k) && (quiet || time.Since(t) > 1500*time.Millisecond)
	}
	for _, k := range d.wanted {
		if ready(k) {
			return k, true
		}
	}
	last := (d.size - 1) / partSize
	if d.declaredLocked() {
		for _, k := range []int64{0, last, last - 1} {
			if k >= 0 && ready(k) {
				return k, true
			}
		}
	}
	for k = d.cursor; k <= last; k++ {
		if ready(k) {
			d.cursor = k
			return k, true
		}
		if _, waiting := d.pending[k]; waiting {
			return 0, false // keep the order, this one is ready in a moment
		}
	}
	return 0, false
}

func (d *Draft) goesLocked(k int64) bool {
	_, ok := d.flying[k]
	return ok
}

// laterLocked reports whether a part before k has not gone out yet.
func (d *Draft) laterLocked(k int64) bool {
	for c, out := range d.flying {
		if c < k && !out {
			return true
		}
	}
	for c := d.cursor; c < k; c++ {
		if _, ok := d.pending[c]; ok {
			return true
		}
	}
	return false
}

type sendResult struct {
	id  string
	k   int64
	err error
	n   int64
	u   wire.Upload
}

func (d *Draft) run() {
	defer d.o.wg.Done()
	ctx, cancel := context.WithCancel(d.o.ctx)
	defer cancel()
	results := make(chan sendResult, 12)
	flying := 0
	var pause time.Duration
	var failed time.Time
	heard := int64(-1)
	trouble := func(err error) {
		pause, failed = min(20*time.Second, max(400*time.Millisecond, pause*2)), time.Now()
		if heard = d.o.r.heard.Load(); errors.As(err, new(*Refused)) {
			heard = -1 // the line is fine
		}
		d.mu.Lock()
		d.trouble = err.Error()
		d.mu.Unlock()
	}
	fine := func() {
		pause = 0
		d.mu.Lock()
		d.trouble = ""
		d.mu.Unlock()
	}
	for ctx.Err() == nil {
		d.mu.Lock()
		if d.gone || d.landed {
			d.mu.Unlock()
			return
		}
		quiet := d.quietLocked()
		ready := quiet || time.Since(d.created) > 1500*time.Millisecond && d.high > 0
		known, idle, check := d.known, d.idle, d.check
		if !d.saving && (d.safe < d.edits && (quiet || time.Since(d.saved) > max(5*time.Second, 20*d.took)) || !d.noted.IsZero() && time.Since(d.noted) > time.Second) {
			// A slow disk may take minutes, and nobody needs to wait for that.
			d.saving = true
			d.o.wg.Add(1)
			go func() {
				defer d.o.wg.Done()
				select {
				case d.o.disk <- struct{}{}:
				case <-ctx.Done(): // Close does it
					return
				}
				start := time.Now()
				err := d.note(flushed)
				<-d.o.disk
				d.mu.Lock()
				d.saving, d.saved, d.took = false, time.Now(), time.Since(start)
				if err != nil {
					d.trouble = err.Error()
				}
				d.mu.Unlock()
			}()
		}
		d.mu.Unlock()
		wait := pause
		if heard >= 0 && heard != d.o.r.heard.Load() { // anything else has got through, so the line is there again
			wait = min(wait, time.Second)
		}
		now := time.Since(failed) >= wait
		if check && flying == 0 && now {
			if !d.slot(ctx, d.o.asks) {
				continue
			}
			done, err := d.ask(ctx)
			<-d.o.asks
			if done {
				return
			}
			if err != nil {
				trouble(err)
			}
			continue
		}
		if ready && now {
			if !known && !idle {
				if !d.slot(ctx, d.o.asks) {
					continue
				}
				err := d.announce(ctx)
				<-d.o.asks
				if err != nil {
					trouble(err)
				} else {
					fine()
				}
				continue
			}
			// Two more than the line takes, so the next one is there when it is
			// this file's turn, and two for what somebody waits for.
			most := int(min(6, d.o.window()/partSize)) + 2
			for flying < most+2 {
				d.mu.Lock()
				id, k, ok := d.id, int64(0), false
				if d.known && (flying < most || slices.ContainsFunc(d.wanted, func(k int64) bool { _, ok := d.pending[k]; return ok })) {
					k, ok = d.pickLocked()
				}
				var p *place
				if ok {
					delete(d.pending, k)
					d.flying[k] = false
					p = &place{d, k, min(partSize, d.size-k*partSize), make(chan struct{})}
				}
				d.mu.Unlock()
				if !ok {
					break
				}
				flying++
				d.o.lineUp(p) // here, so they go out in this order
				go func() { results <- d.send(ctx, id, p) }()
			}
			d.mu.Lock()
			whole, idle := flying == 0 && d.wholeLocked(), d.idle
			d.mu.Unlock()
			if whole {
				if !idle && !d.slot(ctx, d.o.ends) {
					continue
				}
				done, err := d.complete(ctx)
				if !idle {
					<-d.o.ends
				}
				if done {
					return
				}
				if err != nil {
					trouble(err)
				}
			}
		}
		select {
		case r := <-results:
			flying--
			d.mu.Lock()
			delete(d.flying, r.k)
			same := d.id == r.id
			d.mu.Unlock()
			if !same {
				break // that upload was given up; everything goes again
			}
			if r.err == nil {
				fine()
				if r.u.Waits != nil {
					d.o.waits(r.u.Waits)
				} else if r.u.ID != "" {
					d.want(r.u.Want)
				}
				d.mu.Lock()
				moved := r.u.Place != d.placeLocked()
				d.mu.Unlock()
				if moved {
					d.turn.Lock()
					d.follow(r.id, r.n, r.u.Place)
					d.turn.Unlock()
				}
				break
			}
			d.mu.Lock()
			binned := d.away && d.writers == 0
			d.mu.Unlock()
			if Is(r.err, wire.Gone) || Is(r.err, wire.NotFound) && binned {
				d.turn.Lock()
				d.ended(r.id)
				d.turn.Unlock()
				break
			}
			d.mu.Lock()
			if _, again := d.pending[r.k]; !again && r.k*partSize < d.size {
				d.pending[r.k] = time.Time{}
				d.cursor = min(d.cursor, r.k)
			}
			if Is(r.err, wire.NotFound) && d.known { // the box forgot this upload; start over
				d.known, d.sent, d.perhaps = false, nil, nil
				d.allPendingLocked()
			}
			d.mu.Unlock()
			if ctx.Err() == nil {
				trouble(r.err)
			}
		case <-d.signal:
		case <-time.After(120 * time.Millisecond):
		case <-ctx.Done():
		}
	}
}

// slot takes one of a few places, so that the box does not hear of thousands
// of files at the same time. It returns false when there may be something else
// to do first.
func (d *Draft) slot(ctx context.Context, places chan struct{}) bool {
	select {
	case places <- struct{}{}:
		return true
	case <-d.signal:
	case <-time.After(time.Second):
	case <-ctx.Done():
	}
	return false
}

// ask finds out what the box has of a file, after a restart or when the box
// did not answer.
func (d *Draft) ask(ctx context.Context) (done bool, err error) {
	d.turn.Lock()
	defer d.turn.Unlock()
	d.mu.Lock()
	id, n, binned, over := d.id, d.o.count.Add(1), d.away && d.writers == 0, d.gone || d.landed
	d.mu.Unlock()
	if over { // it was deleted while we waited for our turn
		return false, nil
	}
	a, err := d.o.r.Arrived(ctx, id, n)
	if Is(err, wire.Gone) || Is(err, wire.NotFound) && binned {
		d.ended(id)
		return false, nil
	}
	if err == nil {
		if a.Landed != nil { // it was complete, and we never heard
			return d.land(id, wire.Landed{Entry: *a.Landed, Place: a.Place}), nil
		}
		d.follow(id, n, a.Place)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.id != id {
		return false, nil
	}
	// A part can have got there just before the power went, and not have been
	// safe here. Then only the box knows of it, and it would be in the file
	// although nobody here sees it.
	end := d.size
	if d.writing {
		end = math.MaxInt64 // the file may be getting longer just now, see touchLocked
	}
	unknown := slices.ContainsFunc(a.Parts, func(x [2]int64) bool { return d.dirty.Gaps(x[0], min(x[1], end)).Len() > 0 })
	if d.asked && d.least < d.asSize || unknown || d.blind && (err == nil || Is(err, wire.NotFound)) {
		d.againLocked() // what the box has beyond that must not come back
		return false, nil
	}
	if Is(err, wire.NotFound) {
		d.known, d.sent, d.perhaps, err = false, nil, nil, nil
		d.allPendingLocked()
	} else if err == nil {
		d.sent = a.Parts
		for _, x := range a.Parts {
			d.perhaps.Add(x[0], x[1])
		}
		for k, t := range d.pending {
			if t.IsZero() { // not written since; after a restart that is everything
				delete(d.pending, k)
			}
		}
		for _, x := range d.fresh {
			d.repeatLocked(x)
		}
		d.missingLocked()
	}
	if err == nil {
		d.check, d.asked, d.found, d.fresh = false, false, false, nil
	}
	return false, err
}

func (d *Draft) repeatLocked(x [2]int64) {
	for k := x[0] / partSize; k <= (x[1]-1)/partSize; k++ {
		if _, ok := d.pending[k]; !ok {
			d.pending[k] = d.touched
			d.cursor = min(d.cursor, k)
		}
	}
}

// waits hears what the others wait for, of all files here.
func (o *Outbox) waits(all []wire.Wait) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(all) == 0 && !o.waited {
		return
	}
	o.waited = len(all) > 0
	for _, d := range o.drafts {
		d.mu.Lock()
		id := d.id
		d.mu.Unlock()
		var parts [][2]int64
		if i := slices.IndexFunc(all, func(x wire.Wait) bool { return x.ID == id }); i >= 0 {
			parts = all[i].Want
		}
		d.want(parts)
	}
}

func (d *Draft) want(parts [][2]int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.wanted = d.wanted[:0]
	for _, x := range parts {
		k := x[0] / partSize
		// What is read is usually read on from there.
		d.wanted = append(d.wanted, k, k+1)
	}
	if len(parts) > 0 {
		d.poke()
	}
}

func (d *Draft) announce(ctx context.Context) error {
	d.mu.Lock()
	noted := d.sureID == d.id
	d.mu.Unlock()
	if !noted {
		// Otherwise nobody would go on with it or end it after a power cut, and
		// the others would see half a file in place of the older one. A slow
		// disk may take seconds, so this comes before the turn: whoever renames
		// the file does not have to wait for it.
		if err := d.note(sure); err != nil {
			return err
		}
	}
	d.turn.Lock()
	defer d.turn.Unlock()
	d.mu.Lock()
	if d.gone || d.sureID != d.id { // it has begun again meanwhile
		d.mu.Unlock()
		return nil
	}
	d.told = true
	id, p, mtime, replace, size, over, from, n := d.id, d.path, d.mtime, d.replace, d.tellLocked(), d.over, "", d.o.count.Add(1)
	if d.base != nil && d.keep > 0 {
		from = d.base.Ver
	}
	d.mu.Unlock()
	u, err := d.o.r.New(ctx, id, p, size, mtime, replace, over, from)
	if Is(err, wire.NotFound) { // somebody removed the folder
		d.o.folders(ctx, path.Dir(p))
	}
	if Is(err, wire.Gone) {
		d.ended(id)
		return nil
	}
	if taken(err) {
		// Somebody else has put a file with this name there in the meantime.
		// Keep both, as "name (Raj).mov".
		return d.o.aside(d)
	}
	if err != nil {
		return err
	}
	d.mu.Lock()
	if d.id == id {
		d.known = true
	}
	if d.safeID == id {
		d.dropFormerLocked()
	}
	d.mu.Unlock()
	d.follow(id, n, u.Place)
	return nil
}

func (d *Draft) send(ctx context.Context, id string, p *place) sendResult {
	o, k := d.o, p.k
	defer o.through(p)
	select {
	case <-p.now:
	case <-ctx.Done():
		return sendResult{id: id, k: k, err: ctx.Err()}
	}
	d.mu.Lock()
	if d.id != id {
		d.mu.Unlock()
		return sendResult{id: id, k: k}
	}
	d.flying[k] = true
	if _, again := d.pending[k]; again && !d.writing { // changed while it waited, and that goes out now
		delete(d.pending, k)
	}
	parts := d.dirty.Within(k*partSize, min((k+1)*partSize, d.size))
	f, holes := d.f, d.laterLocked(k) || len(d.dirty) > 1 || len(d.dirty) == 1 && d.dirty[0][0] > 0
	for _, x := range parts {
		d.perhaps.Add(x[0], x[1])
	}
	d.mu.Unlock()
	r := sendResult{id: id, k: k}
	for _, x := range parts {
		n := x[1] - x[0]
		o.mu.Lock()
		o.flying += n
		o.mu.Unlock()
		d.mu.Lock()
		size, number := d.tellLocked(), o.count.Add(1)
		d.mu.Unlock()
		u, err := o.r.Send(ctx, id, number, x[0], size, holes, io.NewSectionReader(f, x[0], n))
		o.mu.Lock()
		o.flying -= n
		if err == nil {
			o.up.got(n, o.flying)
			o.sentUp += n
		}
		if o.flying == 0 {
			o.up.idle()
		}
		o.mu.Unlock()
		if err != nil {
			return sendResult{id: id, k: k, err: err}
		}
		d.mu.Lock()
		if d.id == id {
			d.sent.Add(x[0], x[1])
		}
		d.mu.Unlock()
		r.n, r.u = number, u
	}
	return r
}

// place is a part that waits until there is room on the line.
type place struct {
	d   *Draft
	k   int64
	n   int64
	now chan struct{}
}

// lineUp puts a part into the queue. through has to be called when it has gone
// out, or will not.
func (o *Outbox) lineUp(p *place) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.queue = append(o.queue, p)
	o.nextLocked()
}

func (o *Outbox) through(p *place) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if i := slices.Index(o.queue, p); i >= 0 {
		o.queue = slices.Delete(o.queue, i, i+1)
	} else {
		o.going--
		o.taken -= p.n
	}
	o.nextLocked()
}

// nextLocked lets parts go out while there is room on the line. The file that
// is complete soonest comes first, so a small one does not wait for the big
// ones, and of many big ones the first is complete long before the last. What
// somebody waits for goes before that, so a colleague can open any of a hundred
// films that are being copied in. But every fourth part is another one, and
// nothing stands still while they watch it.
func (o *Outbox) nextLocked() {
	for len(o.queue) > 0 && o.going < 8 {
		best, left, waited := -1, 0, false
		for i, p := range o.queue {
			p.d.mu.Lock()
			l, w := len(p.d.pending)+len(p.d.flying), o.urgent < 3 && slices.Contains(p.d.wanted, p.k)
			p.d.mu.Unlock()
			if best < 0 || w && !waited || w == waited && l < left {
				best, left, waited = i, l, w
			}
		}
		p := o.queue[best]
		if o.going > 0 && o.taken+p.n > o.windowLocked() {
			return
		}
		o.queue = slices.Delete(o.queue, best, best+1)
		o.going++
		o.taken += p.n
		if waited {
			o.urgent++
		} else {
			o.urgent = 0
		}
		close(p.now)
	}
}

func (o *Outbox) window() int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.windowLocked()
}

// windowLocked is how many bytes of all files may be on their way at the same
// time: half a second's worth. Less would leave the line empty now and then,
// and whatever is in front of a part that somebody waits for makes them wait.
func (o *Outbox) windowLocked() int64 {
	return max(2*partSize, min(8*partSize, int64(o.up.rate/2)))
}

// wholeLocked reports whether nothing is left to send. A program that keeps a
// file open and changes it now and then is not waited for for ever.
func (d *Draft) wholeLocked() bool {
	calm := d.quietLocked() || d.base != nil && time.Since(d.touched) > stillWait
	return calm && !d.writing && len(d.pending) == 0 && !d.gone && !d.landed && (d.known || d.idle)
}

// complete tells the box that this is all.
func (d *Draft) complete(ctx context.Context) (done bool, err error) {
	var later []*bool
	d.mu.Lock()
	if !d.idle && d.wholeLocked() {
		later = d.notLaterLocked()
	}
	d.mu.Unlock()
	if len(later) > 0 {
		// What is written down about it is older than what goes to the box now.
		// This comes before the turn, as in announce.
		err := d.note(sure)
		if err != nil {
			d.mu.Lock()
			for _, x := range later {
				*x = true
			}
			d.mu.Unlock()
		}
		d.poke()
		return false, err
	}
	d.turn.Lock()
	defer d.turn.Unlock()
	d.mu.Lock()
	if !d.wholeLocked() || !d.idle && d.later { // a program has changed it meanwhile
		d.mu.Unlock()
		return false, nil
	}
	if d.idle {
		id, e := d.id, wire.Landed{Entry: d.entry, Place: d.placeLocked()}
		d.mu.Unlock()
		return d.land(id, e), nil
	}
	d.asked, d.asSize, d.asTime, d.least, d.fresh = true, d.size, d.mtime, d.size, nil
	id, p, size, mtime, have, keep, base := d.id, d.path, d.size, d.mtime, d.sent.Within(0, d.size).Len(), d.keep, ""
	if d.base == nil {
		keep = 0
	} else {
		base = d.base.Ver
	}
	d.mu.Unlock()
	l, err := d.o.r.Done(ctx, id, d.o.count.Add(1), p, size, mtime, have, keep, base)
	if taken(err) {
		return false, d.o.aside(d)
	}
	if Is(err, wire.Gone) {
		d.ended(id)
		return false, nil
	}
	if err != nil {
		d.mu.Lock()
		d.check = true // it may be complete although we got no answer
		d.mu.Unlock()
		return false, err
	}
	return d.land(id, l), nil
}

func (d *Draft) placeLocked() wire.Place {
	if d.away {
		return wire.Place{Away: true}
	}
	return wire.Place{Path: d.path}
}

// follow keeps a draft where the box has it, because somebody else may have
// moved it. n is the number of the request that was answered. The caller holds
// turn.
func (d *Draft) follow(id string, n int64, at wire.Place) {
	o := d.o
	o.mu.Lock()
	defer o.mu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.id != id || n < d.placed || d.gone || d.landed || at.Path == "" && !at.Away {
		return
	}
	was := d.away
	d.placed, d.away = n, at.Away
	if d.key == d.hidden() && !was && !at.Away {
		d.path = at.Path // it stays hidden; see hide
		d.edits++
		return
	}
	from, to, key := "", "", fold(at.Path)
	if d.key != d.hidden() {
		from = d.path
	}
	if at.Away {
		if d.writers > 0 {
			return // a program still has it open, so it stays visible here
		}
		key, d.again = d.hidden(), false
	} else {
		to = at.Path
	}
	if from == to {
		return
	}
	if x := o.drafts[key]; x != nil && x != d || fold(from) != key && o.t.Vacant(to) {
		key = d.hidden() // another one of ours is there, or will be in a moment
	}
	if to != "" {
		d.path, d.strange = to, d.strange || fold(from) != fold(to)
		d.edits++
	}
	o.putLocked(d, key)
	o.elsewhere(from, to)
}

// ended is called when the box says that an upload is over: somebody who saw
// the file has deleted or replaced it. The caller holds turn.
func (d *Draft) ended(id string) {
	o := d.o
	o.mu.Lock()
	d.mu.Lock()
	if d.id != id || d.gone || d.landed {
		d.mu.Unlock()
		o.mu.Unlock()
		return
	}
	if (d.key != d.hidden() || !d.away) && (d.writers > 0 || d.again || d.changedLocked()) {
		// A program here has worked on it since. That must not get lost, so it
		// comes again as a new file.
		d.newLocked()
		d.fresh = nil
		d.allPendingLocked()
		if o.drafts[fold(d.path)] == nil {
			o.putLocked(d, fold(d.path))
		}
		d.mu.Unlock()
		o.mu.Unlock()
		return
	}
	p, shown := d.path, d.key != d.hidden()
	o.putLocked(d, "")
	d.told = false // nothing is left there to give up
	d.mu.Unlock()
	o.mu.Unlock()
	o.t.Gone(id)
	d.giveUp()
	if shown {
		o.elsewhere(p, "")
		o.tell(Event{Deleted, p, ""})
	}
}

// changedLocked reports whether a program has changed the file since the box was
// told that this is all.
func (d *Draft) changedLocked() bool {
	return len(d.fresh) > 0 || !d.idle && d.asked && (d.size != d.asSize || d.least < d.asSize)
}

// land turns the draft into a normal file on the box. If a program has changed
// it since, or may still do so, the draft goes on as a change of that file.
func (d *Draft) land(id string, l wire.Landed) (done bool) {
	o, e := d.o, l.Entry
	d.mu.Lock()
	idle, safe := d.idle, d.safe == d.edits
	d.mu.Unlock()
	if !idle { // or it landed long ago, and somebody may have changed it since
		d.follow(id, o.count.Add(1), l.Place)
		o.mu.Lock()
		d.mu.Lock()
		ours := d.key != d.hidden() && !d.strange
		d.mu.Unlock()
		o.mu.Unlock()
		if l.Path != "" && ours {
			o.t.Put(path.Dir(l.Path), e)
		} else if l.Path != "" {
			o.t.Again(o.ctx, path.Dir(l.Path)) // a program here may be about to put another one there
		}
	}
	o.mu.Lock()
	d.mu.Lock()
	d.dropFormerLocked() // somebody may have moved an older one, and nobody will ever send the rest of that
	p, shown := d.path, d.key != d.hidden()
	d.of.at = &Info{p, e}
	if !idle && l.Path != "" && shown && !d.strange {
		o.sawLocked(l.Path, fileOf(l.Path, e))
	}
	if d.found && d.later {
		// A program has changed what was left here before the box said that it
		// has all of it. So what that program has seen counts, also where the
		// box has something newer.
		d.againLocked()
		d.mu.Unlock()
		o.mu.Unlock()
		o.remember()
		return false
	}
	changed := d.changedLocked()
	if d.writers > 0 || changed {
		d.base, d.keep = &File{Path: p, Ver: e.Ver, Size: e.Size}, min(d.least, e.Size)
		d.firm, d.next = d.firm.on(d.base), d.next.on(d.base)
		if !changed {
			d.keep, d.pending = e.Size, map[int64]time.Time{}
			if d.found { // what is left here can be older
				d.dirty, d.size, d.high, d.mtime, d.asTime, d.stale = nil, e.Size, e.Size, e.MTime, e.MTime, true
			}
		}
		d.over, d.replace, d.entry, d.idle, d.apart = e.Ver, true, e, !changed, false
		d.newLocked()
		d.behind = true
		for _, x := range d.fresh {
			d.repeatLocked(x)
		}
		d.fresh = nil
		d.mu.Unlock()
		o.mu.Unlock()
		o.remember() // as long as there is only the older note, this happens again after a start
		return false
	}
	o.putLocked(d, "")
	size, mtime, retime := d.size, d.mtime, d.mtime != d.asTime && d.timeSet && !d.away
	d.landed, d.entry = true, e
	stay := d.stay
	if stay {
		o.c.stay(p, e.Ver)
	}
	whole := !d.stale && size == e.Size && (d.base == nil || d.keep == 0 || len(d.dirty.Gaps(0, d.size)) == 0)
	f := d.f
	d.f = nil
	d.mu.Unlock()
	o.mu.Unlock()
	if now, there := o.t.Known(p); shown && (!there || now.Ver != e.Ver) {
		o.elsewhere(p, "") // it is not there any more, or somebody has changed it
	}
	if retime {
		if e, err := o.r.SetTime(o.ctx, p, e.Ver, mtime); err == nil {
			o.t.Put(path.Dir(p), e)
		}
	}
	if fi, err := f.Stat(); whole && err == nil && fi.Size() < size {
		whole = f.Truncate(size) == nil // the end was never written and reads as zeros
	}
	if whole {
		o.c.Adopt(e.Ver, f, size, safe)
	} else {
		f.Close()
		remove(f.Name())
	}
	o.remember() // as long as there is a note, all of this happens again after a start
	if stay {
		o.c.save()
		flush(filepath.Join(o.c.dir, "index")) // from now on nothing else says that it is needed here
	}
	d.forget()
	return true
}

// errDone says that a draft became a normal file on the box a moment ago.
var errDone = errors.New("this file is complete")

// folders makes a folder on the box again, with everything above it.
func (o *Outbox) folders(ctx context.Context, dir string) {
	if dir == "/" {
		return
	}
	if _, err := o.r.Mkdir(ctx, dir); Is(err, wire.NotFound) {
		o.folders(ctx, path.Dir(dir))
		o.r.Mkdir(ctx, dir)
	}
}

// taken reports whether a name belongs to somebody else's file by now.
func taken(err error) bool {
	return Is(err, wire.Exists) || Is(err, wire.NotYours) || Is(err, wire.Changed) || Is(err, wire.Long)
}

// saw remembers which version of a file programs here read or wrote last.
// Replacing or deleting any other version would undo somebody else's work.
func (o *Outbox) saw(p string, f *File) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sawLocked(p, f)
}

func (o *Outbox) sawLocked(p string, f *File) {
	if len(o.seen) > 20000 {
		clear(o.seen)
		o.forgot = true
	}
	k := fold(p)
	if was := o.seen[k]; was == nil || *was != *f || o.sides[k] != nil {
		o.learnLocked(k)
	}
	o.seen[k] = f
	delete(o.sides, k)
}

// sawMove keeps what was seen with a file or folder that this computer renames
// or, if to is empty, deletes.
func (o *Outbox) sawMove(from, to string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	f, t := fold(from), fold(to)
	below := func(k, dir string) bool { return dir != "" && strings.HasPrefix(k, dir+"/") }
	moved := map[string]*File{}
	for k, x := range o.seen {
		if k == f || below(k, f) {
			if t != "" {
				y := *x
				y.Path = to + x.Path[len(from):]
				moved[t+k[len(f):]] = &y
			}
			delete(o.seen, k)
			o.learnLocked(k)
		} else if k == t || below(k, t) {
			delete(o.seen, k)
			o.learnLocked(k)
		}
	}
	for k, x := range moved {
		o.seen[k] = x
		o.learnLocked(k)
	}
	for k, x := range o.sides {
		if below(k, f) || below(k, t) {
			delete(o.sides, k)
			o.learnLocked(k)
		} else if k == f && t == "" {
			x.until = time.Now().Add(vacancy) // unless a new file comes there now
			o.learnLocked(k)
		}
	}
}

// lastSeen is the version that programs here take for the one at p. If no
// program has read it, f is nil, and it is the one in the list.
func (o *Outbox) lastSeen(p string, now wire.Entry) (ver string, f *File) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if f = o.sideLocked(p); f == nil {
		f = o.seen[fold(p)]
	}
	if f == nil || f.Arriving && wire.SameSave(f.Ver, now.Ver) { // it is complete by now
		return now.Ver, f
	}
	return wire.Both(f.Ver, f.Maybe), f
}

// unsure is for when the box was asked to put a version of ours to p, and its
// answer got lost.
func (o *Outbox) unsure(p, ver string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if f := o.seen[fold(p)]; f != nil {
		g := *f
		g.Maybe = ver
		o.seen[fold(p)] = &g
		o.learnLocked(fold(p))
	}
}

// side is a file of ours that got another name, because somebody else's was
// in its place. Programs here go on saving it under the old name, and mean
// this one, until they read the other one.
type side struct {
	File
	until time.Time // set when they have deleted what is in its place
}

func (o *Outbox) asideLocked(p, to, ver string) {
	if d := o.drafts[fold(to)]; d != nil {
		ver = wire.Mine(d.id)
	} else if f := o.seen[fold(to)]; f != nil {
		ver = f.Ver
	}
	if ver == "" { // a folder
		return
	}
	o.sides[fold(p)] = &side{File: File{Path: to, Ver: ver}}
	o.learnLocked(fold(p))
}

// meant is what a new file replaces in the eyes of a program that has just
// moved the older one away: the one of ours that was put aside.
func (o *Outbox) meant(p string, class int) string {
	if class != wire.Waiting || !o.t.Vacant(p) {
		return ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if f := o.sideLocked(p); f != nil {
		return f.Ver
	}
	return ""
}

func (o *Outbox) sideLocked(p string) *File {
	x := o.sides[fold(p)]
	if x == nil || !x.until.IsZero() && time.Now().After(x.until) {
		return nil
	}
	return &x.File
}

// whole copies what still shows through from the older version, so the draft
// does not need it any more.
func (o *Outbox) whole(d *Draft) error {
	d.mu.Lock()
	base, gaps := d.base, d.dirty.Gaps(0, min(d.keep, d.size))
	d.mu.Unlock()
	if base == nil {
		return nil
	}
	buf := make([]byte, partSize)
	for _, g := range gaps {
		for at := g[0]; at < g[1]; {
			n := min(int64(len(buf)), g[1]-at)
			ctx, cancel := context.WithTimeout(o.ctx, time.Minute)
			_, err := o.c.Read(ctx, base, buf[:n], at)
			cancel()
			if err != nil {
				return err
			}
			if err := d.fill(buf[:n], at); err != nil {
				return err
			}
			at += n
		}
	}
	d.mu.Lock()
	d.base, d.keep = nil, 0
	d.mu.Unlock()
	return nil
}

// fill writes a part of the older version wherever no program has written.
func (d *Draft) fill(p []byte, at int64) error {
	d.data.Lock()
	defer d.data.Unlock()
	d.mu.Lock()
	f, gaps := d.f, d.dirty.Gaps(at, min(at+int64(len(p)), d.keep))
	d.mu.Unlock()
	if f == nil {
		return os.ErrClosed
	}
	for _, x := range gaps {
		if _, err := f.WriteAt(p[x[0]-at:x[1]-at], x[0]); err != nil {
			return err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, x := range gaps {
		d.dirty.Add(x[0], x[1])
		d.high = max(d.high, x[1])
	}
	return nil
}

// aside gives a file another name because the one it had is taken. The box keeps
// the version that this one changes, and makes it from that. If it cannot do that
// either, what is left of that version comes from this computer.
func (o *Outbox) aside(d *Draft) error {
	d.mu.Lock()
	refused := d.apart && d.base != nil
	d.mu.Unlock()
	if refused { // the box does not have the version any more that this one was to be made from
		err := o.whole(d)
		if Is(err, wire.NotFound) || Is(err, wire.Changed) {
			// Somebody has deleted the version a program here was changing.
			// The changed parts alone are nothing.
			d.mu.Lock()
			p := d.path
			d.mu.Unlock()
			o.take(d)
			d.giveUp()
			o.elsewhere(p, "")
			o.tell(Event{Deleted, p, ""})
			return nil
		}
		if err != nil {
			return err
		}
		d.mu.Lock() // it can keep its name
		defer d.mu.Unlock()
		d.againLocked()
		return nil
	}
	d.mu.Lock()
	p, seen := d.path, d.over
	d.mu.Unlock()
	to, over, err := o.asideName(p, seen)
	if err != nil {
		return err
	}
	o.mu.Lock()
	d.mu.Lock()
	d.againLocked()
	ours := d.key != d.hidden() && !d.strange
	d.path, d.over, d.replace, d.strange, d.apart = to, over, over != "", false, true
	d.away, d.placed = false, o.count.Add(1)
	o.putLocked(d, fold(to))
	if ours {
		o.asideLocked(p, to, "")
	}
	d.mu.Unlock()
	o.mu.Unlock()
	o.t.Occupy(p)
	o.elsewhere(p, to)
	o.tell(Event{Aside, p, to})
	return nil
}

// asideName finds a free name like "scene (Raj).aep". If the file was meant to
// replace one that was put aside before, it can do that, and over is the
// version of that one.
func (o *Outbox) asideName(p, seen string) (to, over string, err error) {
	o.mu.Lock()
	f := o.sideLocked(p)
	o.mu.Unlock()
	if f != nil && o.At(f.Path) == nil {
		if e, ok := o.t.Known(f.Path); ok && e.Added && !e.Arriving && wire.Seen(seen, e.Ver) {
			return f.Path, e.Ver, nil
		}
	}
	dir, name := path.Split(p)
	ext := path.Ext(name)
	if len(ext) > 20 {
		ext = ""
	}
	stem := strings.TrimSuffix(name, ext)
	who := strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"/\|?*`, r) || r < 32 {
			return -1
		}
		return r
	}, o.me)
	if who == "" {
		who = "copy"
	}
	if r := []rune(who); len(r) > 40 {
		who = strings.TrimSpace(string(r[:40]))
	}
	if i := strings.LastIndex(stem, " ("+who); i > 0 && strings.HasSuffix(stem, ")") {
		n := strings.TrimPrefix(stem[i+2+len(who):len(stem)-1], " ")
		if _, err := strconv.Atoi(n); n == "" || err == nil {
			stem = stem[:i] // so "scene (Raj).aep" gets the name "scene (Raj 2).aep"
		}
	}
	for i := 1; i < 1000; i++ {
		tag := " (" + who + ")" + ext
		if i > 1 {
			tag = fmt.Sprintf(" (%s %d)%s", who, i, ext)
		}
		for !o.t.fits(stem + tag) {
			_, n := utf8.DecodeLastRuneInString(stem)
			stem = stem[:len(stem)-n]
		}
		to := dir + stem + tag
		if o.At(to) != nil {
			continue
		}
		if _, _, err := o.t.Find(o.ctx, to); err == nil {
			continue
		}
		return to, "", nil
	}
	return "", "", errors.New("there are too many files with this name")
}

// Move renames a file that is on its way out. over names what is known of the
// file it replaces, if there is one. Another file on its way to the same place
// must have been held, and is given up by the caller.
//
// What is visible here is this file. If the box has a newer one of somebody
// else in its place, that one is not what is being renamed.
func (o *Outbox) Move(ctx context.Context, d *Draft, to, over string, replace, quiet bool) (from string, err error) {
	if err := d.turn.within(ctx); err != nil {
		return d.info().Path, err
	}
	defer d.turn.Unlock()
	d.mu.Lock()
	from = d.path // it may have been put aside this very moment
	done, seen := d.landed || d.gone, d.seenLocked()
	d.mu.Unlock()
	if done {
		return from, errDone
	}
	var there wire.Entry
	if seen != "" {
		// If the box has an older version, that one moves too, and we replace
		// it in its new place.
		there, err = o.r.Move(ctx, Moving{from, to, seen, over, replace, true, quiet})
		if Is(err, wire.NotFound) || Is(err, wire.Newer) {
			// The box has nothing of it, or only what somebody else has put
			// there since. So it starts over in the new place, and does not
			// replace what somebody else may have moved there.
			err = nil
			d.mu.Lock()
			d.over = ""
			d.againLocked()
			d.mu.Unlock()
		}
		if err != nil {
			if no := (*Refused)(nil); !errors.As(err, &no) {
				o.unsure(to, seen)
			}
			return from, err
		}
	}
	o.mu.Lock()
	d.mu.Lock()
	d.path, d.over = to, wire.Both(d.over, over)
	d.replace = replace || d.over != ""
	d.away, d.strange, d.placed = false, false, o.count.Add(1)
	d.edits++
	// Whoever puts a file in its place has finished writing it. Until the box
	// hears of it, others see that the older one has gone.
	d.touched = d.touched.Add(-time.Second)
	o.putLocked(d, fold(to))
	d.mu.Unlock()
	o.mu.Unlock()
	if there.Name != "" {
		o.t.Put(path.Dir(to), there) // or what was there comes back when this one is complete
	}
	o.c.moved(from, to, "")              // before it can be complete, and has to stay as a normal file
	o.soon(ctx, func() { d.note(sure) }) // before the program hears that it is done, and before what was there goes
	d.poke()
	return from, nil
}

// Hold keeps a file from being completed on the box until Release. It returns
// false if that has already happened.
func (d *Draft) Hold(ctx context.Context) (bool, error) {
	if err := d.turn.within(ctx); err != nil {
		return false, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.landed || d.gone {
		d.turn.Unlock()
		return false, nil
	}
	return true, nil
}

func (d *Draft) Release() { d.turn.Unlock() }

// MoveDir renames a folder with everything in it that is on its way out.
func (o *Outbox) MoveDir(ctx context.Context, from, to string, rename func() error) error {
	inside := o.In(from, true)
	slices.SortFunc(inside, func(a, b *Draft) int { return strings.Compare(a.file, b.file) })
	for _, d := range inside {
		if err := d.turn.within(ctx); err != nil {
			return err
		}
		defer d.turn.Unlock()
	}
	if err := rename(); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	k := fold(from) + "/"
	for p, d := range o.drafts {
		if strings.HasPrefix(p, k) {
			d.mu.Lock()
			d.path = to + d.path[len(from):]
			d.placed = o.count.Add(1)
			d.edits++
			o.putLocked(d, fold(d.path))
			d.mu.Unlock()
		}
	}
	return nil
}

// seen names what this computer knows of the file in the place of a draft: what
// it replaces, and itself if the box has heard of it.
func (d *Draft) seen() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.seenLocked()
}

func (d *Draft) seenLocked() string {
	if d.told {
		return wire.Both(d.over, wire.Mine(d.id))
	}
	return d.over
}

// take removes a draft from the list.
func (o *Outbox) take(d *Draft) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.putLocked(d, "")
}

// giveUp deletes a draft that is held.
func (d *Draft) giveUp() {
	d.mu.Lock()
	if d.gone || d.landed {
		d.mu.Unlock()
		return
	}
	d.gone = true
	d.dropFormerLocked()
	told, id, f := d.told, d.id, d.f
	d.f = nil
	d.mu.Unlock()
	f.Close()
	remove(filepath.Join(d.o.dir, d.file+".data"))
	if told {
		// The notes stay until the box has heard of it. Otherwise nobody would
		// tell it after a power cut, and half a file would stay there.
		d.o.t.Gone(id)
		d.o.end(id, given, d.forget)
	} else {
		d.forget()
	}
	d.poke()
}

// How a note is written:
const (
	passing = iota // a power cut may take it away
	quick          // the same, but it is not to stay like that for long
	sure           // a power cut does not take it away
	flushed        // nor what programs have written so far
	ending         // like passing, but the app ends in good order now, and so this computer will make all of it safe
)

// note writes down what we know about the draft.
func (d *Draft) note(how int) error {
	var edits int64
	if how == flushed {
		// First the content, and then a note that knows of it. Another one can be
		// written in between, and the newest one counts.
		d.flushing.Lock()
		defer d.flushing.Unlock()
		d.mu.Lock()
		if d.gone || d.landed || d.safe == d.edits && d.noted.IsZero() { // or all of it has just been made safe
			d.mu.Unlock()
			return nil
		}
		edits, d.next = d.edits, d.shapeLocked()
		d.mu.Unlock()
		err := flush(filepath.Join(d.o.dir, d.file+".data"))
		d.mu.Lock()
		if err == nil {
			d.firm = d.next
		}
		d.next = nil
		over := d.gone || d.landed
		d.mu.Unlock()
		if err != nil && !over {
			return err
		}
	}
	d.mu.Lock()
	if d.gone || d.landed {
		d.mu.Unlock()
		return nil
	}
	d.numbers++
	n, id, all := d.numbers, d.id, d.edits
	x := savedDraft{d.file, d.id, d.path, d.mtime, d.over, d.replace, d.rewrote, d.former, n, d.o.count.Load(), d.o.run, d.firm, d.shapeLocked(), d.stale, d.found, d.stay}
	switch {
	case d.idle:
		x.Firm, x.Now = nil, nil // the box has it exactly like this
	case how == ending:
		x.Firm, x.Now = x.Now, nil
	}
	b, err := json.Marshal(x)
	d.mu.Unlock()
	if err == nil {
		err = d.write(b, n, how == sure || how == flushed)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil || d.gone || d.landed {
		if d.gone || d.landed {
			err = nil
		}
		return err
	}
	d.safe, d.jotted = max(d.safe, edits), max(d.jotted, all)
	if id == d.id {
		d.behind = false
	}
	switch {
	case how == passing:
	case how != flushed:
		d.noted = time.Now()
	case n == d.numbers:
		d.noted = time.Time{}
	}
	if how == sure || how == flushed {
		d.sureID = id
	}
	if how == flushed && id == d.id {
		if d.safeID = id; d.known {
			d.dropFormerLocked()
		}
	}
	return nil
}

// note is something we have written down about a draft. Each one is a file of
// its own, because Windows does not replace one that somebody else has open,
// such as a virus scanner. The newest that is whole counts.
type note struct {
	n    int64
	sure bool // it outlives a power cut
	name string
}

// write notes b, unless something newer is written already.
func (d *Draft) write(b []byte, n int64, sure bool) error {
	kind := "now"
	if sure {
		kind = "json"
	}
	x := note{n, sure, filepath.Join(d.o.dir, fmt.Sprintf("%s.%d.%s", d.file, n, kind))}
	f, err := os.OpenFile(x.name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil && sure {
		err = flushNote(f)
	}
	if e := f.Close(); err == nil {
		err = e
	}
	d.paper.Lock()
	defer d.paper.Unlock()
	if err != nil || d.forgotten || slices.ContainsFunc(d.notes, func(y note) bool { return y.n > n && (y.sure || !sure) }) {
		remove(x.name)
		return err
	}
	d.notes = append(slices.DeleteFunc(d.notes, func(y note) bool {
		older := y.n < n && (sure || !y.sure)
		if older {
			remove(y.name)
		}
		return older
	}), x)
	return nil
}

func (d *Draft) forget() {
	d.paper.Lock()
	defer d.paper.Unlock()
	for _, x := range d.notes {
		remove(x.name)
	}
	d.notes, d.forgotten = nil, true
}

// remove deletes a file for good. Windows does not allow that while somebody
// has it open, such as a virus scanner, or we ourselves to make it safe on the
// disk. So it goes on trying for some hours, and after that the next start of
// the app does it. Only for names that never come back.
func remove(name string) { removeSoon(name, 50*time.Millisecond) }

var unlink = os.Remove // tests look at when it is called

func removeSoon(name string, pause time.Duration) {
	if err := unlink(name); err != nil && !errors.Is(err, fs.ErrNotExist) && pause < 2*time.Hour {
		time.AfterFunc(pause, func() { removeSoon(name, 2*pause) })
	}
}

// flush makes a file safe on this computer's disk. It opens the file once
// more, because Windows does one thing at a time with an open file, and
// sending it need not wait for the disk. Tests look at when it is called.
var flush = func(name string) error {
	f, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

// flushNote is the same for a note that has just been written.
var flushNote = (*os.File).Sync

// Sending describes the outbox for the status window.
type Sending struct {
	Files   int
	Held    int   // so many of them have to wait for the next start; see reload
	Left    int64 // bytes still to send
	Rate    float64
	Trouble string
	Names   []string
}

func (o *Outbox) Sending() Sending {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := Sending{Files: o.held, Held: o.held, Rate: o.up.rate}
	for _, d := range o.drafts {
		d.mu.Lock()
		if !d.idle && (d.high > 0 || d.writers == 0) {
			s.Files++
			s.Left += max(0, d.dirty.Len()-d.sent.Within(0, d.size).Len())
			s.Names = append(s.Names, path.Base(d.path))
			if d.trouble != "" {
				s.Trouble = d.trouble
			}
		}
		d.mu.Unlock()
	}
	return s
}

// Wait returns when everything has gone out, or when ctx ends.
func (o *Outbox) Wait(ctx context.Context) error {
	for {
		o.mu.Lock()
		n := len(o.drafts)
		o.mu.Unlock()
		if n == 0 {
			return nil
		}
		select {
		case <-time.After(20 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Close stops sending. What has not gone out continues at the next start.
func (o *Outbox) Close() {
	o.mu.Lock()
	all := slices.Collect(maps.Values(o.drafts))
	o.mu.Unlock()
	settled := make(chan struct{})
	go func() {
		defer close(settled)
		var wg sync.WaitGroup
		places := make(chan struct{}, 8)
		for _, d := range all {
			places <- struct{}{}
			wg.Go(func() {
				d.settle(flushed)
				<-places
			})
		}
		wg.Wait()
	}()
	// Windows does not wait for long when it shuts down. What takes longer gets
	// a note that is right if this computer makes the rest safe itself.
	select {
	case <-settled:
	case <-time.After(2 * time.Second):
		for _, d := range all {
			d.settle(ending)
		}
	}
	o.remember()
	o.wg.Wait() // ctx has ended
	o.remember()
	if o.memory.f != nil {
		o.memory.f.Close()
	}
	<-settled
	o.mu.Lock()
	defer o.mu.Unlock()
	safe := o.held == 0 // nobody has looked at those since the last start
	for _, d := range o.drafts {
		d.settle(flushed)
		d.mu.Lock()
		safe = safe && d.safe == d.edits && d.noted.IsZero()
		if d.f != nil {
			d.f.Close()
		}
		d.mu.Unlock()
	}
	if safe {
		o.ending()
	}
}

// ending writes down that the app has ended in good order: all of what its
// notes say is here, and the box has nothing newer.
func (o *Outbox) ending() {
	f, err := os.Create(filepath.Join(o.dir, "ended"))
	if err != nil {
		return
	}
	defer f.Close()
	if _, err = fmt.Fprint(f, o.count.Load()); err == nil {
		flushNote(f)
	}
}

// ended returns the highest count that notes from before such an end have. That
// is good for this one start: no power cut brings it back later.
func (o *Outbox) ended() int64 {
	f, err := os.OpenFile(filepath.Join(o.dir, "ended"), os.O_RDWR, 0o600)
	if err != nil {
		return -1
	}
	defer f.Close()
	b, _ := io.ReadAll(f)
	n, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil || f.Truncate(0) != nil || flushNote(f) != nil {
		return -1
	}
	o.count.Store(max(o.count.Load(), n+1)) // all others are from after this start
	return n
}

// settle writes a note if there is anything that is not safe.
func (d *Draft) settle(how int) {
	d.mu.Lock()
	missing := d.safe < d.edits || !d.noted.IsZero()
	d.mu.Unlock()
	if missing {
		d.note(how)
	}
}

// soon does something on this computer's disk, and waits for it if the disk is
// not slow. As long as something is being renamed, the driver lets nobody open
// anything.
func (o *Outbox) soon(ctx context.Context, do func()) {
	wait := time.Second
	if t, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(t)/2) // there is more to do
	}
	done := make(chan struct{})
	o.wg.Go(func() {
		defer close(done)
		do()
	})
	select {
	case <-done:
	case <-time.After(wait):
	}
}
