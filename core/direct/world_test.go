package direct

import (
	"cmp"
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/deadline"
)

// world is a small internet with all kinds of routers in front of the people.
// Each kind behaves as we measured it, or as the literature describes it:
//
//	H  a router at home: one port for all, only answers come in
//	Q  the same, but a stranger's early packet changes the port that he sees later
//	A  a provider as in our test home: a new port for every conversation from
//	   inside, but one for all lookups at port 3478, and that one is open to everybody
//	S  a provider with one port for all, only answers come in
//	O  a provider with one port for all, open
//	C  a provider with a new port for everything, only answers come in
//	P  the same, but all ports are from two blocks of 512
//	-  a router that only passes packets on
//	F  a firewall for IPv6: no other ports, only answers come in
//
// Both routers at home have a limit, measured on 27 December: when many from one
// address have knocked at a port in vain (24 are not too many, 64 are), that port
// gets no new conversations with this address for 30 seconds. Those it has go on.
type world struct {
	mu    sync.Mutex
	sides map[netip.Addr]*side // by the address the internet sees
	delay time.Duration
	lost  float64 // part of the packets that get lost
	sent  map[string]int
	road  chan func()
	rate  float64       // bytes a second, or 0 for no limit
	queue time.Duration // what a router keeps when more comes
	clear time.Time     // when the road is free again

	memory time.Duration // how long routers at home remember a silent conversation, or 0 for ever
}

func newWorld() *world {
	w := &world{sides: map[netip.Addr]*side{}, delay: 8 * time.Millisecond, sent: map[string]int{}, road: make(chan func(), 1<<16)}
	go func() {
		for f := range w.road {
			f()
		}
	}()
	return w
}

// later does something when a packet has been under way. Packets stay in order.
func (w *world) later(size int, f func()) {
	now := time.Now()
	if w.clear.Before(now) {
		w.clear = now
	}
	if w.rate > 0 && size > 200 { // small packets go the other way
		if w.clear.Sub(now) > w.queue {
			return
		}
		w.clear = w.clear.Add(time.Duration(float64(size) / w.rate * 1e9))
	}
	at := w.clear.Add(w.delay)
	select {
	case w.road <- func() { time.Sleep(time.Until(at)); f() }:
	default:
	}
}

type side struct {
	w          *world
	four, six  *chain
	home, six6 netip.Addr // the addresses of the computer itself
	socks      map[netip.AddrPort]*sock
	port       uint16
}

type chain struct {
	all []*nat
	pub netip.Addr
}

type nat struct {
	kind  byte
	base  map[netip.AddrPort]uint16
	owner map[uint16]owner
	talks map[[2]netip.AddrPort]uint16
	early map[uint16]map[netip.AddrPort]bool
	vain  map[knock]map[uint16]time.Time // the ports that knocked, and when
	block [2]uint16
	last  map[[2]netip.AddrPort]time.Time // when each conversation was heard of
	keep  time.Duration
}

type knock struct {
	port uint16
	from netip.Addr
}

// tired says that a port gets no new conversations with this address.
func (n *nat) tired(port uint16, with netip.Addr) bool {
	all := n.vain[knock{port, with}]
	for x, t := range all {
		if time.Since(t) > cmp.Or(n.keep, 30*time.Second) {
			delete(all, x)
		}
	}
	return len(all) > 32
}

type owner struct {
	in   netip.AddrPort
	only netip.AddrPort
}

func chainOf(kinds string, pub netip.Addr, keep time.Duration) *chain {
	c := &chain{pub: pub}
	for i := range len(kinds) {
		c.all = append(c.all, &nat{kind: kinds[i], base: map[netip.AddrPort]uint16{}, owner: map[uint16]owner{}, talks: map[[2]netip.AddrPort]uint16{}, early: map[uint16]map[netip.AddrPort]bool{}, vain: map[knock]map[uint16]time.Time{}, last: map[[2]netip.AddrPort]time.Time{}, keep: keep,
			block: [2]uint16{uint16(2 + rand.IntN(125)), uint16(2 + rand.IntN(125))}})
	}
	return c
}

// fresh returns a port nobody has, or 0 if there is none left.
func (n *nat) fresh() uint16 {
	for range 20000 {
		p := uint16(2124 + rand.IntN(30000))
		if n.kind == 'P' {
			p = n.block[rand.IntN(2)]*512 + uint16(rand.IntN(512))
		}
		if _, ok := n.owner[p]; !ok {
			return p
		}
	}
	return 0
}

