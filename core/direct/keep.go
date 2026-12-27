package direct

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Line is the way to one box: straight whenever that is possible, and otherwise
// the usual one, through the relay. A http.Client can use it like any other.
type Line struct {
	usual http.RoundTripper
	say   Say
	net   network
	now   atomic.Pointer[Straight]
	away  atomic.Bool // the usual way does not work either
	again chan struct{}
	vain  vain
}

func NewLine(usual http.RoundTripper, say Say) *Line {
	return &Line{usual: usual, say: say, net: system{}, again: make(chan struct{}, 1)}
}

// RoundTrip asks the box. A question that a straight line did not answer goes
// the usual way, unless its content is gone by then.
func (l *Line) RoundTrip(r *http.Request) (*http.Response, error) {
	if s := l.now.Load(); s != nil && s.On() {
		a, err := s.RoundTrip(r)
		if err == nil || r.Body != nil || r.Context().Err() != nil || !errors.Is(err, ErrBroken) {
			return a, err
		}
	}
	a, err := l.usual.RoundTrip(r)
	if err != nil {
		if r.Context().Err() == nil {
			l.away.Store(true)
		}
	} else if l.away.Swap(false) { // the box is back
		select {
		case l.again <- struct{}{}:
		default:
		}
	}
	return a, err
}

func (l *Line) CloseIdleConnections() {
	if c, ok := l.usual.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// Straight says whether what is asked now goes straight to the box.
func (l *Line) Straight() bool {
	s := l.now.Load()
	return s != nil && s.On()
}

// Keep has a straight line open whenever it can, until ctx ends. lookup returns
// the servers that tell us where they see us. The box names them if there is a
// reason to look for another way than the usual one.
func (l *Line) Keep(ctx context.Context, lookup func() []string) {
	pauses := []time.Duration{4 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute}
	for bad := 0; ctx.Err() == nil; {
		select { // what was said before we look is no news
		case <-l.again:
		default:
		}
		here, servers := l.here(), lookup()
		if len(servers) == 0 {
			l.wait(ctx, time.Minute, here)
			continue
		}
		c, cancel := context.WithTimeout(ctx, 40*time.Second)
		s, err := reach(c, l.net, servers, l.say, &l.vain)
		cancel()
		since, pause := time.Now(), 300*time.Millisecond
		if err == nil {
			log.Printf("straight to the box after %v, %s", s.Took.Round(time.Millisecond), s.How())
			l.vain.at(s.e.from(), time.Time{})
			l.now.Store(s)
			select {
			case <-s.Done():
			case <-ctx.Done():
				s.Close()
			}
			l.now.Store(nil)
			log.Printf("the straight line has ended after %v", time.Since(since).Round(time.Second))
		} else if ctx.Err() == nil && bad == 0 {
			log.Printf("not straight to the box: %v", err)
		}
		if err == nil && time.Since(since) > 20*time.Second {
			bad = 0
		} else {
			pause = pauses[min(bad, len(pauses)-1)]
			bad++
		}
		if l.wait(ctx, pause, here) {
			bad = 0
		}
	}
}

// wait waits for the next try. It returns early, and says so, when there is a
// reason to believe that it is different now.
func (l *Line) wait(ctx context.Context, pause time.Duration, here []netip.Addr) bool {
	for end := time.Now().Add(pause); time.Now().Before(end); {
		select {
		case <-ctx.Done():
			return false
		case <-l.again:
			return true
		case <-time.After(min(3*time.Second, time.Until(end))):
		}
		if !slices.Equal(here, l.here()) { // this computer is in another network now
			return true
		}
	}
	return false
}

// here is where this computer is.
func (l *Line) here() []netip.Addr {
	all, six := l.net.addresses()
	return append(all, six)
}

// vain remembers where many ports did not help. They are a lot of work for the
// routers on both sides, so from there they are not tried again for ten minutes.
type vain struct {
	mu   sync.Mutex
	last map[netip.Addr]time.Time
}

func (v *vain) at(from netip.Addr, t time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.last == nil {
		v.last = map[netip.Addr]time.Time{}
	}
	v.last[from] = t
}

func (v *vain) lately(from netip.Addr) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return time.Since(v.last[from]) < 10*time.Minute
}
