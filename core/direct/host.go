package direct

import (
	"cmp"
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/pion/sctp"
)

const (
	mostVisitors  = 100
	mostSeekers   = 100              // who have found no way yet
	mostStrangers = 24               // the same, see Strangers
	mostLines     = 300              // of browsers that try with many, see many.go
	silence       = 30 * time.Second // then a visitor is gone
)

// Host has the doors, and the visitors who came through them.
type Host struct {
	*end
	serve http.Handler
	ids   map[string]*peer // by the name the visitor gave; mu is for this too
}

// New prepares it. What visitors ask is answered by serve.
func New(serve http.Handler, lookup func() []string) (*Host, error) {
	return newHost(system{}, serve, lookup)
}

func newHost(n network, serve http.Handler, lookup func() []string) (*Host, error) {
	e, err := newEnd(n, lookup, waiting, first, second, six)
	if err != nil {
		return nil, err
	}
	return &Host{end: e, serve: serve, ids: map[string]*peer{}}, nil
}

// Strangers is for a link that everybody can have. Fewer visitors look for a way
// at the same time, and only the usual one: with the others the tables of the
// routers at home get full, and everybody there needs those. Nobody hears of our
// address in there either.
func (h *Host) Strangers() { h.usual = true }

// Lookup returns the servers that visitors ask where they are seen.
func (h *Host) Lookup() []string { return h.lookup() }