// out passes a packet on to the outside, and returns the port it has there.
func (n *nat) out(from, to netip.AddrPort) uint16 {
	k := [2]netip.AddrPort{from, to}
	if p, ok := n.talks[k]; ok && !n.forgot(k) {
		n.last[k] = time.Now()
		return p
	}
	var p uint16
	if lookup := to.Port() == 3478 || to.Port() == 3479; n.kind == 'F' {
		p = from.Port()
	} else if strings.IndexByte("HQSO", n.kind) >= 0 || n.kind == 'A' && lookup {
		if p = n.base[from]; p == 0 {
			if p = n.fresh(); p == 0 {
				return 0
			}
			n.base[from] = p
			n.owner[p] = owner{in: from}
		}
		if strings.IndexByte("HQ", n.kind) >= 0 && n.tired(p, to.Addr()) {
			return 0
		}
		if n.kind == 'Q' && n.early[p][to] {
			if p = n.fresh(); p == 0 {
				return 0
			}
			n.owner[p] = owner{in: from, only: to}
		}
	} else {
		if p = n.fresh(); p == 0 {
			return 0
		}
		n.owner[p] = owner{in: from, only: to}
	}
	n.talks[k], n.last[k] = p, time.Now()
	return p
}

// forgot says that a router at home has not heard of a conversation for too long.
func (n *nat) forgot(k [2]netip.AddrPort) bool {
	return n.keep > 0 && strings.IndexByte("HQ", n.kind) >= 0 && time.Since(n.last[k]) > n.keep
}

// into lets a packet in, or not.
func (n *nat) into(port uint16, from netip.AddrPort) (netip.AddrPort, bool) {
	o, ok := n.owner[port]
	if !ok {
		return netip.AddrPort{}, false
	}
	if o.only.IsValid() {
		return o.in, o.only == from
	}
	k := [2]netip.AddrPort{o.in, from}
	p, talks := n.talks[k]
	switch {
	case p == port && talks && !n.forgot(k):
		n.last[k] = time.Now()
		return o.in, true
	case (n.kind == 'O' || n.kind == 'A') && !talks:
		n.talks[k] = port
		return o.in, true
	case n.kind == 'Q' && !talks:
		if n.early[port] == nil {
			n.early[port] = map[netip.AddrPort]bool{}
		}
		n.early[port][from] = true
	}
	x := knock{port, from.Addr()}
	if n.vain[x] == nil {
		n.vain[x] = map[uint16]time.Time{}
	}
	n.vain[x][from.Port()] = time.Now()
	return netip.AddrPort{}, false
}

// add puts somebody into the world. IPv6 is only there if six is not empty.
func (w *world) add(four, six string) *side {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := byte(len(w.sides) + 1)
	s := &side{w: w, socks: map[netip.AddrPort]*sock{}, port: 40000, home: netip.AddrFrom4([4]byte{192, 168, n, 57})}
	s.four = chainOf(four, netip.AddrFrom4([4]byte{122, 160, n, 9}), w.memory)
	if strings.Trim(four, "-") == "" {
		s.home = s.four.pub
	}
	w.sides[s.four.pub] = s
	if six != "" {
		s.six6 = netip.AddrFrom16([16]byte{0x24, 0x01, 0x49, n, 15: 0x57})
		s.six = chainOf(six, s.six6, w.memory)
		w.sides[s.six6] = s
	}
	return s
}

var (
	lookups = []netip.AddrPort{netip.MustParseAddrPort("198.51.100.1:3478"), netip.MustParseAddrPort("198.51.100.2:3478")}
	another = netip.MustParseAddrPort("198.51.100.80:19302")
)

func (s *side) go_(k *sock, b []byte, to netip.AddrPort, hops int) {
	w := s.w
	w.mu.Lock()
	defer w.mu.Unlock()
	from, c := k.at, s.four
	if from.Addr().IsUnspecified() {
		from = netip.AddrPortFrom(s.home, from.Port())
	}
	if to.Addr().Is6() {
		c = s.six
	}
	if c == nil {
		return
	}
	if hops == 0 {
		hops = 64
	}
	w.sent[k.at.String()]++
	for _, n := range c.all {
		if hops--; hops <= 0 {
			return
		}
		if n.kind != '-' {
			p := n.out(from, to)
			if p == 0 {
				return
			}
			if n.kind == 'F' {
				n.owner[p] = owner{in: from}
				continue
			}
			from = netip.AddrPortFrom(c.pub, p)
		}
	}
	if hops--; hops <= 0 || rand.Float64() < w.lost {
		return
	}
	b = append([]byte(nil), b...)
	w.later(len(b), func() { w.land(b, from, to) })
}

func (w *world) land(b []byte, from, to netip.AddrPort) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.sides[to.Addr()]
	if s == nil { // a lookup service, or nobody; somebody's router may have drawn port 3478 too
		m := &stun.Message{Raw: b}
		if (to.Port() == 3478 || to == another) && m.Decode() == nil && m.Type == stun.BindingRequest {
			r := stun.MustBuild(stun.NewTransactionIDSetter(m.TransactionID), stun.BindingSuccess, &stun.XORMappedAddress{IP: from.Addr().AsSlice(), Port: int(from.Port())}, stun.Fingerprint)
			w.later(0, func() { w.land(r.Raw, to, from) })
		}
		return
	}
	c := s.four
	if to.Addr().Is6() {
		c = s.six
	}
	for i := len(c.all) - 1; i >= 0; i-- {
		n, ok := c.all[i], false
		if n.kind == '-' {
			continue
		}
		if to, ok = n.into(to.Port(), from); !ok {
			return
		}
	}
	k := s.socks[to]
	if k == nil {
		if k = s.socks[netip.AddrPortFrom(netip.IPv4Unspecified(), to.Port())]; k == nil {
			return
		}
	}
	select {
	case k.in <- packet{b, from}:
	default:
	}
}

