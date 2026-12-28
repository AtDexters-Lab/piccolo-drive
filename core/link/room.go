package link

import (
	"context"
	"errors"
	"sync"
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
	free func() int64 // what is left on the disk with our folder; nil if nobody knows
	c    *Cache
	o    *Outbox

	mu   sync.Mutex
	at   time.Time
	left int64 // what may still be written, as far as we know
}

func (r *room) lookLocked() {
	if time.Since(r.at) < 300*time.Millisecond {
		return
	}
	free := r.free()
	r.left = free - min(leaveFree, (free+r.c.Size()+r.o.size(nil))/3)
	r.at = time.Now()
}

// fits reports whether n bytes can be written without waiting.
func (r *room) fits(n int64) bool {
	if r.free == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookLocked()
	return r.left >= n
}

// clear is the same, but what is not needed here makes way first.
func (r *room) clear(n int64) bool {
	if r.free == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.at = time.Time{}
	if r.lookLocked(); r.left < n && r.c.shrink(n-r.left, false) > 0 {
		r.at = time.Time{}
		r.lookLocked()
	}
	return r.left >= n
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
		if r.c.Shrink(n-r.left) > 0 {
			r.at = time.Time{}
			r.mu.Unlock()
			continue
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
	return r.left+r.c.Size()+r.o.size(d) >= n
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

// Size returns how much the cache keeps on this computer's disk.
func (c *Cache) Size() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.used
	for _, l := range c.locals {
		n += l.size
	}
	return n
}

// Shrink forgets at least n bytes, if there are so many: first the files that
// were just sent, then what was not read for the longest time, and last the
// files that are still needed here.
func (c *Cache) Shrink(n int64) int64 { return c.shrink(n, true) }

func (c *Cache) shrink(n int64, all bool) (gone int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	locals := func(stay bool) {
		for gone < n {
			oldest, _, _ := c.oldestLocked(stay)
			if oldest == "" {
				return
			}
			gone += c.locals[oldest].size
			c.dropLocalLocked(oldest)
		}
	}
	locals(false)
	for gone < n && c.segLRU.Len() > 0 {
		before := c.used
		c.dropLocked(c.segLRU.Back().Value.(*segment))
		gone += before - c.used
	}
	if all {
		locals(true)
	}
	return gone
}
