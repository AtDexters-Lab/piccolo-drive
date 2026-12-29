package direct

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/sctp"
)

// Say brings our offer to the box, through the relay, and its answer back.
type Say func(ctx context.Context, id, offer string, part Part) (answer string, err error)

// ErrNoWay says that these two networks do not let us come straight to the box.
var ErrNoWay = errors.New("no way was found")

const (
	usualTime = 5 * time.Second // to find a way without many ports
	manyAfter = 1500 * time.Millisecond
	quietTime = 3 * time.Second // without an answer: the usual way is better for now
	deadTime  = 9 * time.Second
)

// Straight is a straight line to a box, as a visitor has it.
type Straight struct {
	*asker
	e     *end
	p     *peer
	quiet atomic.Bool
	once  sync.Once
	Took  time.Duration // to find it
}

// reach looks for the straight way to a box. ctx is only for the search. When
// nothing else helps, it tries many ports.
func reach(ctx context.Context, n network, lookup []string, say Say, vain *vain) (_ *Straight, err error) {
	e, err := newEnd(n, func() []string { return lookup }, first, six)
	if err != nil {
		return nil, err
	}
	p := e.newPeer(random(20))
	p.lead = true
	p.home = true // so its addresses in this home are good too
	ok := false
	defer func() {
		if !ok {
			p.leave()
			e.close()
		}
	}()
	e.stand()
	e.find(ctx)
	e.mu.Lock()
	e.enterLocked(p)
	e.mu.Unlock()
	e.known(ctx)
	told := p.mine()
	answer, err := say(ctx, p.id, p.words("0", told), Usual)
	if err != nil {
		return nil, err
	}
	o, err := readOffer(answer)
	if err != nil {
		return nil, err
	}
	p.far.Store(&o)
	p.learn(o.addrs)
	go p.seek(say, told, vain)
	select {
	case <-p.found:
	case <-p.ctx.Done():
		return nil, ErrNoWay
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := p.line.shake(ctx, e.own, o.print, true); err != nil {
		return nil, err
	}
	p.settle(p.now.Load())
	a, err := sctp.ClientContext(ctx, options[sctp.ClientOption](p.line)...)
	if err != nil {
		return nil, err
	}
	s, err := a.OpenStream(0, sctp.PayloadTypeWebRTCBinary)
	if err != nil {
		a.Close()
		return nil, err
	}
	ok = true
	l := &Straight{asker: &asker{sender: newSender(a, s), all: map[uint32]*asked{}}, e: e, p: p, Took: time.Since(p.since)}
	go l.listen()
	go l.watch()
	return l, nil
}

// mine says where the box can try to find us.
func (p *peer) mine() (all []place) {
	e := p.e
	home, _ := e.net.addresses()
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, d := range e.doors {
		if d.kind == six {
			all = append(all, place{netip.AddrPortFrom(d.at, d.c.port()), "host", 65535})
			continue
		}
		if d.kind == first {
			for _, a := range home {
				all = append(all, place{netip.AddrPortFrom(a, d.c.port()), "host", 60000})
			}
		}
		for i, s := range d.spots() {
			all = append(all, place{s, "srflx", 65000 - 1000*int(d.kind) - i})
		}
	}
	return all
}

// seek knocks at the doors of the box until one opens.
func (p *peer) seek(say Say, told []place, vain *vain) {
	defer func() {
		if p.now.Load() == nil {
			p.stop()
		}
	}()
	for since, asked := time.Now(), false; ; {
		t, wait := time.Since(since), time.Second
		switch {
		case t > usualTime:
			return
		case t < time.Second:
			wait = 100 * time.Millisecond
		case t < 6*time.Second:
			wait = 300 * time.Millisecond
		}
		p.askAll()
		// A server has answered late, so the box does not know this one yet.
		if now := p.mine(); slices.ContainsFunc(now, func(a place) bool {
			return !slices.ContainsFunc(told, func(b place) bool { return a.at == b.at })
		}) {
			told = now
			go say(p.ctx, p.id, p.words("0", now), Usual)
		}
		if t > manyAfter && !asked {
			if asked = true; !vain.lately(p.e.from()) {
				p.withMany(say, vain)
				return
			}
		}
		select {
		case <-p.found:
			return
		case <-p.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// from is the address we have on the internet.
func (e *end) from() netip.Addr {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, d := range e.doors {
		if all := d.spots(); len(all) > 0 {
			return all[0].Addr()
		}
	}
	return netip.Addr{}
}

// askAll asks the box on all usual ways.
func (p *peer) askAll() {
	p.e.mu.RLock()
	doors := slices.Clone(p.e.doors)
	p.e.mu.RUnlock()
	now := p.now.Load()
	for _, d := range doors {
		if d.kind == waiting { // it does what its name says
			continue
		}
		for _, a := range p.known() {
			if a.Addr().Is4() == (d.kind != six) {
				p.ask(d, a, 0, now != nil && now.way == way{d, a})
			}
		}
	}
}

// withMany is for networks that give every conversation another port, see many.go.
func (p *peer) withMany(say Say, vain *vain) {
	e, from := p.e, p.e.from()
	theirs := p.far.Load().changes
	if theirs && e.changes() || p.far.Load().usual {
		return // nobody can be told where the other one is, or the box does not want this
	}
	if theirs {
		e.mu.Lock()
		e.kinds = append(e.kinds, waiting)
		e.mu.Unlock()
		e.stand()
		e.count(p.ctx)
		e.known(p.ctx)
	}
	for range mostRounds {
		part, at := Opens, p.mine()
		if theirs {
			part, at = Tries, places(e.openFor(p.ctx, p))
		} else {
			p.fresh()
		}
		if p.there() {
			return
		}
		answer, err := say(p.ctx, p.id, p.words("0", at), part)
		var o offer
		if err == nil {
			o, err = readOffer(answer)
		}
		if err == nil { // else the box has not heard of it, and it was no try
			vain.at(from, time.Now())
			if theirs {
				p.hint(o.near)
			} else {
				p.tryAt(o.addrs)
			}
			p.askAll()
		}
		select {
		case <-p.found:
			return
		case <-p.ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// watch keeps the line open and notices when it breaks: when somebody leaves
// for another network, or closes the laptop.
func (l *Straight) watch() {
	defer l.Close()
	p := l.p
	for n := 0; ; n++ {
		select {
		case <-p.ctx.Done():
			return
		case <-p.line.done:
			return
		case <-time.After(time.Second):
		}
		silent := time.Duration(0)
		if open := p.open.Load(); open != 0 {
			silent = time.Since(time.Unix(0, open))
		}
		if silent > deadTime {
			return
		}
		if quiet := silent > quietTime; quiet != l.quiet.Load() {
			if l.quiet.Store(quiet); quiet {
				l.fail()
			}
		}
		if silent > 1500*time.Millisecond {
			p.askAll() // perhaps there is another way now
		}
		if silent > 0 || n%5 == 0 || l.busy() {
			x := p.now.Load()
			p.ask(x.d, x.to, 0, true)
		}
	}
}

// On says whether the line can be used now.
func (l *Straight) On() bool { return !l.quiet.Load() && l.p.ctx.Err() == nil }

// Done is closed when the line has ended.
func (l *Straight) Done() <-chan struct{} { return l.p.ctx.Done() }

// How says in words which way it is.
func (l *Straight) How() string { return l.p.how() }

func (l *Straight) Close() error {
	l.once.Do(func() {
		l.p.leave()
		l.a.Close()
		l.e.close()
	})
	return nil
}

// RoundTrip asks the box. After ErrBroken the usual way is left.
func (l *Straight) RoundTrip(r *http.Request) (*http.Response, error) {
	if !l.On() {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, ErrBroken
	}
	return l.asker.RoundTrip(r)
}