type packet struct {
	b    []byte
	from netip.AddrPort
}

// sock is a port of a computer in the world: for us a conn, and for Pion,
// which plays the browser, what it wants to have.
type sock struct {
	transport.UDPConn
	s     *side
	at    netip.AddrPort
	in    chan packet
	shut  chan struct{}
	once  sync.Once
	until *deadline.Deadline
}

func (s *side) open(at netip.Addr) (conn, error) { return s.sock(at) }

func (s *side) sock(at netip.Addr) (*sock, error) {
	s.w.mu.Lock()
	defer s.w.mu.Unlock()
	if at.Is6() && at != s.six6 {
		return nil, errors.New("not here")
	}
	s.port++
	k := &sock{s: s, at: netip.AddrPortFrom(at, s.port), in: make(chan packet, 4000), shut: make(chan struct{}), until: deadline.New()}
	s.socks[k.at] = k
	return k, nil
}

func (k *sock) read(b []byte) (int, netip.AddrPort, error) {
	select {
	case p := <-k.in:
		return copy(b, p.b), p.from, nil
	case <-k.until.Done():
		return 0, netip.AddrPort{}, os.ErrDeadlineExceeded
	case <-k.shut:
		return 0, netip.AddrPort{}, net.ErrClosed
	}
}

func (k *sock) write(b []byte, to netip.AddrPort, hops int) error {
	k.s.go_(k, b, to, hops)
	return nil
}
func (k *sock) port() uint16 { return k.at.Port() }
func (k *sock) close() error {
	k.once.Do(func() {
		close(k.shut)
		k.s.w.mu.Lock()
		delete(k.s.socks, k.at)
		k.s.w.mu.Unlock()
	})
	return nil
}

func (s *side) resolve(_ context.Context, name string) []netip.AddrPort {
	if a, err := netip.ParseAddrPort(name); err == nil {
		return []netip.AddrPort{a}
	}
	return nil
}

func (s *side) addresses() ([]netip.Addr, netip.Addr) { return []netip.Addr{s.home}, s.six6 }

func (s *side) homeRouters(context.Context, netip.AddrPort) int {
	n := 0
	for _, x := range s.four.all {
		if x.kind == 'H' || x.kind == 'Q' {
			n++
		}
	}
	return max(n, 1)
}

// What Pion needs.
func (k *sock) ReadFrom(b []byte) (int, net.Addr, error) {
	n, from, err := k.read(b)
	return n, net.UDPAddrFromAddrPort(from), err
}
func (k *sock) WriteTo(b []byte, to net.Addr) (int, error) {
	k.write(b, to.(*net.UDPAddr).AddrPort(), 0)
	return len(b), nil
}
func (k *sock) LocalAddr() net.Addr               { return net.UDPAddrFromAddrPort(k.at) }
func (k *sock) Close() error                      { return k.close() }
func (k *sock) SetDeadline(t time.Time) error     { k.until.Set(t); return nil }
func (k *sock) SetReadDeadline(t time.Time) error { k.until.Set(t); return nil }
func (k *sock) SetWriteDeadline(time.Time) error  { return nil }
func (k *sock) SetReadBuffer(int) error           { return nil }
func (k *sock) SetWriteBuffer(int) error          { return nil }

type pionNet struct {
	transport.Net
	s *side
}

func (p pionNet) ListenUDP(network string, at *net.UDPAddr) (transport.UDPConn, error) {
	a := p.s.home
	if strings.HasSuffix(network, "6") || at != nil && at.IP.To4() == nil && len(at.IP) == 16 && !at.IP.IsUnspecified() {
		if a = p.s.six6; !a.IsValid() {
			return nil, errors.New("no IPv6 here")
		}
	}
	return p.s.sock(a)
}

func (p pionNet) ListenPacket(network, _ string) (net.PacketConn, error) {
	return p.ListenUDP(network, nil)
}

func (p pionNet) ResolveUDPAddr(network, a string) (*net.UDPAddr, error) {
	x, err := netip.ParseAddrPort(a)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(network, "6") != x.Addr().Is6() {
		return nil, errors.New("not in this network")
	}
	return net.UDPAddrFromAddrPort(x), nil
}

func (p pionNet) Interfaces() ([]*transport.Interface, error) {
	i := transport.NewInterface(net.Interface{Index: 1, MTU: 1500, Name: "world0", Flags: net.FlagUp | net.FlagMulticast})
	i.AddAddress(&net.IPNet{IP: p.s.home.AsSlice(), Mask: net.CIDRMask(24, 32)})
	if p.s.six6.IsValid() {
		i.AddAddress(&net.IPNet{IP: p.s.six6.AsSlice(), Mask: net.CIDRMask(64, 128)})
	}
	return []*transport.Interface{i}, nil
}
