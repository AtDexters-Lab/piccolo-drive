package direct

import (
	"context"
	"errors"
	"log"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// Some providers and many company networks give every conversation another
// port, so nobody can be told which port a visitor from there will have. What
// is known is the address. So one end opens its home's routers for some
// thousand ports of that address, the way the waiting door does it for one.
// Then the other end begins many conversations at once, and one of them has a
// port that is open: with 4,000 of 64,000 ports open that is so in 98 of 100
// rounds for the 64 of our app, and in 78 for the 24 of a browser. Airtel's
// lines use 31,000 ports, so there it is 100 and 96.
//
// The end that opens is the one whose own doors have the same port for
// everybody. If both have, it is the box, because browsers cannot do it.
//
// It opens them all in one go, before anybody knocks, and from a new door that
// nobody has knocked at. For after many knocks in vain, something on the line of
// our test home refuses what is opened from the same door later (measured on 27
// December 2026: 24 do no harm, 64 do, and it lasts until half a minute after
// the last one). What was open before stays so. Whoever does not get in knocks
// again from other ports.
const (
	mostRounds = 5
	mostTries  = 64 // of our app and the box; a browser has fewer, see page/direct.js
	mostPorts  = 4000
	eachStep   = 50 // ports at a time, so that no router has too much to do at once
	stepTime   = 20 * time.Millisecond
	openTime   = 20 * time.Second // routers close them after 30
	mostSeries = 3                // for so many addresses at a time
	samples    = 16
)

// series is what we have opened for one address.
type series struct {
	since time.Time
	mu    sync.Mutex
	near  []uint16      // ports they were seen with
	left  []kind        // of doors that could help too
	doors []*door       // from which ports are open
	ready chan struct{} // the last one is
	when  time.Time     // and since then, or zero
}

// guess remembers which ports were opened.
type guess [1 << 16 / 64]uint64

func (g *guess) has(port uint16) bool { return g[port/64]&(1<<(port%64)) != 0 }

// next draws one more. Half of them are close to ports that were seen, because
// some providers give out ports in small blocks. The other half is from the
// whole range that they seem to come from.
func (g *guess) next(near []uint16) uint16 {
	lo, hi := 1024, 65535
	if n := len(near); n >= 8 {
		a, b := int(slices.Min(near)), int(slices.Max(near))
		more := 3 * (b - a) / (n - 1)
		lo, hi = max(lo, a-more), min(hi, b+more)
	}
	for range 100 {
		x := lo + rand.IntN(hi-lo+1)
		if len(near) > 0 && rand.IntN(2) == 0 {
			x = int(near[rand.IntN(len(near))]) + rand.IntN(1025) - 512
		}
		if x >= 1024 && x <= 65535 && !g.has(uint16(x)) {
			g[x/64] |= 1 << (x % 64)
			return uint16(x)
		}
	}
	return 0
}

// hint adds ports the other end was seen with.
func (p *peer) hint(some []uint16) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, x := range some {
		if len(p.near) < 4*samples && !slices.Contains(p.near, x) {
			p.near = append(p.near, x)
		}
	}
}

// openFor opens some thousand ports for the other end, waits until it can come,
// and returns the doors it can come to. Others from the same address join in.
func (e *end) openFor(ctx context.Context, p *peer) (doors []*door) {
	p.mu.Lock()
	near := slices.Clone(p.near)
	var at []netip.Addr
	for _, a := range p.addrs {
		if public(a) {
			near = append(near, a.Port())
			if !slices.Contains(at, a.Addr()) && len(at) < 2 {
				at = append(at, a.Addr())
			}
		}
	}
	p.mu.Unlock()
	for _, a := range at {
		s := e.series(a, near)
		if s == nil {
			continue
		}
		select {
		case <-s.open(e, p, a):
		case <-ctx.Done():
		case <-p.ctx.Done():
		}
		s.mu.Lock()
		doors = append(doors, s.doors...)
		s.mu.Unlock()
	}
	return doors
}

// series returns what is open for this address, or begins with it. If it is
// for too many already, there is none.
func (e *end) series(to netip.Addr, near []uint16) *series {
	e.mu.Lock()
	defer e.mu.Unlock()
	if s := e.many[to]; s != nil && time.Since(s.since) < e.openTime {
		s.hears(near)
		return s
	}
	n := 0
	for a, x := range e.many {
		if a != to && time.Since(x.since) < e.openTime {
			n++
		}
	}
	if n >= mostSeries {
		return nil
	}
	// Packets that expire behind our routers are right where the provider lets
	// everybody in who knows the port. Where it is as strict as a router, they
	// have to get past it too, and that spoils it with the others.
	s := &series{since: time.Now(), near: near, left: []kind{waiting, first}}
	if e.keeps == no {
		s.left = s.left[:1]
	}
	e.many[to] = s
	return s
}

// hears adds ports they were seen with.
func (s *series) hears(some []uint16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range some {
		if len(s.near) < 8*samples && !slices.Contains(s.near, x) {
			s.near = append(s.near, x)
		}
	}
}

// open opens ports from one more door if there is another kind that could help
// and the others did not.
func (s *series) open(e *end, p *peer, to netip.Addr) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ready != nil && (s.when.IsZero() || time.Since(s.when) < 700*time.Millisecond || len(s.left) == 0) {
		return s.ready // it is under way, or was just done
	}
	k := s.left[0]
	s.left = s.left[1:]
	s.ready, s.when = make(chan struct{}), time.Time{}
	go s.run(e, p, to, k)
	return s.ready
}

