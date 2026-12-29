package link

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// ErrFull says that this computer has no room for more.
var ErrFull = errors.New("there is not enough room on this computer")

// leaveFree is left alone for everything else on this computer. If there is
// little from the start, it is a third of that.
const leaveFree = 5 << 30

// room keeps what we store here from filling up this computer. What has been
// sent makes way for what comes next, so a program that writes faster than the
// line waits a little instead of failing.
type room struct {
	free  func() int64 // what is left on the disk with our folder; nil if nobody knows
	c     *Cache
	o     *Outbox
	shelf atomic.Pointer[Shelf] // with the other disks that this computer uses

	mu   sync.Mutex
	at   time.Time
	left int64 // what may still be written, as far as we know
}

// caches returns what this computer keeps of this disk, and then of the others.
func (r *room) caches() []*Cache {
	all := []*Cache{r.c}
	if s := r.shelf.Load(); s != nil {
		all = append(all, s.caches(r.c)...)
	}
	return all
}

// size is how much all of that is.
func (r *room) size() (n int64) {
	for _, c := range r.caches() {
		n += c.Size()
	}
	return n
}

// shrink is like Cache.shrink, but if that is not enough, it goes on with what is kept of
// other disks. What is still needed goes last, wherever it is from.
func (r *room) shrink(n int64, all bool) (going int64, gone <-chan struct{}) {
	caches := r.caches()
	of := make([]int64, len(caches))
	for _, last := range []bool{false, true} {
		if last && going >= n {
			break
		}
		for i, c := range caches {
			if last && !all || i > 0 && going >= n {
				break
			}
			going -= of[i]
			x, soon := c.shrink(n-going, last)
			if of[i], going = x, going+x; soon != nil {
				gone = soon
			}
		}
	}
	return going, gone
}

func (r *room) lookLocked() {
	if time.Since(r.at) < 300*time.Millisecond {
		return
	}
	free := r.free()
	r.left = free - min(leaveFree, (free+r.size()+r.o.size(nil))/3)
	r.at = time.Now()
}

// now is how many bytes can be written without waiting.
func (r *room) now() int64 {
	if r.free == nil {
		return math.MaxInt64
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookLocked()
	return r.left
}

// clear reports whether n bytes can be written once what is not needed here has made way.
func (r *room) clear(n int64) bool {
	if r.free == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.at = time.Time{}
	if r.lookLocked(); r.left >= n {
		return true
	}
	going, _ := r.shrink(n-r.left, false)
	r.at = time.Time{}
	return r.left+going >= n
}

// take waits until n more bytes can be written for d.
func (r *room) take(ctx context.Context, d *Draft, n int64) error {
	if r.free == nil {
		return nil
	}
	last, since, began := int64(-1), time.Now(), time.Now()
	for {
		r.mu.Lock()
		r.lookLocked()
		if r.left >= n {
			r.left -= n
			r.mu.Unlock()
			return nil
		}
		going, gone := r.shrink(n-r.left, true)
		if going > 0 {
			r.at, began = time.Time{}, time.Now()
		}
		r.mu.Unlock()
		files, left := r.o.leaving(d)
		if left != last {
			last, since = left, time.Now()
		}
		// What was just deleted takes a moment to go.
		if files == 0 && time.Since(began) > time.Second || time.Since(since) > Patience/2 {
			return ErrFull
		}
		select {
		case <-ctx.Done():
			return ErrFull
		case <-gone:
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// could reports whether d may become n bytes bigger, once everything else has
// made way.
func (r *room) could(d *Draft, n int64) bool {
	if r.free == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookLocked()
	return r.left+r.size()+r.o.size(d) >= n
}

// watch gives back what we keep if other programs fill up this computer.
func (r *room) watch(ctx context.Context) {
	for r.free != nil {
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
		r.mu.Lock()
		r.lookLocked()
		if r.left < 0 && r.c.Shrink(-r.left) > 0 {
			r.at = time.Time{}
		}
		r.mu.Unlock()
	}
}

// size returns how much this computer keeps until it has been sent, apart
// from one file.
func (o *Outbox) size(except *Draft) (n int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, d := range o.drafts {
		if d != except {
			d.mu.Lock()
			n += d.dirty.Len()
			d.mu.Unlock()
		}
	}
	return n
}

// leaving returns how many other files make way as soon as they have been
// sent, and how much of them is still to go.
func (o *Outbox) leaving(except *Draft) (files int, left int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, d := range o.drafts {
		if d == except {
			continue
		}
		d.mu.Lock()
		if d.writers == 0 {
			files++
			left += d.dirty.Len() - d.sent.Within(0, d.size).Len()
		}
		d.mu.Unlock()
	}
	return files, left
}

// Size returns how much room the cache takes on this computer's disk.
func (c *Cache) Size() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.used + c.leaving
	for _, l := range c.locals {
		n += l.size
	}
	for _, s := range c.spares {
		n += s.size
	}
	return n
}

// Shrink forgets at least n bytes, if there are so many: first the files that
// were just sent, then what was not read for the longest time, then spare files,
// and last the files that are still needed here. What is about to be deleted
// anyway counts too. It returns how much that is altogether.
func (c *Cache) Shrink(n int64) int64 {
	going, _ := c.shrink(n, true)
	return going
}

// shrink also returns what is closed as soon as all of that has gone.
func (c *Cache) shrink(n int64, all bool) (going int64, gone <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	locals := func(stay bool) {
		for c.leaving < n {
			oldest, _, _ := c.oldestLocked(stay)
			if oldest == "" {
				return
			}
			c.dropLocalLocked(oldest)
		}
	}
	locals(false)
	for c.leaving < n && c.segLRU.Len() > 0 {
		c.dropLocked(c.segLRU.Back().Value.(*segment))
	}
	for c.leaving < n && len(c.spares) > 0 {
		c.dropSpareLocked(c.spares[0])
	}
	if all {
		locals(true)
	}
	return c.leaving, c.thrown
}

// Spare is a file on this computer that nobody here has asked for. It stays as long as there
// is room, and makes way when a program needs that, or when other programs fill up this
// computer.
type Spare struct {
	c    *Cache
	name string
	size int64
	gone chan struct{}
}

// Spare looks after such a file, which has n bytes so far. Its name must never come back.
func (c *Cache) Spare(name string, n int64) *Spare {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := &Spare{c, name, n, make(chan struct{})}
	c.spares = append(c.spares, s)
	return s
}

// Grow says that it has n more bytes now.
func (s *Spare) Grow(n int64) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	s.size += n
}

// Gone is closed when it has to make way. Whoever has the file open closes it then, because
// Windows does not delete it before.
func (s *Spare) Gone() <-chan struct{} { return s.gone }

// Drop deletes it.
func (s *Spare) Drop() {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	s.c.dropSpareLocked(s)
}

func (c *Cache) dropSpareLocked(s *Spare) {
	i := slices.Index(c.spares, s)
	if i < 0 {
		return
	}
	c.spares = slices.Delete(c.spares, i, i+1)
	c.leaving += s.size
	close(s.gone)
	c.throwLocked(rubbish{name: s.name, size: s.size})
}
