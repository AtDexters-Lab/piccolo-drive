package share

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	mrand "math/rand/v2"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/ranges"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// A file on its way to the disk is visible at once, and the parts that have
// arrived can be read while the rest is still coming.
//
// The parts normally come in order and go into the "main" file. A part that
// comes early, such as a film's index from the very end, goes into a second
// file until the main one reaches it: many disks (NTFS, exFAT) would have to
// fill the whole gap with zeros first if we wrote it in place.
type arrivals struct {
	s     *Server
	mu    sync.Mutex
	all   map[string]*arrival   // by id
	dirs  map[string][]*arrival // by the folder they go to
	swept time.Time
	waits atomic.Int64 // how many are waiting for a part, of any file
}

// arrival is one file on its way.
//
// io is held by whoever works on its two files, and that can take minutes. mu
// is only held for a moment, so nobody who wants to know something about it
// waits for the disk. What is marked "both" is changed with both of them held,
// so holding one is enough to read it.
type arrival struct {
	id     string
	name   string // of its files
	by     string
	device string
	made   time.Time

	io        sync.Mutex
	main      *os.File // open while somebody writes
	side      *os.File
	sided     bool // there may be a side file
	moved     bool // main has gone to its place
	writers   int
	sideEnd   int64
	filled    int64 // so far an earlier try to finish it copied older content
	unsynced  int64
	unstarted int64
	safe      Ranges // what a power cut cannot take away any more

	paper sync.Mutex    // held while saved is written down
	saved *savedArrival // as it is on the disk

	mu      sync.Mutex
	have    Ranges  // both
	end     int64   // both: everything before this is in main
	early   []piece // both: sorted by at, all beyond end
	rel     string  // changed together with the list of its folder
	size    int64   // -1 while the other computer is still writing it
	mtime   int64
	base    string // the versions it may replace, as wire.Seen reads them
	from    string // the version it changes; what is not sent comes from there
	rev     int64  // counts how often a part that had arrived was changed
	wants   map[int64]int
	wake    chan struct{}
	landing bool      // it is being put in its place
	over    bool      // it is there, or was given up
	dropped bool      // it was given up
	told    time.Time // when the others last heard that it looks different
	telling bool      // they will in a moment
	heard   time.Time // when the other computer last sent something

	// The other computer numbers its requests, because one that was held up
	// somewhere may come in after a newer one.
	floor  int64           // everything before this number is late
	sized  int64           // the one that said how long it is
	newest map[int64]int64 // the highest number for each part
}

type piece struct {
	At  int64 `json:"at"`
	Len int64 `json:"len"`
	Pos int64 `json:"pos"` // where it is in the side file
}

type savedArrival struct {
	ID     string  `json:"id"`
	By     string  `json:"by"`
	Device string  `json:"device"`
	Made   int64   `json:"made"`
	Rel    string  `json:"rel"`
	Size   int64   `json:"size"`
	MTime  int64   `json:"mtime"`
	Base   string  `json:"base,omitempty"`
	From   string  `json:"from,omitempty"`
	Have   Ranges  `json:"have"`
	End    int64   `json:"end"`
	Early  []piece `json:"early,omitempty"`
	Filled int64   `json:"filled,omitempty"`
}

const (
	arrivingDir  = own + "/arriving"
	keepArriving = 14 * 24 * time.Hour
	wantBlock    = 256 << 10
	startEvery   = 1 << 20
	syncEvery    = 64 << 20
	sideLimit    = 64 << 20
	reserve      = 200 << 20 // stays free, for the notes and for the owner
)

// How long a part waits for the ones just before it.
var partsWait = 3 * time.Second

// Ranges is a set of byte ranges.
type Ranges = ranges.Ranges

var goodID = regexp.MustCompile(`^[a-z0-9]{16,40}$`)

var (
	errLate    = refuse(wire.Bad, "a newer request has taken the place of this one")
	errLanding = refuse(wire.NotReady, "it is being put in its place")
)

func (a *arrival) file(kind string) string { return arrivingDir + "/" + a.name + kind }

// newRev begins the count at a number nobody has seen before. After a power cut
// or a new start the same upload can come again with other content.
func newRev() int64 { return mrand.Int64N(1<<42) << 20 }

// openLocked says why nothing can be added to it, if so.
func (as *arrivals) openLocked(a *arrival) error {
	switch {
	case a.over:
		return as.missing(a.id)
	case as.s.ctx.Err() != nil:
		return errStopping
	case a.landing:
		return errLanding
	}
	return nil
}

// lateLocked reports whether a newer request has taken the place of this one.
// It remembers a new number for the part at.
func (a *arrival) lateLocked(n, at int64) bool {
	if n == 0 {
		return false
	}
	if n < a.floor {
		return true
	}
	if at < 0 {
		return false
	}
	k := at >> 20
	if n < a.newest[k] {
		return true
	}
	if a.newest == nil {
		a.newest = map[int64]int64{}
	}
	a.newest[k] = n
	return false
}