// Run keeps the doors open until ctx ends.
func (h *Host) Run(ctx context.Context) {
	defer h.shut()
	for n := 0; ; n++ {
		h.round(ctx, n)
		wait := roundTime
		if n < 3 { // the first question may get lost
			wait = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (h *Host) round(ctx context.Context, n int) {
	h.stand()
	h.mu.RLock()
	none, was := len(h.servers) == 0, h.routers
	h.mu.RUnlock()
	if n%15 == 0 || none { // names seldom change
		if len(h.find(ctx)) > 0 {
			if is := h.count(ctx); is != was || n == 0 {
				log.Printf("routers at home: %d", is)
			}
		}
	}
	h.look()
	h.sweep()
	h.tidy()
}

var (
	ErrFull  = errors.New("too many visitors at the same time")
	errUsual = errors.New("only the usual way is open here")
)

// Part is what the box shall do so that a visitor finds a way.
type Part string

const (
	Usual Part = ""
	Opens Part = "opens" // open the doors for many ports, because the visitor tries with many
	Tries Part = "tries" // try with many ports, because the visitor opens its doors for them
)

// Offer takes a visitor's offer and returns the answer. With the same id again
// it takes more addresses of the same visitor. If who is not empty, the log
// speaks of the visitor by it, and says the address.
func (h *Host) Offer(ctx context.Context, id, who, sdp string, part Part) (string, error) {
	if h.usual && part != Usual {
		return "", errUsual
	}
	o, err := readOffer(sdp)
	if err != nil {
		return "", err
	}
	h.mu.RLock()
	v := h.ids[id]
	h.mu.RUnlock()
	if v == nil {
		h.known(ctx)
		v = h.newPeer(id)
		v.who = who
		v.one = part == Opens // with our app, the usual offer has come before
		v.far.Store(&o)
		v.said = v.answer(v.places())
		v.learn(o.addrs)
		if err := h.enter(v); err != nil {
			return "", err
		}
		if !v.one {
			v.knock(0) // before our answer is on its way
		}
		go h.run(v)
	} else if v.far.Load().name != o.name {
		return "", errOffer
	} else {
		v.learn(o.addrs)
	}
	if v.there() {
		return v.said, nil
	}
	v.hint(o.near)
	switch part {
	case Opens:
		return v.answer(places(h.openFor(ctx, v))), nil
	case Tries:
		v.fresh()
		go v.tryAt(o.addrs)
		return v.answer(nil), nil
	}
	return v.said, nil
}

// enter lets a visitor in if there is room.
func (h *Host) enter(v *peer) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	visitors, seekers, most := 0, 0, mostSeekers
	if h.usual {
		most = mostStrangers
	}
	for _, x := range h.ids {
		if x.there() {
			visitors++
		} else if x.one == v.one {
			seekers++
		}
	}
	if v.one {
		most = mostLines
	}
	if visitors >= mostVisitors || seekers >= most {
		return ErrFull
	}
	if !h.enterLocked(v) {
		return net.ErrClosed
	}
	h.ids[v.id] = v
	return nil
}

func (p *peer) answer(places []place) string {
	return p.words(p.far.Load().mid, places)
}

// places says where the visitor can try to find us. IPv6 has the highest rank.
func (p *peer) places() []place {
	e := p.e
	e.mu.RLock()
	defer e.mu.RUnlock()
	home, _ := e.net.addresses()
	var all []place
	for _, d := range e.doors {
		if d.kind == six {
			all = append(all, place{netip.AddrPortFrom(d.at, d.c.port()), "host", 65535})
			continue
		}
		for i, s := range d.spots() {
			all = append(all, place{s, "srflx", 65000 - 1000*int(d.kind) - i})
			if !e.usual && slices.ContainsFunc(p.far.Load().addrs, func(a netip.AddrPort) bool { return a.Addr() == s.Addr() }) {
				p.home = true
			}
		}
	}
	// Browsers ask people before they look for something in their own network,
	// so only visitors from the same home hear of our address in there.
	if p.home {
		for _, d := range e.doors {
			if d.kind == first {
				for _, a := range home {
					all = append(all, place{netip.AddrPortFrom(a, d.c.port()), "host", 60000})
				}
			}
		}
	}
	slices.SortStableFunc(all, func(a, b place) int { return cmp.Or(strings.Compare(a.kind, b.kind), b.rank-a.rank) })
	return all
}

// knock speaks to the visitor through each door as it should at this time
// after the offer.
func (p *peer) knock(t time.Duration) {
	p.mu.Lock()
	addrs := slices.Clone(p.addrs)
	open := time.Since(p.knocked) > 8*time.Second
	if open {
		p.knocked = time.Now()
	}
	p.mu.Unlock()
	p.e.mu.RLock()
	doors, hops := slices.Clone(p.e.doors), p.e.routers+1
	p.e.mu.RUnlock()
	for _, d := range doors {
		times, far := 1, 0
		switch d.kind {
		case waiting:
			if !open {
				continue
			}
			times, far = 2, hops
		case second:
			if t < 700*time.Millisecond {
				continue
			}
		}
		for range times {
			for _, a := range addrs {
				if a.Addr().Is4() == (d.kind != six) {
					p.ask(d, a, far, false)
				}
			}
		}
	}
}

func (p *peer) knocking() {
	for {
		t, wait := time.Since(p.since), time.Second
		switch {
		case t > findTime:
			return
		case t < time.Second:
			wait = 100 * time.Millisecond
		case t < 6*time.Second:
			wait = 300 * time.Millisecond
		}
		select {
		case <-p.found:
			return
		case <-p.ctx.Done():
			return
		case <-time.After(wait):
		}
		p.knock(time.Since(p.since))
	}
}

func (h *Host) run(v *peer) {
	defer h.gone(v)
	if !v.one {
		go v.knocking()
	}
	ctx, cancel := context.WithTimeout(v.ctx, findTime)
	err := v.line.shake(ctx, h.own, v.far.Load().print, false)
	cancel()
	if err != nil {
		if v.now.Load() == nil {
			err = errors.New("no way was found")
		}
		if v.ctx.Err() == nil && !v.one {
			log.Printf("%s did not come straight to us: %v", v.called(), err)
		}
		return
	}
	close(v.found)
	v.settle(v.now.Load())
	late := time.AfterFunc(15*time.Second, v.stop)
	defer context.AfterFunc(v.ctx, func() { v.line.Close() })()
	a, err := sctp.ServerWithOptions(options[sctp.ServerOption](v.line)...)
	if err != nil {
		return
	}
	defer a.Close()
	s, err := a.OpenStream(0, sctp.PayloadTypeWebRTCBinary)
	if err != nil || !late.Stop() {
		return
	}
	log.Printf("%s came straight to us after %v, through %s", v.called(), time.Since(v.since).Round(time.Millisecond), v.how())
	talk(context.WithValue(v.ctx, visitor{}, v), a, s, h.serve, func() { h.only(v) })
	log.Printf("%s who came straight has left after %v, with %.1f MB", v.called(), time.Since(v.since).Round(time.Second), float64(a.BytesSent()+a.BytesReceived())/1e6)
}

// called is what the log calls a visitor.
func (p *peer) called() string {
	if p.who == "" {
		return "a visitor"
	}
	var from []string
	if x := p.now.Load(); x != nil {
		from = append(from, x.to.Addr().String())
	} else {
		p.mu.Lock()
		for _, a := range p.addrs {
			if s := a.Addr().String(); !a.Addr().IsPrivate() && !slices.Contains(from, s) {
				from = append(from, s)
			}
		}
		p.mu.Unlock()
	}
	return p.who + " from " + cmp.Or(strings.Join(from, " or "), "an unknown address")
}

// how says in words which way is used.
func (p *peer) how() string {
	x := p.now.Load()
	if x == nil {
		return "no way"
	}
	s := x.d.kind.String()
	if p.e.isSpare(x.d) {
		s += ", from one of many ports"
	}
	if p.home && !p.lead || x.to.Addr().IsPrivate() {
		s += " in the same home"
	}
	return s
}

type visitor struct{} // finds the peer in what a request brings along

// Visitor is the name of somebody who has come straight to the box. For others it is empty.
func Visitor(ctx context.Context) string {
	if p, ok := ctx.Value(visitor{}).(*peer); ok {
		return p.id
	}
	return ""
}

// AtHome reports whether a request has come straight from a computer in the same home,
// so that nothing they send each other uses anybody's internet line.
func AtHome(ctx context.Context) bool {
	p, ok := ctx.Value(visitor{}).(*peer)
	return ok && p.inside()
}

func (p *peer) inside() bool {
	x := p.now.Load()
	if x == nil {
		return false
	}
	if x.d.kind == six { // all computers of one home have the first half of the address in common
		return netip.PrefixFrom(x.d.at, 64).Contains(x.to.Addr())
	}
	return x.to.Addr().IsPrivate()
}

// only ends what else a browser has tried with, because it has taken this line.
// All of that has the same name, up to a dash.
func (h *Host) only(v *peer) {
	name, _, _ := strings.Cut(v.id, "-")
	h.mu.RLock()
	defer h.mu.RUnlock()
	for id, w := range h.ids {
		if x, _, _ := strings.Cut(id, "-"); x == name && w != v {
			w.stop()
		}
	}
}

func (h *Host) gone(v *peer) {
	v.leave()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ids[v.id] == v {
		delete(h.ids, v.id)
	}
}

// sweep sends those away who have not been heard for a while.
func (h *Host) sweep() {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, v := range h.ids {
		if time.Since(time.Unix(0, v.heard.Load())) > silence {
			v.stop()
		}
	}
}

func (h *Host) shut() {
	h.mu.Lock()
	h.stopped = true
	all := h.ids
	h.ids = map[string]*peer{}
	h.mu.Unlock()
	for _, v := range all {
		v.stop()
		v.line.Close()
	}
	h.close()
}
