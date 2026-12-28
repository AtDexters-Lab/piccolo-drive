package link

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

const (
	blockSize = 256 << 10 // the smallest part we fetch
	segBlocks = 64
	segSize   = blockSize * segBlocks // parts are kept on disk in files of 16 MB
	openSegs  = 96                    // how many of those stay open
)

// File is one version of one file on the box. Its content never changes; a
// changed file gets another version.
type File struct {
	Path     string
	Ver      string
	Size     int64
	Arriving bool
	Growing  bool // more may be added at the end

	Maybe string `json:",omitempty"` // a version of ours that may have taken its place, see unsure
}

type blockID struct {
	ver string
	n   int64
}

type segID struct {
	ver string
	n   int64
}

// Cache keeps the parts of files that were read: the newest in memory, the
// rest on this computer's disk. It also decides what to fetch next.
type Cache struct {
	r     *Remote
	dir   string
	run   string // of this computer; see Options
	limit int64
	hots  int
	saves sync.Mutex    // one after the other writes the index
	marks chan struct{} // something new has to stay

	mu     sync.Mutex
	hot    map[blockID]*list.Element // *hotBlock
	hotLRU *list.List                // newest first
	segs   map[segID]*list.Element   // *segment
	segLRU *list.List
	opened int
	used   int64
	locals map[string]*local
	stays  map[string]stays // by folded path; see Disk.Stay
	wants  map[blockID]*want
	queue  [3][]*want
	flying int
	bytes  int64 // on their way right now
	waits  int   // requests somebody is waiting for
	meter  meter
	stats  Stats
	dirty  bool
	closed bool

	writes chan diskWrite
	stop   chan struct{}
	done   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
}

// Stats counts what the cache did, for tests and the status window.
type Stats struct {
	Memory, Disk, Fetched int64 // bytes given to programs from each place
	Net                   int64 // bytes that came over the network
	Requests              int64
	Used                  int64
	Rate                  float64
	First                 time.Duration
	Target                int64
}

type hotBlock struct {
	id   blockID
	data []byte
}

type segment struct {
	id      segID
	f       *os.File
	have    uint64
	checked uint64 // parts whose checksum was compared since the program started
	sums    [segBlocks]uint32
	refs    int
	dead    bool
}

// local is a complete file that was written on this computer. Reading it back
// needs no network.
type local struct {
	name string
	size int64
	safe bool // a power cut does not take it away
	f    *os.File
	used time.Time
	refs int
	dead bool
}

// stays is a version of a file that is still needed here, so it goes last.
type stays struct{ Path, Ver string }

// markWait is how long it takes until that outlives a crash of the app. Somebody
// may be moving a hundred of them.
var markWait = time.Second

type want struct {
	id      blockID
	file    *File
	class   int
	flying  bool
	waiters int
	tries   int
	guess   *stream // the reader that guessed this part would be needed
	data    []byte
	err     error
	done    chan struct{}
}