// verLocked names the content as it is now. Computers remember parts by this
// name, so it changes when a part does.
func (a *arrival) verLocked() string {
	return fmt.Sprintf("u%s-%d", a.id, a.rev)
}

func (a *arrival) ver() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.verLocked()
}

func (a *arrival) entry() wire.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return wire.Entry{Name: path.Base(a.rel), Size: a.endsLocked(), MTime: a.mtime, Ver: a.verLocked(), Added: true, By: a.by, Arriving: true, Growing: a.size < 0, Busy: a.busyLocked(), Hidden: tucked(path.Base(a.rel))}
}

// busyLocked reports whether a program on the other computer is still writing
// it. If that computer is silent for long, it is not.
func (a *arrival) busyLocked() bool { return a.size < 0 && time.Since(a.heard) < time.Minute }

// endsLocked is where it ends as far as anybody knows.
func (a *arrival) endsLocked() int64 {
	if a.size >= 0 {
		return a.size
	}
	if n := len(a.have); n > 0 {
		return a.have[n-1][1]
	}
	return 0
}

// differsLocked has the others hear that it looks different now, but not more
// often than every two seconds.
func (as *arrivals) differsLocked(a *arrival) {
	if a.telling {
		return
	}
	a.telling = true
	time.AfterFunc(2*time.Second-time.Since(a.told), func() {
		a.mu.Lock()
		a.telling, a.told = false, time.Now()
		dir := path.Dir(a.rel)
		a.mu.Unlock()
		as.s.feed.tell(outside(dir))
	})
}

// sizeLocked notes how long it will be, or -1 if nobody knows that yet, and
// reports whether that is news.
func (a *arrival) sizeLocked(n int64) bool {
	if a.size == n {
		return false
	}
	if a.size >= 0 {
		a.rev++ // somebody may remember where it ended
	}
	a.size = n
	a.wakeLocked() // or wait for what does not come any more
	return true
}

func (a *arrival) place() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.rel
}

// known returns which versions it may replace.
func (a *arrival) known() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.base
}

func (a *arrival) wakeLocked() {
	close(a.wake)
	a.wake = make(chan struct{})
}

func openArrivals(s *Server) (*arrivals, error) {
	as := &arrivals{s: s, all: map[string]*arrival{}, dirs: map[string][]*arrival{}}
	if err := s.root.MkdirAll(arrivingDir, 0o755); err != nil {
		return nil, err
	}
	d, err := openDir(s.root, arrivingDir)
	if err != nil {
		return nil, err
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return nil, err
	}
	keep := map[string]bool{}
	for _, n := range names {
		name, ok := strings.CutSuffix(n, ".json")
		if !ok {
			continue
		}
		a, err := as.reload(name)
		if err != nil {
			log.Printf("upload %s cannot be continued: %v", name, err)
			continue
		}
		if b := as.all[a.id]; b != nil {
			if b.made.After(a.made) {
				continue
			}
			as.cutLocked(b)
			delete(keep, b.name)
		}
		as.addLocked(a, a.rel)
		keep[a.name] = true
	}
	for _, n := range names {
		if name, _, _ := strings.Cut(n, "."); !keep[name] {
			s.root.Remove(arrivingDir + "/" + n) // it was given up, or nothing of it was safe yet
		}
	}
	return as, nil
}

func (as *arrivals) reload(name string) (*arrival, error) {
	b, err := as.s.root.ReadFile(arrivingDir + "/" + name + ".json")
	if err != nil {
		return nil, err
	}
	x := &savedArrival{}
	if err := json.Unmarshal(b, x); err != nil {
		return nil, err
	}
	made := time.UnixMilli(x.Made)
	switch {
	case !goodID.MatchString(x.ID) || x.Rel == "":
		return nil, errors.New("not complete")
	case time.Since(made) > keepArriving:
		return nil, errors.New("too old")
	case as.s.notes.isOver(x.ID):
		return nil, errors.New("it is over")
	}
	// What arrived after this was saved is lost, and may come back changed.
	a := &arrival{id: x.ID, name: name, by: x.By, device: x.Device, made: made, rel: x.Rel, size: x.Size, mtime: x.MTime, base: x.Base, from: x.From,
		have: slices.Clone(x.Have), safe: slices.Clone(x.Have), end: x.End, early: slices.Clone(x.Early), filled: x.Filled, rev: newRev(),
		wants: map[int64]int{}, wake: make(chan struct{}), saved: x, sided: true}
	for _, p := range a.early {
		a.sideEnd = max(a.sideEnd, p.Pos+p.Len)
	}
	for kind, n := range map[string]int64{".data": a.end, ".early": a.sideEnd} {
		if n == 0 {
			continue
		}
		if fi, err := as.s.root.Lstat(a.file(kind)); err != nil {
			return nil, err
		} else if fi.Size() < n {
			return nil, fmt.Errorf("%d bytes of it are gone", n-fi.Size())
		}
	}
	return a, nil
}

// A list of the arrivals in each folder, so nobody has to look through
// thousands of them.

