package share

import (
	"slices"
	"sync"
	"time"
)

// crowd knows who has the disk open right now. Everybody who does asks for
// news all the time, so whoever has stopped asking is gone.
type crowd struct {
	mu  sync.Mutex
	all []*visitor // who came first is first
	n   int64      // changes when somebody comes or goes
}

type visitor struct {
	person
	last time.Time
}

const goneAfter = 40 * time.Second // they ask again after 25 at the latest

// here notes that somebody is asking. It reports whether that is news.
func (c *crowd) here(who person) bool {
	if who.name == "" || who.device == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, v := range c.all {
		if v.device == who.device {
			v.last = time.Now()
			if v.name == who.name {
				return false
			}
			v.name = who.name
			c.n++
			return true
		}
	}
	c.all = append(c.all, &visitor{who, time.Now()})
	c.n++
	return true
}

// others returns the names of everybody else who is here, and a number that
// says whether that is the same as last time.
func (c *crowd) others(who person) (names []string, n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked()
	for _, v := range c.all {
		if v.device != who.device && !slices.Contains(names, v.name) {
			names = append(names, v.name)
		}
	}
	return names, c.n
}

func (c *crowd) now() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked()
	return c.n
}

func (c *crowd) sweepLocked() {
	was := len(c.all)
	c.all = slices.DeleteFunc(c.all, func(v *visitor) bool { return time.Since(v.last) > goneAfter })
	if len(c.all) != was {
		c.n++
	}
}
