// Package direct is the straight line between a box and whoever visits it, past
// the relay. The relay only carries the few words with which both find each
// other.
//
// Both ends are here: the box, which waits for visitors (Host), and a visitor
// with our app (Reach). Browsers are visitors too, and page/direct.js is their
// end.
//
// The box is at home behind routers that let nobody in, and often the provider
// has one more. How they behave differs, so there are three doors, each with
// its own way to get them open. Measured on 26 December 2026 on an Airtel line:
//
//   - The waiting door opens the home's own routers with packets that expire
//     right behind them, and then waits until the visitor speaks. Some
//     providers give a new port to every conversation that we begin, and never
//     hear of this one.
//   - The first door speaks before the visitor does. That helps visitors whose
//     provider behaves like that.
//   - The second door speaks right after the visitor. Some routers change our
//     port or the visitor's when a stranger's packet comes too early.
//
// With IPv6 there are no ports to change, so one door is enough, and visitors
// prefer it. When none of this works, many.go is left.
package direct

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base32"
	"errors"
	"log"
	"math/big"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/stun/v4"
)

const (
	mostMessage = 64 << 10
	roundTime   = 20 * time.Second // routers forget a silent door after 30 seconds
	oldSight    = 50 * time.Second
	findTime    = 30 * time.Second // to find a way
)

// end is one end of such lines: the box with all its visitors, or an app with
// the one box it wants to reach.
type end struct {
	net    network
	lookup func() []string // servers that tell us where they see us
	kinds  []kind          // of doors
	usual  bool            // only the usual way is open, see Strangers
	own    tls.Certificate
	print  string

	mu      sync.RWMutex
	doors   []*door
	names   map[string]*peer       // by our name in their checks
	marks   map[[4]byte]*peer      // by the beginning of ours
	ways    map[way]*path          // which have been checked
	many    map[netip.Addr]*series // see many.go, like the next two
	spares  []*door
	servers []netip.AddrPort
	routers int   // of the home, between us and the provider
	keeps   maybe // whether a door has the same port for everybody
	stopped bool

	openTime time.Duration
}

type maybe int

const (
	unknown maybe = iota
	yes
	no
)

// network is what the doors stand on. The tests have one of their own.
type network interface {
	open(at netip.Addr) (conn, error)
	resolve(ctx context.Context, name string) []netip.AddrPort
	// addresses returns ours, first at home, and the one for the internet with IPv6.
	addresses() (home []netip.Addr, six netip.Addr)
	// homeRouters counts the home's own routers on the way out.
	homeRouters(ctx context.Context, to netip.AddrPort) int
}

type conn interface {
	read(b []byte) (int, netip.AddrPort, error)
	write(b []byte, to netip.AddrPort, hops int) error // 0 hops are as many as usual
	port() uint16
	close() error
}

func newEnd(n network, lookup func() []string, kinds ...kind) (*end, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	t := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: time.Now().AddDate(-1, 0, 0), NotAfter: time.Now().AddDate(20, 0, 0)}
	b, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256(b)
	return &end{net: n, lookup: lookup, kinds: kinds, own: tls.Certificate{Certificate: [][]byte{b}, PrivateKey: key}, print: written(h[:]), routers: 1, openTime: openTime,
		names: map[string]*peer{}, marks: map[[4]byte]*peer{}, ways: map[way]*path{}, many: map[netip.Addr]*series{}}, nil
}

type kind int

const (
	waiting kind = iota
	first
	second
	six
	one // of many, see many.go
)

func (k kind) String() string {
	return [...]string{"the waiting door", "the first door", "the second door", "IPv6", "one of many ports"}[k]
}

// door is one of our ports.
type door struct {
	e     *end
	kind  kind
	c     conn
	at    netip.Addr // only for IPv6
	since time.Time

	mu    sync.Mutex
	asked map[[12]byte]netip.AddrPort // server
	seen  map[netip.AddrPort]sight    // by server
}