func (s *series) run(e *end, p *peer, to netip.Addr, k kind) {
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.when = time.Now()
		close(s.ready)
	}()
	d, err := e.spare(p.ctx, k)
	if err != nil {
		log.Printf("no door for many ports: %v", err)
		return
	}
	e.mu.RLock()
	far, ports := e.routers+1, mostPorts
	e.mu.RUnlock()
	if k == first {
		far, ports = 0, mostPorts/2 // they take room at the provider too
	}
	var tried guess
	began, b := time.Now(), ask(p.far.Load(), p, false) // one for all, because a small processor needs time for each
	for done := 0; done < ports && p.ctx.Err() == nil; done += eachStep {
		time.Sleep(time.Until(began.Add(time.Duration(done/eachStep) * stepTime)))
		s.mu.Lock()
		var some [eachStep]uint16
		for i := range some {
			some[i] = tried.next(s.near)
		}
		s.mu.Unlock()
		for _, x := range some {
			if x != 0 {
				d.c.write(b, netip.AddrPortFrom(to, x), far)
			}
		}
	}
	log.Printf("%d ports opened for one address in %v", ports, time.Since(began).Round(time.Millisecond))
	s.mu.Lock()
	s.doors = append(s.doors, d)
	s.mu.Unlock()
}

// spare makes a new door, and waits until it knows its address.
func (e *end) spare(ctx context.Context, k kind) (*door, error) {
	d, err := e.door(k, netip.IPv4Unspecified())
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	if e.stopped {
		d.c.close()
		err = net.ErrClosed
	} else {
		e.spares = append(e.spares, d)
	}
	e.mu.Unlock()
	if e.known(ctx, d); err == nil && len(d.spots()) == 0 {
		err = errors.New("no server says where it is seen")
	}
	return d, err
}

func (e *end) isSpare(d *door) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Contains(e.spares, d)
}

// tidy closes the spare doors nobody comes through any more.
func (e *end) tidy() {
	e.mu.Lock()
	defer e.mu.Unlock()
	long, used := 2*e.openTime, map[*door]bool{}
	for _, p := range e.names {
		if x := p.now.Load(); x != nil {
			used[x.d] = true
		}
	}
	e.spares = slices.DeleteFunc(e.spares, func(d *door) bool {
		over := time.Since(d.since) > long && !used[d]
		if over {
			d.c.close()
		}
		return over
	})
	for a, s := range e.many {
		if time.Since(s.since) > long {
			delete(e.many, a)
		}
	}
}

// places says where these doors are.
func places(doors []*door) (all []place) {
	for _, d := range doors {
		for i, s := range d.spots() {
			all = append(all, place{s, "srflx", 65000 - 1000*int(d.kind) - i})
		}
	}
	return all
}

func public(a netip.AddrPort) bool {
	return a.Addr().Is4() && !a.Addr().IsPrivate() && !shared.Contains(a.Addr())
}

// fresh takes many new doors, each of which gets another port, and closes the
// ones before. It returns some of the ports they were seen with.
func (p *peer) fresh() {
	if p.there() {
		return
	}
	var all []*door
	for range mostTries {
		if d, err := p.e.door(one, netip.IPv4Unspecified()); err == nil {
			all = append(all, d)
		}
	}
	p.settle(p.now.Load())
	p.mu.Lock()
	p.tries = append(p.tries, all...)
	p.mu.Unlock()
	if p.ctx.Err() != nil { // we came too late
		p.settle(nil)
		return
	} else if p.there() {
		p.settle(p.now.Load())
		return
	}
	some := all[:min(samples, len(all))]
	ctx, cancel := context.WithTimeout(p.ctx, 400*time.Millisecond)
	defer cancel()
	p.e.known(ctx, some...)
}

// seen are ports that we were seen with lately.
func (p *peer) seen() (ports []uint16) {
	p.mu.Lock()
	all := slices.Clone(p.tries)
	p.mu.Unlock()
	for _, d := range all[:min(samples, len(all))] {
		for _, a := range d.spots() {
			ports = append(ports, a.Port())
		}
	}
	return ports
}

// tryAt sends all new doors to these places. A packet can get lost, but a door
// that has come too early does not get in later either, so there are few
// repetitions and then other doors.
func (p *peer) tryAt(places []netip.AddrPort) {
	p.mu.Lock()
	all := slices.Clone(p.tries)
	p.mu.Unlock()
	for _, pause := range []time.Duration{0, 100 * time.Millisecond, 250 * time.Millisecond} {
		select {
		case <-p.ctx.Done():
			return
		case <-time.After(pause):
		}
		if p.now.Load() != nil {
			return
		}
		for i, d := range all {
			for _, a := range places {
				if public(a) {
					p.ask(d, a, 0, false)
				}
			}
			if i%16 == 15 {
				time.Sleep(5 * time.Millisecond)
			}
		}
	}
}

// settle closes all these doors but the one that is used.
func (p *peer) settle(x *path) {
	p.mu.Lock()
	all := p.tries
	p.tries = nil
	if x != nil && x.d.kind == one {
		p.tries = []*door{x.d}
	}
	p.mu.Unlock()
	for _, d := range all {
		if x == nil || d != x.d {
			d.c.close()
		}
	}
}