func (as *arrivals) addLocked(a *arrival, rel string) {
	as.all[a.id] = a
	a.mu.Lock()
	a.rel = rel
	a.mu.Unlock()
	as.dirs[path.Dir(rel)] = append(as.dirs[path.Dir(rel)], a)
}

func (as *arrivals) cutLocked(a *arrival) {
	delete(as.all, a.id)
	dir := path.Dir(a.place())
	left := slices.DeleteFunc(as.dirs[dir], func(x *arrival) bool { return x == a })
	if as.dirs[dir] = left; len(left) == 0 {
		delete(as.dirs, dir)
	}
}

// any reports whether anything is arriving at all.
func (as *arrivals) any() bool {
	as.mu.Lock()
	defer as.mu.Unlock()
	return len(as.all) > 0
}

func (as *arrivals) get(id string) *arrival {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.all[id]
}

func oldestFirst(all []*arrival) []*arrival {
	slices.SortFunc(all, func(a, b *arrival) int {
		if c := a.made.Compare(b.made); c != 0 {
			return c
		}
		return strings.Compare(a.id, b.id)
	})
	return all
}

// allAt lists the files arriving at a place, oldest first. There can be two
// when two people change the same file; the first one to be complete gets the
// name.
func (as *arrivals) allAt(rel string) []*arrival {
	return slices.DeleteFunc(as.in(path.Dir(rel)), func(a *arrival) bool { return a.place() != rel })
}

// at finds the file arriving at this place, if there is one.
func (as *arrivals) at(rel string) *arrival {
	if all := as.allAt(rel); len(all) > 0 {
		return all[0]
	}
	return nil
}

// in lists the files arriving in a folder, oldest first.
func (as *arrivals) in(dir string) []*arrival {
	as.mu.Lock()
	all := slices.Clone(as.dirs[dir])
	as.mu.Unlock()
	return oldestFirst(all)
}

// belowLocked lists the files arriving in a folder and all folders in it.
func (as *arrivals) belowLocked(dir string) (all []*arrival) {
	for d, x := range as.dirs {
		if d == dir || strings.HasPrefix(d, dir+"/") {
			all = append(all, x...)
		}
	}
	return all
}

// busy reports whether a program on somebody else's computer is still writing
// a file at rel or below it.
func (as *arrivals) busy(who person, rel string) bool {
	all := as.allAt(rel)
	as.mu.Lock()
	all = append(all, as.belowLocked(rel)...)
	as.mu.Unlock()
	return busy(who, all)
}

func busy(who person, all []*arrival) bool {
	return slices.ContainsFunc(all, func(a *arrival) bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.device != who.device && a.busyLocked()
	})
}

// needs reports whether a file on its way is a change of this version.
func (as *arrivals) needs(ver string) bool {
	as.mu.Lock()
	defer as.mu.Unlock()
	for _, a := range as.all {
		if ver != "" && slices.ContainsFunc(append(strings.Split(a.known(), ","), a.from), func(x string) bool { return wire.SameSave(x, ver) }) {
			return true
		}
	}
	return false
}

// moveBelow follows a folder that has moved.
func (as *arrivals) moveBelow(from, to string) []*arrival {
	as.mu.Lock()
	defer as.mu.Unlock()
	all := as.belowLocked(from)
	for _, a := range all {
		rel := a.place()
		as.cutLocked(a)
		as.addLocked(a, to+rel[len(from):])
	}
	return all
}

// moveTo puts it in another place, where it is going to replace version there.
func (as *arrivals) moveTo(a *arrival, rel, there string) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.cutLocked(a)
	a.mu.Lock()
	a.base = wire.Both(a.base, there)
	a.mu.Unlock()
	as.addLocked(a, rel)
}

// missing says why an upload is not there.
func (as *arrivals) missing(id string) error {
	if as.s.notes.isOver(id) {
		return refuse(wire.Gone, "upload %s is over", id)
	}
	return refuse(wire.NotFound, "upload %s", id)
}

// deleted ends an upload because somebody has deleted or replaced the file. Its
// computer hears of that, even if it was that computer: it may not know that
// this was the file at that place.
func (as *arrivals) deleted(a *arrival) {
	as.s.notes.over(a.id)
	as.drop(a)
}

// drop gives an upload up. Its files go when the caller has given turn back.
func (as *arrivals) drop(a *arrival) {
	as.mu.Lock()
	if as.all[a.id] == a {
		as.cutLocked(a)
	}
	as.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.over {
		return
	}
	a.over, a.dropped = true, true // whoever is reading it gets no more
	a.wakeLocked()
	as.s.later = append(as.s.later, func() {
		if a.io.TryLock() {
			as.cleanUp(a)
			a.io.Unlock()
			return
		}
		go func() { // somebody is still working on it, and notices in a moment
			a.io.Lock()
			as.cleanUp(a)
			a.io.Unlock()
		}()
	})
}