type sight struct {
	at   netip.AddrPort
	when time.Time
}

func (e *end) door(k kind, at netip.Addr) (*door, error) {
	c, err := e.net.open(at)
	if err != nil {
		return nil, err
	}
	d := &door{e: e, kind: k, c: c, at: at, since: time.Now(), asked: map[[12]byte]netip.AddrPort{}, seen: map[netip.AddrPort]sight{}}
	go d.listen()
	return d, nil
}

// stand opens the doors that are not open yet.
func (e *end) stand() {
	_, addr := e.net.addresses()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return
	}
	for _, k := range e.kinds {
		i := slices.IndexFunc(e.doors, func(d *door) bool { return d.kind == k })
		at := netip.IPv4Unspecified()
		if k == six {
			at = addr
			if i >= 0 && e.doors[i].at != at { // the provider has given us another
				e.doors[i].c.close()
				e.doors = slices.Delete(e.doors, i, i+1)
				i = -1
			}
		}
		if i >= 0 || !at.IsValid() {
			continue
		}
		if d, err := e.door(k, at); err != nil {
			log.Printf("%v: %v", k, err)
		} else {
			e.doors = append(e.doors, d)
		}
	}
}

// find looks up where the servers are.
func (e *end) find(ctx context.Context) (all []netip.AddrPort) {
	for _, s := range e.lookup() {
		all = append(all, e.net.resolve(ctx, s)...)
	}
	if len(all) > 0 {
		e.mu.Lock()
		e.servers = all
		e.mu.Unlock()
	}
	return all
}

// count counts the routers in this home. That takes up to a second.
func (e *end) count(ctx context.Context) int {
	e.mu.RLock()
	all, was := e.servers, e.routers
	e.mu.RUnlock()
	i := slices.IndexFunc(all, func(a netip.AddrPort) bool { return a.Addr().Is4() })
	if i < 0 {
		return was
	}
	n := e.net.homeRouters(ctx, all[i])
	e.mu.Lock()
	defer e.mu.Unlock()
	e.routers = n
	return n
}

// look asks where we are seen, which also keeps the doors open.
func (e *end) look(some ...*door) {
	e.mu.RLock()
	servers := e.servers
	if some == nil {
		some = slices.Clone(e.doors)
	}
	e.mu.RUnlock()
	for _, d := range some {
		if d.kind == six {
			continue
		}
		for _, s := range servers {
			if !s.Addr().Is4() {
				continue
			}
			id, q := where()
			d.mu.Lock()
			if len(d.asked) > 64 {
				clear(d.asked)
			}
			d.asked[id] = s
			d.mu.Unlock()
			d.c.write(q, s, 0)
		}
	}
}

// spots are the addresses this door has on the internet, the newest first.
func (d *door) spots() []netip.AddrPort {
	d.mu.Lock()
	defer d.mu.Unlock()
	var all []sight
	for _, s := range d.seen {
		if time.Since(s.when) < oldSight {
			all = append(all, s)
		}
	}
	slices.SortFunc(all, func(a, b sight) int { return b.when.Compare(a.when) })
	var out []netip.AddrPort
	for _, s := range all {
		if !slices.Contains(out, s.at) {
			out = append(out, s.at)
		}
	}
	return out
}