type diskWrite struct {
	id   blockID
	data []byte
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// OpenCache keeps at most limit bytes in dir.
func OpenCache(r *Remote, dir string, limit int64, run string) (*Cache, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	c := &Cache{r: r, dir: dir, run: run, limit: limit, hots: 384,
		hot: map[blockID]*list.Element{}, hotLRU: list.New(), segs: map[segID]*list.Element{}, segLRU: list.New(),
		locals: map[string]*local{}, stays: map[string]stays{}, wants: map[blockID]*want{}, writes: make(chan diskWrite, 256), marks: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.load()
	go c.writer()
	return c, nil
}

func (id segID) file() string {
	h := sha256.Sum256([]byte(id.ver))
	return fmt.Sprintf("%s-%d.seg", hex.EncodeToString(h[:12]), id.n)
}

// Read copies one stretch of a file into p. It waits for parts that are not
// here yet, until ctx ends.
func (c *Cache) Read(ctx context.Context, f *File, p []byte, off int64) (int, error) {
	return c.read(ctx, f, p, off, wire.Waiting)
}

func (c *Cache) read(ctx context.Context, f *File, p []byte, off int64, class int) (int, error) {
	if off >= f.Size {
		return 0, io.EOF
	}
	p = p[:min(int64(len(p)), f.Size-off)]
	n := 0
	for n < len(p) {
		at := off + int64(n)
		b, err := c.block(ctx, f, at/blockSize, class)
		if err != nil {
			return n, err
		}
		k := copy(p[n:], b[min(int64(len(b)), at%blockSize):])
		if k == 0 {
			return n, io.ErrUnexpectedEOF
		}
		n += k
	}
	return n, nil
}

func (c *Cache) block(ctx context.Context, f *File, n int64, class int) ([]byte, error) {
	id := blockID{f.Ver, n}
	c.mu.Lock()
	if e := c.hot[id]; e != nil {
		c.hotLRU.MoveToFront(e)
		b := e.Value.(*hotBlock).data
		c.stats.Memory += int64(len(b))
		c.mu.Unlock()
		return b, nil
	}
	if b := c.fromDiskLocked(id, f); b != nil { // unlocks while it reads
		c.stats.Disk += int64(len(b))
		c.mu.Unlock()
		return b, nil
	}
	w := c.wantLocked(f, n, class, nil)
	w.waiters++
	c.dispatchLocked()
	c.mu.Unlock()
	var long <-chan time.Time
	if class > wire.Waiting {
		t := time.NewTimer(3 * time.Second)
		defer t.Stop()
		long = t.C
	}
	select {
	case <-w.done:
	case <-ctx.Done():
	case <-long: // even a preview should not wait for ever behind a long copy
		c.mu.Lock()
		c.wantLocked(f, n, wire.Waiting, nil)
		c.dispatchLocked()
		c.mu.Unlock()
		select {
		case <-w.done:
		case <-ctx.Done():
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	w.waiters--
	if w.data != nil {
		c.stats.Fetched += int64(len(w.data))
		return w.data, nil
	}
	if w.err != nil {
		return nil, w.err
	}
	return nil, context.Cause(ctx)
}

// Ahead asks for parts a program will probably want soon.
func (c *Cache) Ahead(f *File, from, to int64, class int, guess *stream) {
	c.mu.Lock()
	defer c.mu.Unlock()
	last := (f.Size + blockSize - 1) / blockSize
	for n := from; n < min(to, last); n++ {
		if !c.hereLocked(blockID{f.Ver, n}) {
			c.wantLocked(f, n, class, guess)
		}
	}
	c.dispatchLocked()
}

func (c *Cache) hereLocked(id blockID) bool {
	if c.hot[id] != nil || c.locals[id.ver] != nil {
		return true
	}
	e := c.segs[segID{id.ver, id.n / segBlocks}]
	return e != nil && e.Value.(*segment).have&(1<<(id.n%segBlocks)) != 0
}

func (c *Cache) wantLocked(f *File, n int64, class int, guess *stream) *want {
	id := blockID{f.Ver, n}
	w := c.wants[id]
	if w != nil && w.length() < lengthOf(f, n) { // the file has grown since
		if w.flying {
			w = nil // whoever waits for the shorter one still gets it
		} else {
			w.file = f
		}
	}
	if w == nil {
		w = &want{id: id, file: f, class: class, guess: guess, done: make(chan struct{})}
		c.wants[id] = w
		c.queue[class] = append(c.queue[class], w)
	} else if class < w.class && !w.flying {
		w.class, w.guess = class, nil
		c.queue[class] = append(c.queue[class], w) // the older place in the queue is skipped later
	}
	return w
}

// dispatchLocked starts as many requests as the line can use. More would only
// queue up somewhere on the way and delay the next thing somebody waits for.
func (c *Cache) dispatchLocked() {
	if c.closed {
		return
	}
	target := c.meter.target()
	for class := range c.queue {
		for {
			switch class {
			case wire.Waiting:
				if c.waits >= 24 {
					return
				}
			case wire.Ahead:
				if c.bytes >= target || c.flying >= 14 {
					return
				}
			default:
				if c.bytes >= target/3 || c.flying >= 6 || c.waits > 0 {
					return
				}
			}
			w := c.nextLocked(class)
			if w == nil {
				break
			}
			run := c.runLocked(w, int(min(8, max(1, target/3/blockSize))))
			var size int64
			for _, x := range run {
				x.flying = true
				size += x.length()
			}
			c.flying++
			c.bytes += size
			if class == wire.Waiting {
				c.waits++
			}
			c.stats.Requests++
			go c.fetch(run, class)
		}
	}
}

func (c *Cache) nextLocked(class int) *want {
	q := c.queue[class]
	for len(q) > 0 {
		w := q[0]
		q[0] = nil
		q = q[1:]
		if w.flying || w.class != class || c.wants[w.id] != w {
			continue
		}
		if w.guess != nil && w.guess.dead.Load() && w.waiters == 0 {
			c.endLocked(w, nil, errors.New("not needed any more"))
			continue
		}
		c.queue[class] = q
		return w
	}
	c.queue[class] = nil
	return nil
}

// runLocked adds the parts right after w to the same request.
func (c *Cache) runLocked(w *want, most int) []*want {
	run := []*want{w}
	for len(run) < most && run[len(run)-1].length() == blockSize {
		x := c.wants[blockID{w.id.ver, w.id.n + int64(len(run))}]
		if x == nil || x.flying || x.class > max(w.class, wire.Ahead) {
			break
		}
		run = append(run, x)
	}
	return run
}

func (w *want) length() int64 { return lengthOf(w.file, w.id.n) }

func lengthOf(f *File, n int64) int64 { return min(blockSize, f.Size-n*blockSize) }

func (c *Cache) fetch(run []*want, class int) {
	first := run[0]
	from := first.id.n * blockSize
	left := int64(0)
	for _, w := range run {
		left += w.length()
	}
	start := time.Now()
	rc, now, err := c.r.Read(c.ctx, first.file.Path, first.id.ver, from, from+left, class)
	if err == nil && !first.file.Arriving {
		c.mu.Lock()
		c.meter.answered(time.Since(start))
		c.mu.Unlock()
	}
	i := 0
	for ; err == nil && i < len(run); i++ {
		b := make([]byte, run[i].length())
		if _, err = io.ReadFull(rc, b); err != nil {
			if now != first.id.ver && (err == io.EOF || err == io.ErrUnexpectedEOF) {
				err = &Refused{wire.Problem{Code: wire.Changed, Text: first.file.Path}} // it is shorter now
			}
			break
		}
		left -= int64(len(b))
		c.mu.Lock()
		c.bytes -= int64(len(b))
		c.stats.Net += int64(len(b))
		c.meter.got(int64(len(b)), c.bytes)
		// A short end would be wrong once the file has grown, and what is
		// newer than asked for must not be taken for the older version.
		keep := (len(b) == blockSize || !run[i].file.Growing) && now == first.id.ver
		if keep {
			c.keepHotLocked(run[i].id, b)
		}
		c.endLocked(run[i], b, nil)
		c.dispatchLocked()
		c.mu.Unlock()
		if !keep {
			continue
		}
		select {
		case c.writes <- diskWrite{run[i].id, b}:
		default: // this computer's disk is busier than the network; keep it in memory only
		}
	}
	if rc != nil {
		rc.Close()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flying--
	c.bytes -= left
	if class == wire.Waiting {
		c.waits--
	}
	if c.flying == 0 {
		c.meter.idle()
	}
	for _, w := range run[i:] {
		c.failedLocked(w, err)
	}
	c.dispatchLocked()
}

func (c *Cache) endLocked(w *want, data []byte, err error) {
	w.data, w.err = data, err
	if c.wants[w.id] == w {
		delete(c.wants, w.id)
	}
	close(w.done)
}

func (c *Cache) failedLocked(w *want, err error) {
	var no *Refused
	final := errors.As(err, &no) && no.Code != wire.NotReady && no.Code != wire.Broken
	if final || w.waiters == 0 || c.closed {
		c.endLocked(w, nil, err)
		return
	}
	// Somebody is waiting, so try again until they give up.
	w.tries++
	pause := min(3*time.Second, 150*time.Millisecond<<min(w.tries, 6))
	w.class, w.guess = wire.Waiting, nil
	time.AfterFunc(pause, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.wants[w.id] != w {
			return
		}
		if w.waiters == 0 || c.closed {
			c.endLocked(w, nil, err)
			return
		}
		w.flying = false
		c.queue[wire.Waiting] = append(c.queue[wire.Waiting], w)
		c.dispatchLocked()
	})
}

func (c *Cache) keepHotLocked(id blockID, b []byte) {
	if e := c.hot[id]; e != nil {
		c.hotLRU.MoveToFront(e)
		return
	}
	c.hot[id] = c.hotLRU.PushFront(&hotBlock{id, b})
	for c.hotLRU.Len() > c.hots {
		e := c.hotLRU.Back()
		delete(c.hot, e.Value.(*hotBlock).id)
		c.hotLRU.Remove(e)
	}
}

// fromDiskLocked reads a part from this computer's disk. It gives the lock
// away while it reads and has it again when it returns.
func (c *Cache) fromDiskLocked(id blockID, file *File) []byte {
	want := min(blockSize, file.Size-id.n*blockSize)
	if l := c.locals[id.ver]; l != nil {
		l.refs++
		l.used = time.Now()
		c.mu.Unlock()
		b := make([]byte, want)
		_, err := l.f.ReadAt(b, id.n*blockSize)
		c.mu.Lock()
		l.refs--
		c.endLocalLocked(l)
		if err == nil {
			c.keepHotLocked(id, b)
			return b
		}
		c.dropLocalLocked(id.ver)
	}
	e := c.segs[segID{id.ver, id.n / segBlocks}]
	if e == nil {
		return nil
	}
	s, bit := e.Value.(*segment), uint64(1)<<(id.n%segBlocks)
	if s.have&bit == 0 {
		return nil
	}
	c.segLRU.MoveToFront(e)
	if err := c.openLocked(s, false); err != nil {
		c.dropLocked(s)
		return nil
	}
	s.refs++
	sum, check := s.sums[id.n%segBlocks], s.checked&bit == 0
	c.mu.Unlock()
	b := make([]byte, want)
	_, err := s.f.ReadAt(b, id.n%segBlocks*blockSize)
	bad := err != nil || check && crc32.Checksum(b, castagnoli) != sum
	c.mu.Lock()
	s.refs--
	if bad {
		s.have &^= bit
		c.dirty = true
		b = nil
	} else {
		s.checked |= bit
		c.keepHotLocked(id, b)
	}
	c.endSegLocked(s)
	return b
}

func (c *Cache) openLocked(s *segment, create bool) error {
	if s.f != nil {
		return nil
	}
	flag := os.O_RDWR
	if create {
		flag |= os.O_CREATE
	}
	f, err := os.OpenFile(filepath.Join(c.dir, s.id.file()), flag, 0o600)
	if err != nil {
		return err
	}
	s.f = f
	c.opened++
	for e := c.segLRU.Back(); e != nil && c.opened > openSegs; e = e.Prev() {
		if x := e.Value.(*segment); x != s && x.f != nil && x.refs == 0 {
			x.f.Close()
			x.f = nil
			c.opened--
		}
	}
	return nil
}

// endSegLocked removes a segment that was given up while somebody read it.
func (c *Cache) endSegLocked(s *segment) {
	if !s.dead || s.refs > 0 {
		return
	}
	if s.f != nil {
		s.f.Close()
		s.f = nil
		c.opened--
	}
	os.Remove(filepath.Join(c.dir, s.id.file()))
}

func (c *Cache) dropLocked(s *segment) {
	e := c.segs[s.id]
	if e == nil || e.Value.(*segment) != s {
		return
	}
	c.segLRU.Remove(e)
	delete(c.segs, s.id)
	c.used -= popcount(s.have) * blockSize
	c.dirty = true
	s.dead = true
	c.endSegLocked(s)
}

func popcount(x uint64) int64 {
	var n int64
	for ; x != 0; x &= x - 1 {
		n++
	}
	return n
}

// writer puts fetched parts on this computer's disk.
func (c *Cache) writer() {
	defer close(c.done)
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	var marked <-chan time.Time
	for {
		select {
		case w := <-c.writes:
			c.write(w)
		case <-c.stop:
			for len(c.writes) > 0 {
				c.write(<-c.writes)
			}
			c.save()
			return
		case <-tick.C:
			c.save()
		case <-c.marks:
			if marked == nil {
				marked = time.After(markWait)
			}
		case <-marked:
			marked = nil
			c.save()
		}
	}
}

func (c *Cache) write(w diskWrite) {
	sid, bit := segID{w.id.ver, w.id.n / segBlocks}, uint64(1)<<(w.id.n%segBlocks)
	c.mu.Lock()
	var s *segment
	if e := c.segs[sid]; e != nil {
		s = e.Value.(*segment)
	} else {
		s = &segment{id: sid}
		c.segs[sid] = c.segLRU.PushFront(s)
	}
	if s.have&bit != 0 {
		c.mu.Unlock()
		return
	}
	if err := c.openLocked(s, true); err != nil {
		c.dropLocked(s)
		c.mu.Unlock()
		return
	}
	s.refs++
	c.mu.Unlock()
	sum := crc32.Checksum(w.data, castagnoli)
	_, err := s.f.WriteAt(w.data, w.id.n%segBlocks*blockSize)
	c.mu.Lock()
	defer c.mu.Unlock()
	s.refs--
	if err != nil {
		c.dropLocked(s)
		c.endSegLocked(s)
		return
	}
	if !s.dead {
		s.have |= bit
		s.checked |= bit
		s.sums[w.id.n%segBlocks] = sum
		c.used += blockSize
		c.dirty = true
	}
	c.endSegLocked(s)
	for c.used > c.limit && c.segLRU.Len() > 1 {
		c.dropLocked(c.segLRU.Back().Value.(*segment))
	}
}

// Adopt keeps a complete file that was just sent to the box, so reading it
// again costs nothing. The cache owns f from here on. safe says that a power
// cut does not take its content away.
func (c *Cache) Adopt(ver string, f *os.File, size int64, safe bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.locals[ver] = &local{name: f.Name(), size: size, safe: safe, f: f, used: time.Now()}
	c.dirty = true
	c.fewerLocked()
}

func (c *Cache) fewer() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fewerLocked()
}

// fewerLocked drops files that were just sent until they are not too many.
func (c *Cache) fewerLocked() {
	for {
		oldest, n, sum := c.oldestLocked(false)
		if sum <= c.limit/3 || n <= 1 {
			return
		}
		c.dropLocalLocked(oldest)
	}
}

// oldestLocked finds the one that was not read for the longest time, of those
// that are needed here or of the others, and how many and how big they are.
func (c *Cache) oldestLocked(needed bool) (oldest string, n int, sum int64) {
	stay := map[string]bool{}
	for _, x := range c.stays {
		stay[x.Ver] = true
	}
	for v, l := range c.locals {
		if stay[v] != needed {
			continue
		}
		n++
		sum += l.size
		if oldest == "" || l.used.Before(c.locals[oldest].used) {
			oldest = v
		}
	}
	return
}

// stay says which version of the file at p has to stay, or that none has to. It
// may be one that is adopted in a moment.
func (c *Cache) stay(p, ver string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := fold(p)
	if c.stays[k].Ver == ver {
		return
	}
	if ver == "" {
		c.dirty = true
		delete(c.stays, k)
		return
	}
	c.markLocked(stays{p, ver})
}

func (c *Cache) markLocked(x stays) {
	c.stays[fold(x.Path)], c.dirty = x, true
	select {
	case c.marks <- struct{}{}:
	default:
	}
}

// staying returns the version of the file at p that has to stay.
func (c *Cache) staying(p string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stays[fold(p)].Ver
}

// moved is for a file or folder that has another place now. What was there
// before has gone, unless it is this version of the file: then we had heard of
// this already.
func (c *Cache) moved(from, to, ver string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var all []stays
	for k, x := range c.stays {
		if k == fold(from) || within(k, from) {
			delete(c.stays, k)
			all = append(all, stays{to + x.Path[len(from):], x.Ver})
		}
	}
	if was := c.stays[fold(to)].Ver; was != "" && !wire.SameSave(was, ver) {
		c.dirty = true
		delete(c.stays, fold(to))
	}
	for _, x := range all {
		c.markLocked(x)
	}
}

func (c *Cache) dropLocalLocked(ver string) {
	if l := c.locals[ver]; l != nil {
		delete(c.locals, ver)
		l.dead = true
		c.dirty = true
		c.endLocalLocked(l)
	}
}

func (c *Cache) endLocalLocked(l *local) {
	if l.dead && l.refs == 0 && l.f != nil {
		l.f.Close()
		remove(l.name)
		l.f = nil
	}
}

type savedCache struct {
	Run    string
	Segs   []savedSeg // most recently used first
	Locals []savedLocal
	Stays  []stays
}

type savedSeg struct {
	Ver  string
	N    int64
	Have uint64
	Sums [segBlocks]uint32
}

type savedLocal struct {
	Ver, Name string
	Size      int64
	Safe      bool
}

// save writes down what is here. A power cut takes away nothing of that, and no
// file that has to stay. What cannot be written is tried again.
func (c *Cache) save() {
	c.saves.Lock()
	defer c.saves.Unlock()
	var unsafe []*local // the box had all of them before this computer's disk
	c.mu.Lock()
	for _, x := range c.stays {
		if l := c.locals[x.Ver]; l != nil && !l.safe {
			unsafe = append(unsafe, l)
		}
	}
	c.mu.Unlock()
	for _, l := range unsafe {
		if flush(l.name) == nil {
			c.mu.Lock()
			l.safe, c.dirty = true, true
			c.mu.Unlock()
		}
	}
	c.mu.Lock()
	if !c.dirty {
		c.mu.Unlock()
		return
	}
	c.dirty = false
	x := savedCache{Run: c.run, Stays: slices.Collect(maps.Values(c.stays))}
	for e := c.segLRU.Front(); e != nil; e = e.Next() {
		s := e.Value.(*segment)
		x.Segs = append(x.Segs, savedSeg{s.id.ver, s.id.n, s.have, s.sums})
	}
	for v, l := range c.locals {
		x.Locals = append(x.Locals, savedLocal{v, l.name, l.size, l.safe})
	}
	c.mu.Unlock()
	name := filepath.Join(c.dir, "index")
	f, err := os.Create(name + ".new")
	if err == nil {
		if err = gob.NewEncoder(f).Encode(x); err == nil {
			err = flushNote(f)
		}
		if e := f.Close(); err == nil {
			err = e
		}
	}
	if err == nil {
		err = os.Rename(name+".new", name)
	}
	if err != nil {
		c.mu.Lock()
		c.dirty = true
		c.mu.Unlock()
	}
}

func (c *Cache) load() {
	known := map[string]bool{"index": true}
	if f, err := os.Open(filepath.Join(c.dir, "index")); err == nil {
		var x savedCache
		err := gob.NewDecoder(f).Decode(&x)
		f.Close()
		if err == nil {
			for _, s := range x.Segs {
				seg := &segment{id: segID{s.Ver, s.N}, have: s.Have, sums: s.Sums}
				c.segs[seg.id] = c.segLRU.PushBack(seg)
				c.used += popcount(s.Have) * blockSize
				known[seg.id.file()] = true
			}
			for _, s := range x.Stays {
				c.stays[fold(s.Path)] = s
			}
			same := c.run != "" && x.Run == c.run
			for _, l := range x.Locals {
				if !same && !l.Safe {
					continue // after a power cut its content could be zeros
				}
				if fi, err := os.Stat(l.Name); err == nil && fi.Size() == l.Size {
					if f, err := os.Open(l.Name); err == nil {
						c.locals[l.Ver] = &local{name: l.Name, size: l.Size, safe: l.Safe, f: f, used: fi.ModTime()}
					}
				}
			}
		}
	}
	names, _ := os.ReadDir(c.dir)
	for _, n := range names {
		if !known[n.Name()] && strings.HasSuffix(n.Name(), ".seg") {
			os.Remove(filepath.Join(c.dir, n.Name()))
		}
	}
}

// Stats returns the counters.
func (c *Cache) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.Used, s.Rate, s.First, s.Target = c.used, c.meter.rate, c.meter.first, c.meter.target()
	return s
}

// Holds reports whether name is one of the files the cache owns.
func (c *Cache) Holds(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.locals {
		if l.name == name {
			return true
		}
	}
	return false
}

// Close stops fetching and saves what is known.
func (c *Cache) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.mu.Unlock()
	c.cancel()
	close(c.stop)
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.segs {
		if s := e.Value.(*segment); s.f != nil && s.refs == 0 {
			s.f.Close()
			s.f = nil
		}
	}
	for _, l := range c.locals {
		if l.f != nil && l.refs == 0 {
			l.f.Close()
			l.f = nil
		}
	}
}

// meter learns how fast the line is, to decide how much to ask for at once.
type meter struct {
	rate  float64       // bytes per second when the line was busy
	first time.Duration // how long the box takes to answer when nothing is in the way
	n     int64
	since time.Time
	low   int64 // the least that was on its way during this measurement
}

func (m *meter) target() int64 {
	t := int64(m.rate * (m.first + 60*time.Millisecond).Seconds() * 1.6)
	return min(16<<20, max(1<<20, t))
}

func (m *meter) answered(d time.Duration) {
	if m.first == 0 || d < m.first {
		m.first = d
	} else {
		m.first += (min(d, 4*m.first) - m.first) / 64
	}
}

func (m *meter) idle() { m.since = time.Time{} }

func (m *meter) got(n, flying int64) {
	now := time.Now()
	if m.since.IsZero() {
		m.since, m.n, m.low = now, 0, flying
		return // this part's bytes were on their way before we started the clock
	}
	m.n += n
	m.low = min(m.low, flying)
	d := now.Sub(m.since)
	if d < 200*time.Millisecond {
		return
	}
	got := float64(m.n) / d.Seconds()
	if got > m.rate {
		m.rate += (got - m.rate) * 0.5
	} else if m.low > 0 {
		m.rate += (got - m.rate) * 0.15 // only a busy line says anything about being slow
	}
	m.since, m.n, m.low = now, 0, flying
}