// cleanUp deletes what is left of an upload that is over. The caller holds io.
func (as *arrivals) cleanUp(a *arrival) {
	a.closeFiles()
	a.paper.Lock()
	defer a.paper.Unlock()
	for x, there := range map[string]bool{".json": a.saved != nil, ".data": !a.moved, ".early": a.sided} {
		if !there {
			continue // looking for a file in vain takes long in a big folder
		}
		if err := as.s.root.Remove(a.file(x)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("%s stays: %v", a.file(x), err)
		}
	}
}

// room checks that n more bytes fit on the disk.
func (s *Server) room(n int64) error {
	if size, free := space(s.dir); size > 0 && n > free-reserve {
		return refuse(wire.Full, "the disk has %d MB free", free>>20)
	}
	return nil
}

// start announces a file. The caller holds turn.
func (as *arrivals) start(who person, id, rel string, size, mtime int64, replace bool, base, from string) (*arrival, error) {
	s := as.s
	if !goodID.MatchString(id) {
		return nil, refuse(wire.Bad, "bad upload id")
	}
	if a := as.get(id); a != nil { // the answer to the first request got lost
		a.mu.Lock()
		defer a.mu.Unlock()
		if err := as.openLocked(a); err != nil {
			return nil, err
		}
		if a.sizeLocked(size) {
			as.differsLocked(a)
		}
		a.mtime, a.heard = mtime, time.Now()
		return a, nil
	}
	if s.notes.isOver(id) {
		return nil, as.missing(id)
	}
	as.sweep()
	if rel == "." {
		return nil, refuse(wire.Exists, "/")
	}
	there := false
	all := as.allAt(rel)
	for _, old := range all {
		if wire.Seen(base, old.ver()) {
			base = wire.Both(old.known(), base) // what that one may replace, this one may too
		}
	}
	if fi, err := s.root.Lstat(rel); err == nil {
		if fi.IsDir() {
			return nil, refuse(wire.Exists, "%s is a folder", outside(rel))
		}
		there = true
		x, ok := s.notes.get(rel, fi)
		if !ok && !inBin(rel) {
			return nil, errOwners(rel)
		}
		if !wire.Seen(base, x.Ver) && !replace {
			return nil, refuse(wire.Exists, "%s", outside(rel))
		}
		if !wire.Seen(base, x.Ver) && !inBin(rel) {
			return nil, refuse(wire.Changed, "%s", outside(rel))
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, translate(err, outside(rel))
	}
	if inBin(rel) {
		if err := s.root.MkdirAll(path.Dir(rel), 0o755); err != nil {
			return nil, translate(err, outside(rel))
		}
	} else if fi, err := s.root.Stat(path.Dir(rel)); err != nil || !fi.IsDir() {
		return nil, refuse(wire.NotFound, "%s", outside(path.Dir(rel)))
	}
	if !s.shares || base == "" && from == "" { // otherwise only what changes takes room
		if err := s.room(max(0, size)); err != nil {
			return nil, err
		}
	}
	for _, old := range all {
		switch {
		case wire.Seen(base, old.ver()):
		case there: // both replace the same version, and the first one to be complete wins
		case replace:
			return nil, refuse(wire.Changed, "%s", outside(rel))
		default:
			return nil, refuse(wire.Exists, "%s", outside(rel))
		}
	}
	for _, old := range all {
		if wire.Seen(base, old.ver()) && old.device == who.device {
			as.deleted(old)
		}
	}
	// The name is a new one each time, because an earlier upload under the same
	// id may still be on its way out.
	a := &arrival{id: id, name: id + "-" + NewID(3), by: who.name, device: who.device, made: time.Now(), heard: time.Now(), size: size, mtime: mtime, base: base, from: from, rev: newRev(),
		wants: map[int64]int{}, wake: make(chan struct{})}
	as.mu.Lock()
	as.addLocked(a, rel)
	as.mu.Unlock()
	s.tell(path.Dir(rel))
	return a, nil
}

// Its files are open only while somebody writes: thousands can be on their way.

func (as *arrivals) enter(a *arrival) {
	a.io.Lock()
	a.writers++
	a.io.Unlock()
}

func (as *arrivals) leave(a *arrival) {
	a.io.Lock()
	defer a.io.Unlock()
	if a.writers--; a.writers == 0 {
		a.closeFiles()
	}
}

func (a *arrival) closeFiles() {
	a.main.Close()
	a.side.Close()
	a.main, a.side = nil, nil
}

func (as *arrivals) mainFile(a *arrival) (f *os.File, err error) {
	if a.main == nil {
		a.main, err = as.s.root.OpenFile(a.file(".data"), toWrite|os.O_CREATE, 0o644)
		a.mu.Lock()
		size, whole := a.size, a.end == 0 && a.base == "" && a.from == ""
		a.mu.Unlock()
		if err == nil && whole && size >= 1<<20 && as.s.shares {
			holdPlace(a.main, size)
		}
	}
	return a.main, err
}

func (as *arrivals) sideFile(a *arrival) (f *os.File, err error) {
	if a.side == nil {
		a.sided = true
		a.side, err = as.s.root.OpenFile(a.file(".early"), toWrite|os.O_CREATE, 0o600)
	}
	return a.side, err
}

// checkpoint makes everything received so far survive a power cut. The caller
// holds io.
func (as *arrivals) checkpoint(a *arrival) error {
	if err := as.s.safe.settle(); err != nil {
		return err
	}
	a.unsynced = 0
	x := a.snapshot()
	if err := as.save(a, x, true); err != nil {
		return err
	}
	a.safe = x.Have
	return nil
}

func (a *arrival) snapshot() *savedArrival {
	a.mu.Lock()
	defer a.mu.Unlock()
	return &savedArrival{ID: a.id, By: a.by, Device: a.device, Made: a.made.UnixMilli(), Rel: a.rel, Size: a.size, MTime: a.mtime, Base: a.base, From: a.from,
		Have: slices.Clone(a.have), End: a.end, Early: slices.Clone(a.early), Filled: a.filled}
}

// save writes down how far it is, and where it is going to by now. Without x
// only its place has changed.
func (as *arrivals) save(a *arrival, x *savedArrival, sync bool) error {
	a.paper.Lock()
	defer a.paper.Unlock()
	if x != nil {
		a.saved = x
	}
	if a.saved == nil {
		return nil // nothing was promised yet
	}
	y := *a.saved
	a.mu.Lock()
	over := a.over
	y.Rel, y.Base = a.rel, a.base
	a.mu.Unlock()
	if over {
		return nil
	}
	b, err := json.Marshal(y)
	if err != nil {
		return err
	}
	return writeWhole(as.s.root, a.file(".json"), b, sync)
}

// nearly waits at most so long for the parts just before this one, and says
// whether there is nothing to wait for any more. With several connections they
// come slightly out of order, and waiting saves the detour through the side
// file.
func (a *arrival) nearly(ctx context.Context, at int64, most time.Duration) bool {
	t := time.NewTimer(most)
	defer t.Stop()
	for {
		a.mu.Lock()
		if a.over || a.landing || a.base != "" || at <= a.end || at-a.end > 8<<20 {
			a.mu.Unlock()
			return true
		}
		wake := a.wake
		a.mu.Unlock()
		if most <= 0 {
			return false
		}
		select {
		case <-wake:
		case <-t.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

func (as *arrivals) write(a *arrival, n, at int64, b []byte) error {
	a.io.Lock()
	defer a.io.Unlock()
	a.mu.Lock()
	err := as.openLocked(a)
	if err == nil && a.lateLocked(n, at) {
		err = errLate
	}
	a.heard = time.Now()
	rel := a.rel
	a.mu.Unlock()
	if err != nil {
		return err
	}
	fail := func(err error) error { return translate(err, outside(rel)) }

	to := at + int64(len(b))
	there := a.have.Within(at, to).Len()
	again := there > 0 && !as.same(a, at, b)
	if there == to-at && !again {
		return nil // only our answer got lost
	}
	if err := as.s.room(to - at); err != nil {
		return err
	}
	if again && a.safe.Within(at, to).Len() > 0 {
		// A newer version of a part we promised to keep. Take the promise back
		// first: after a power cut nobody could tell which one is there.
		a.mu.Lock()
		a.have.Cut(at, to)
		a.rev++
		a.mu.Unlock()
		if err := as.checkpoint(a); err != nil {
			return fail(err)
		}
		if err := as.s.safe.settle(); err != nil {
			return fail(err)
		}
	}

	// First the disk, and then the news about it.
	early, end := without(a.early, at, to), a.end
	if at <= end {
		main, err := as.mainFile(a)
		if err != nil {
			return fail(err)
		}
		if _, err := main.WriteAt(b, at); err != nil {
			return fail(err)
		}
		end = max(end, to)
		for len(early) > 0 && early[0].At <= end {
			p := early[0]
			if err := as.fromSide(a, p); err != nil {
				return fail(err)
			}
			end = max(end, p.At+p.Len)
			early = early[1:]
		}
	} else {
		side, err := as.sideFile(a)
		if err != nil {
			return fail(err)
		}
		if _, err := side.WriteAt(b, a.sideEnd); err != nil {
			return fail(err)
		}
		i, _ := slices.BinarySearchFunc(early, at, func(p piece, at int64) int { return int(min(1, max(-1, p.At-at))) })
		if i > 0 && early[i-1].At+early[i-1].Len == at && early[i-1].Pos+early[i-1].Len == a.sideEnd {
			early[i-1].Len += int64(len(b))
		} else {
			early = slices.Insert(early, i, piece{at, int64(len(b)), a.sideEnd})
		}
		a.sideEnd += int64(len(b))
	}
	a.mu.Lock()
	a.early, a.end = early, end
	a.have.Add(at, to)
	if again {
		a.rev++ // only now, so nobody takes the older part for the newer one
	}
	a.wakeLocked()
	if a.size < 0 || again {
		as.differsLocked(a) // it grew, and others see its size
	}
	a.mu.Unlock()

	if a.unstarted += int64(len(b)); a.unstarted >= startEvery && a.main != nil {
		a.unstarted = 0
		startWriting(a.main)
	}
	if a.unsynced += int64(len(b)); a.unsynced >= syncEvery || a.sideEnd > sideLimit && len(early) == 0 {
		if err := as.checkpoint(a); err != nil {
			return fail(err)
		}
		if len(early) == 0 && a.side != nil { // nothing refers to it any more
			a.side.Truncate(0)
			a.sideEnd = 0
		}
	}
	return nil
}

// same reports whether what is there of this part is the same already.
func (as *arrivals) same(a *arrival, at int64, b []byte) bool {
	old := make([]byte, len(b))
	for _, x := range a.have.Within(at, at+int64(len(b))) {
		for off := x[0]; off < x[1]; {
			early, pos, n := a.sourceLocked(off, x[1]-off)
			if n == 0 {
				return false
			}
			open := as.mainFile
			if early {
				open = as.sideFile
			}
			was, now := old[:n], b[off-at:off-at+n]
			if f, err := open(a); err != nil {
				return false
			} else if _, err := f.ReadAt(was, pos); err != nil || !bytes.Equal(was, now) {
				return false
			}
			off += n
		}
	}
	return true
}

// without returns the early parts that a newer write to [from,to) leaves.
func without(early []piece, from, to int64) []piece {
	out := make([]piece, 0, len(early)+2)
	for _, p := range early {
		end := p.At + p.Len
		if end <= from || p.At >= to {
			out = append(out, p)
			continue
		}
		if p.At < from {
			out = append(out, piece{p.At, from - p.At, p.Pos})
		}
		if end > to {
			out = append(out, piece{to, end - to, p.Pos + to - p.At})
		}
	}
	return out
}

// fromSide copies an early part to where it belongs.
func (as *arrivals) fromSide(a *arrival, p piece) error {
	side, err := as.sideFile(a)
	if err != nil {
		return err
	}
	return as.copy(a, p.At, side, p.Pos, p.Len)
}

// copy adds something to the main file that is on the disk already. It stops
// when nobody wants the file any more.
func (as *arrivals) copy(a *arrival, to int64, src *os.File, from, n int64) error {
	main, err := as.mainFile(a)
	if err != nil {
		return err
	}
	buf := make([]byte, min(n, 1<<20))
	for done := int64(0); done < n; {
		a.mu.Lock()
		over := a.over
		a.mu.Unlock()
		if over {
			return as.missing(a.id)
		}
		if as.s.ctx.Err() != nil {
			return errStopping
		}
		k, err := src.ReadAt(buf[:min(n-done, int64(len(buf)))], from+done)
		if k == 0 {
			return fmt.Errorf("reading what was there before: %w", err)
		}
		if _, err := main.WriteAt(buf[:k], to+done); err != nil {
			return err
		}
		if done += int64(k); done%(8<<20) == 0 {
			startWriting(main)
		}
	}
	return nil
}

// state is what the sending computer hears after every part.
func (as *arrivals) state(a *arrival, who person) wire.Upload {
	a.mu.Lock()
	u := wire.Upload{ID: a.id, Ver: a.verLocked(), Have: a.have.Len(), Want: a.wantLocked(), Waits: []wire.Wait{}, Place: who.sees(a.rel)}
	a.mu.Unlock()
	if as.waits.Load() == 0 {
		return u
	}
	as.mu.Lock()
	var all []*arrival
	for _, x := range as.all {
		if x.device == who.device {
			all = append(all, x)
		}
	}
	as.mu.Unlock()
	for _, x := range all {
		x.mu.Lock()
		want := x.wantLocked()
		x.mu.Unlock()
		if len(want) > 0 {
			u.Waits = append(u.Waits, wire.Wait{ID: x.id, Want: want})
		}
	}
	return u
}

func (a *arrival) wantLocked() (all [][2]int64) {
	for at := range a.wants {
		all = append(all, [2]int64{at, at + wantBlock})
	}
	slices.SortFunc(all, func(x, y [2]int64) int { return int(min(1, max(-1, x[0]-y[0]))) })
	return all
}

// present waits until something has arrived at off. It returns how many bytes
// are there in a row, and tells the sending computer that somebody is waiting.
// over says that nothing more will come there.
func (as *arrivals) present(ctx context.Context, a *arrival, off int64, wait time.Duration) (n int64, over bool) {
	t := time.NewTimer(wait)
	defer t.Stop()
	block := off / wantBlock * wantBlock
	asked := false
	defer func() {
		if asked {
			a.mu.Lock()
			if a.wants[block]--; a.wants[block] <= 0 {
				delete(a.wants, block)
			}
			a.mu.Unlock()
			as.waits.Add(-1)
		}
	}()
	for {
		a.mu.Lock()
		if a.dropped {
			a.mu.Unlock()
			return 0, true
		}
		if n = a.have.From(off); n > 0 || a.over {
			over = a.over
			a.mu.Unlock()
			return n, over
		}
		if off >= a.endsLocked() { // it became shorter
			a.mu.Unlock()
			return 0, true
		}
		if !asked {
			asked = true
			a.wants[block]++
			as.waits.Add(1)
		}
		wake := a.wake
		a.mu.Unlock()
		select {
		case <-wake:
		case <-t.C:
			return 0, false
		case <-ctx.Done():
			return 0, false
		}
	}
}

// source says where a part that is present can be read.
func (a *arrival) source(off, n int64) (side bool, pos, m int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sourceLocked(off, n)
}

func (a *arrival) sourceLocked(off, n int64) (side bool, pos, m int64) {
	if off < a.end {
		return false, off, min(n, a.end-off)
	}
	for _, p := range a.early {
		if off >= p.At && off < p.At+p.Len {
			return true, p.Pos + off - p.At, min(n, p.At+p.Len-off)
		}
	}
	return false, off, 0
}

// finish puts the complete file in its place. sum is how many bytes the other
// computer believes it has sent; if that differs, something got lost. keep is
// how much of the older version from may still show through where nothing was
// sent.
//
// That can take minutes, and the other computer does not wait so long. It asks
// again later.
func (as *arrivals) finish(who person, a *arrival, n, size, mtime, sum, keep int64, from string) (wire.Landed, error) {
	a.mu.Lock()
	err := as.openLocked(a)
	if err == nil && a.lateLocked(n, -1) {
		err = errLate
	}
	if err == nil {
		a.landing, a.heard = true, time.Now()
	}
	a.mu.Unlock()
	if err != nil {
		return wire.Landed{}, err
	}
	as.enter(a)
	defer as.leave(a)
	l, err := as.land(who, a, size, mtime, sum, keep, from)
	a.mu.Lock()
	a.landing = false
	a.wakeLocked()
	rel := a.rel
	a.mu.Unlock()
	return l, translate(err, outside(rel))
}

func (as *arrivals) land(who person, a *arrival, size, mtime, sum, keep int64, from string) (l wire.Landed, err error) {
	s := as.s
	a.io.Lock()
	defer a.io.Unlock()
	if got := a.have.Within(0, size).Len(); got != sum {
		return l, refuse(wire.NotReady, "%d of %d bytes arrived", got, sum)
	}
	if err := as.assemble(a, size, keep, from); err != nil {
		return l, err
	}
	if err := setModified(a.main, time.UnixMilli(mtime)); err != nil {
		log.Printf("time of %s: %v", a.place(), err)
	}
	fi, err := a.main.Stat()
	if err != nil {
		return l, err
	}
	x := &note{By: a.by, At: time.Now().UnixMilli(), Ver: a.ver(), Size: fi.Size(), MT: fi.ModTime().UnixNano()}
	if keep > 0 && sum < size {
		x.Was = s.wasBefore(a.place(), from)
	}
	for again := true; again; {
		var c change
		if err := s.inTurn(func() (err error) {
			c, _, err = as.target(a, x)
			return err
		}); err != nil {
			return l, err
		}
		no, err := s.notes.begin(c)
		if err != nil {
			return l, err
		}
		// The file, its time and what is going to happen: all of it has to be
		// safe first. Many can be waiting for that together, so nobody else is
		// held up. Afterwards the place may look different.
		if err := s.safe.settle(); err != nil {
			s.notes.end(no, false, nil)
			return l, err
		}
		if err := s.inTurn(func() error {
			now, old, err := as.target(a, x)
			if again = err == nil && now != c; err != nil || again {
				s.notes.end(no, false, nil)
				return err
			}
			if err := s.carry(no, func() error { return s.swap(c, old, nil) }, nil, func() { as.landed(a, size) }); err != nil {
				return err
			}
			a.moved = true
			if c.Aside != "" {
				s.purgeOlder()
			}
			for _, old := range as.allAt(c.To) {
				if wire.Seen(a.known(), old.ver()) && !as.busy(who, c.To) {
					as.deleted(old) // this is a newer version of a file that was still arriving
				}
			}
			s.tell(path.Dir(c.To))
			fi, err := s.root.Lstat(c.To)
			if err != nil {
				return err
			}
			l = wire.Landed{Entry: s.entry(c.To, fi), Place: who.sees(c.To)}
			return nil
		}); err != nil {
			return l, err
		}
	}
	as.cleanUp(a)
	return l, s.safe.settle()
}

// landed ends an upload that is in its place. Whoever is reading it can read
// all of it, because an open file stays the same file when it moves.
func (as *arrivals) landed(a *arrival, size int64) {
	as.mu.Lock()
	as.cutLocked(a)
	as.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.over, a.early, a.end, a.have = true, nil, size, nil
	a.have.Add(0, size)
	a.wakeLocked()
}

// target looks at the place where a file is to land. x is the note about it.
// The caller holds turn.
func (as *arrivals) target(a *arrival, x *note) (c change, old *note, err error) {
	s := as.s
	a.mu.Lock()
	rel, base, over := a.rel, a.base, a.over
	a.mu.Unlock()
	if over {
		return c, nil, as.missing(a.id)
	}
	c = change{From: a.file(".data"), To: rel, Note: x}
	fi, err := s.root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil, s.folder(a.by, path.Dir(rel))
	} else if err != nil {
		return c, nil, err
	}
	was, ok := s.notes.get(rel, fi)
	if fi.IsDir() || !ok && !inBin(rel) {
		return c, nil, errOwners(rel)
	}
	if !wire.Seen(base, was.Ver) && !inBin(rel) {
		return c, nil, refuse(wire.Changed, "%s", outside(rel))
	}
	c.Aside, err = s.asideFor(rel, fi)
	return c, mine(was, ok), err
}

// assemble makes the main file complete. The caller holds io, and nothing more
// can arrive.
func (as *arrivals) assemble(a *arrival, size, keep int64, from string) error {
	a.mu.Lock()
	a.sizeLocked(size)
	a.have.Cut(size, math.MaxInt64) // the program may have made it shorter
	a.early = without(a.early, size, math.MaxInt64)
	a.end = min(a.end, size)
	a.mu.Unlock()
	main, err := as.mainFile(a)
	if err != nil {
		return err
	}
	fi, err := main.Stat()
	if err == nil && fi.Size() > size {
		err = main.Truncate(size)
	}
	if err != nil {
		return err
	}
	gaps, need := a.have.Gaps(0, size), int64(0)
	for _, p := range a.early {
		need += p.Len
	}
	if need > 0 {
		if err := as.s.room(need); err != nil {
			return err
		}
	}
	if len(gaps) > 0 {
		if err := as.fill(a, gaps, keep, from); err != nil {
			return err
		}
	}
	for _, p := range a.early {
		if err := as.fromSide(a, p); err != nil {
			return err
		}
	}
	if err := main.Truncate(size); err != nil {
		return err
	}
	a.mu.Lock()
	a.early, a.end = nil, size
	a.mu.Unlock()
	return nil
}

// fill completes the parts that were not sent, because the program left them
// unchanged or never wrote them.
func (as *arrivals) fill(a *arrival, gaps Ranges, keep int64, from string) error {
	var old *os.File
	var oldSize int64
	if from != "" && keep > 0 {
		rel := a.place()
		as.s.shape.RLock()
		f, _, fi, _, err := as.s.openVersion(rel, from)
		as.s.shape.RUnlock()
		if err != nil || f == nil {
			if as.get(wire.UploadOf(from)) != nil {
				return refuse(wire.NotReady, "the older version of %s is still arriving", outside(rel))
			}
			return refuse(wire.Changed, "%s", outside(rel))
		}
		defer f.Close()
		old, oldSize = f, min(fi.Size(), keep)
	}
	filled := a.filled
	if oldSize > filled {
		a.filled = oldSize
		if err := as.checkpoint(a); err != nil {
			return err
		}
	}
	var left Ranges // what the two versions cannot share on this disk
	for _, g := range gaps {
		if old != nil && g[0] < oldSize {
			x := shareParts(a.main, old, g[0], min(g[1], oldSize))
			left.Add(g[0], x[0])
			left.Add(x[1], min(g[1], oldSize))
		}
	}
	if err := as.s.room(left.Len() + gaps.Within(oldSize, math.MaxInt64).Len()); err != nil {
		return err
	}
	for _, x := range left {
		if err := as.copy(a, x[0], old, x[0], x[1]-x[0]); err != nil {
			return err
		}
	}
	for _, g := range gaps {
		// Whatever is left reads as zeros, unless an earlier try put more there.
		if err := blankAt(a.main, max(g[0], oldSize), min(g[1], filled)); err != nil {
			return err
		}
	}
	return nil
}

func blankAt(f *os.File, from, to int64) error {
	var zeros [64 << 10]byte
	for from < to {
		n, err := f.WriteAt(zeros[:min(int64(len(zeros)), to-from)], from)
		if err != nil {
			return err
		}
		from += int64(n)
	}
	return nil
}

// sweep removes uploads nobody continued. It looks once an hour. The caller
// holds turn.
func (as *arrivals) sweep() {
	as.mu.Lock()
	if time.Since(as.swept) < time.Hour {
		as.mu.Unlock()
		return
	}
	as.swept = time.Now()
	var old []*arrival
	for _, a := range as.all {
		if time.Since(a.made) > keepArriving {
			old = append(old, a)
		}
	}
	as.mu.Unlock()
	for _, a := range old {
		as.drop(a)
	}
}

// close saves how far everything is. Nothing more can arrive by now.
func (as *arrivals) close() {
	as.mu.Lock()
	defer as.mu.Unlock()
	var all []*arrival
	for _, a := range as.all {
		if !a.io.TryLock() {
			log.Printf("upload %s is still being worked on", a.id)
			continue
		}
		defer a.io.Unlock()
		all = append(all, a)
	}
	err := as.s.safe.settle()
	for _, a := range all {
		if err == nil {
			err = as.save(a, a.snapshot(), false)
		}
		a.closeFiles()
	}
	if err != nil {
		log.Printf("not everything that arrived could be saved: %v", err)
	}
}