// known waits a moment until every door knows its address.
func (e *end) known(ctx context.Context, some ...*door) {
	for i := range 16 {
		e.mu.RLock()
		all, none := some, len(e.servers) == 0
		if all == nil {
			all = slices.Clone(e.doors)
		}
		e.mu.RUnlock()
		missing := len(all) == 0
		for _, d := range all {
			missing = missing || d.kind != six && len(d.spots()) == 0
		}
		if !missing || none {
			return
		}
		if i%5 == 0 {
			e.look(some...)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// changes says whether we have another port for each server. Then we have
// another one for everybody, and nobody can be told where to find us.
func (e *end) changes() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.ContainsFunc(e.doors, func(d *door) bool { return d.kind != six && len(d.spots()) > 1 })
}

func (d *door) listen() {
	b := make([]byte, 2048)
	for {
		n, from, err := d.c.read(b)
		if errors.Is(err, net.ErrClosed) {
			return
		} else if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		d.arrived(b[:n], from)
	}
}

func (d *door) arrived(b []byte, from netip.AddrPort) {
	e := d.e
	if !isCheck(b) {
		e.mu.RLock()
		x := e.ways[way{d, from}]
		e.mu.RUnlock()
		if x != nil {
			x.p.spoke(x)
			x.p.line.arrived(b)
		}
		return
	}
	m := &stun.Message{Raw: b}
	if m.Decode() != nil {
		return
	}
	switch m.Type {
	case stun.BindingSuccess:
		a, ok := seenAt(m)
		if !ok {
			return
		}
		d.mu.Lock()
		s, ok := d.asked[m.TransactionID]
		if ok {
			delete(d.asked, m.TransactionID)
			d.seen[s] = sight{a, time.Now()}
		}
		d.mu.Unlock()
		if ok {
			return
		}
		e.mu.RLock()
		p := e.marks[[4]byte(m.TransactionID[:4])]
		e.mu.RUnlock()
		if p == nil {
			return
		}
		if o := p.far.Load(); o != nil && integrity(o.key).Check(m) == nil {
			p.answered(way{d, from}, a)
		}
	case stun.BindingRequest:
		e.mu.RLock()
		p := e.names[whose(m)]
		e.mu.RUnlock()
		if p == nil || integrity(p.key).Check(m) != nil {
			return
		}
		if a, err := agree(m, p.key, from); err == nil {
			d.c.write(a, from, 0)
			p.checked(way{d, from}, m.Contains(stun.AttrUseCandidate))
		}
	}
}

// way is a door of ours and an address of theirs.
type way struct {
	d  *door
	to netip.AddrPort
}

type path struct {
	way
	p     *peer
	heard atomic.Int64
}

// near says whether this is a way that others are not as good as.
func (w way) near() bool { return w.to.Addr().Is6() || w.to.Addr().IsPrivate() }

// peer is who is at the other end: for the box a visitor, for an app the box.
type peer struct {
	e         *end
	id        string
	name, key string  // ours, for its checks
	mark      [4]byte // ours begin with it
	lead      bool    // we are the visitor, who says which way is used
	one       bool    // it is one of many lines a browser tries
	who       string  // what the log calls the visitor, with the address; or nothing
	far       atomic.Pointer[offer]
	said      string // our answer
	home      bool   // it is in the same home
	since     time.Time
	line      *line
	now       atomic.Pointer[path]
	heard     atomic.Int64 // on any way
	open      atomic.Int64 // when we asked and have heard nothing since, or 0
	content   atomic.Bool  // more than checks has come
	found     chan struct{}
	ctx       context.Context
	stop      context.CancelFunc

	mu      sync.Mutex
	addrs   []netip.AddrPort
	near    []uint16 // other ports it was seen with
	knocked time.Time
	tries   []*door // see many.go
}

func (e *end) newPeer(id string) *peer {
	p := &peer{e: e, id: id, name: random(5), key: random(20), since: time.Now(), found: make(chan struct{})}
	rand.Read(p.mark[:])
	p.ctx, p.stop = context.WithCancel(context.Background())
	p.line = newLine(p.send)
	p.heard.Store(time.Now().UnixNano())
	return p
}

// enterLocked makes a peer known, unless we are closing.
func (e *end) enterLocked(p *peer) bool {
	if !e.stopped {
		e.names[p.name], e.marks[p.mark] = p, p
	}
	return !e.stopped
}

func random(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

var shared = netip.MustParsePrefix("100.64.0.0/10")

// learn adds addresses of the other end.
func (p *peer) learn(some []netip.AddrPort) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range some {
		if inside := a.Addr().IsPrivate() || shared.Contains(a.Addr()); inside && !p.home || slices.Contains(p.addrs, a) || len(p.addrs) >= mostAddrs {
			continue
		}
		p.addrs = append(p.addrs, a)
		p.knocked = time.Time{}
	}
}

func (p *peer) known() []netip.AddrPort {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.addrs)
}

// ask sends one of our checks.
func (p *peer) ask(d *door, to netip.AddrPort, hops int, use bool) {
	if o := p.far.Load(); o != nil {
		d.c.write(ask(o, p, use), to, hops)
		p.open.CompareAndSwap(0, time.Now().UnixNano())
	}
}

// there says whether a way was found.
func (p *peer) there() bool {
	select {
	case <-p.found:
		return true
	default:
		return false
	}
}

func (p *peer) path(w way) *path {
	e := p.e
	e.mu.RLock()
	x := e.ways[w]
	e.mu.RUnlock()
	if x == nil || x.p != p {
		x = &path{way: w, p: p}
		e.mu.Lock()
		if e.names[p.name] == p {
			e.ways[w] = x
		}
		e.mu.Unlock()
	}
	return x
}

func (p *peer) hear(x *path) int64 {
	t := time.Now().UnixNano()
	x.heard.Store(t)
	p.heard.Store(t)
	p.open.Store(0)
	return t
}

// checked is called for every good question from the other end.
func (p *peer) checked(w way, use bool) {
	x := p.path(w)
	t := p.hear(x)
	if p.lead {
		// It comes through to us. Whether we come through to it shows when we
		// ask back.
		p.ask(w.d, w.to, 0, p.now.Load() == x)
		return
	}
	// The visitor says which way it uses, and changes its mind when it finds a
	// better one. Its content is the better sign once there is some.
	if now := p.now.Load(); now == nil || use && now != x && (!p.content.Load() || t-now.heard.Load() > int64(4*time.Second)) {
		p.now.Store(x)
	}
}

// answered is called for every good answer. It says where we were seen.
func (p *peer) answered(w way, at netip.AddrPort) {
	x := p.path(w)
	t := p.hear(x)
	if k := w.d.kind; !w.near() && (k == first || k == second) {
		if all := w.d.spots(); len(all) == 1 {
			p.e.mu.Lock()
			if p.e.keeps = no; all[0] == at {
				p.e.keeps = yes
			}
			p.e.mu.Unlock()
		}
	}
	if !p.lead {
		return
	}
	if p.now.CompareAndSwap(nil, x) {
		p.ask(w.d, w.to, 0, true)
		close(p.found)
	} else if now := p.now.Load(); now != x && (w.near() && !now.near() || t-now.heard.Load() > int64(2500*time.Millisecond)) {
		p.now.Store(x)
		p.ask(w.d, w.to, 0, true)
	}
}

// spoke is called for everything else.
func (p *peer) spoke(x *path) {
	p.hear(x)
	p.content.Store(true)
	if !p.lead && p.now.Load() != x { // the box answers where the visitor speaks
		p.now.Store(x)
	}
}

func (p *peer) send(b []byte) {
	if x := p.now.Load(); x != nil {
		x.d.c.write(b, x.to, 0)
	}
}

// leave forgets the other end.
func (p *peer) leave() {
	p.stop()
	p.line.Close()
	p.settle(nil)
	e := p.e
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.names, p.name)
	delete(e.marks, p.mark)
	for w, x := range e.ways {
		if x.p == p {
			delete(e.ways, w)
		}
	}
}

// close shuts all doors.
func (e *end) close() {
	e.mu.Lock()
	e.stopped = true
	doors := append(e.doors, e.spares...)
	e.doors, e.spares = nil, nil
	e.mu.Unlock()
	for _, d := range doors {
		d.c.close()
	}
}
