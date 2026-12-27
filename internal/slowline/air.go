package slowline

import (
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/stun/v4"
)

// Air is the internet between two ends that speak to each other without a
// relay. Whoever asks its server gets an address of their own, and what is sent
// there arrives after a while, at a limited rate. The addresses are 198.18.x.y,
// which are for tests. This computer must believe that they are its own:
//
//	unshare -rn sh -c 'ip link set lo up && ip route add local 198.18.0.0/15 dev lo && …'
type Air struct {
	Lose   atomic.Int64 // one packet in so many gets lost, or none if it is 0
	Broken atomic.Bool

	server *net.UDPConn
	rate   float64
	delay  time.Duration
	mu     sync.Mutex
	seats  map[uint16]*seat // by the port that somebody has asked from
	closed bool
	bytes  atomic.Int64
}

type seat struct {
	a   *Air
	c   *net.UDPConn // others send to this one
	at  netip.AddrPort
	way chan packet
}

type packet struct {
	b    []byte
	from *net.UDPConn
	when time.Time
}

// NewAir takes its rate in Mbit/s, for what one end receives.
func NewAir(mbit float64, delay time.Duration) (*Air, error) {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	a := &Air{server: c, rate: mbit * 1e6 / 8, delay: delay, seats: map[uint16]*seat{}}
	go a.serve()
	return a, nil
}

// Lookup is the address of the server.
func (a *Air) Lookup() string { return a.server.LocalAddr().String() }

// Moved returns how many bytes have arrived.
func (a *Air) Moved() int64 { return a.bytes.Load() }

func (a *Air) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	a.server.Close()
	for _, s := range a.seats {
		s.c.Close()
	}
}

func (a *Air) serve() {
	b := make([]byte, 2048)
	for {
		n, from, err := a.server.ReadFromUDPAddrPort(b)
		if err != nil {
			return
		}
		q := &stun.Message{Raw: b[:n]}
		if q.Decode() != nil || q.Type != stun.BindingRequest || a.Broken.Load() {
			continue
		}
		s := a.seat(from)
		if s == nil {
			continue
		}
		at := s.c.LocalAddr().(*net.UDPAddr)
		if r, err := stun.Build(stun.NewTransactionIDSetter(q.TransactionID), stun.BindingSuccess, &stun.XORMappedAddress{IP: at.IP, Port: at.Port}); err == nil {
			a.server.WriteToUDPAddrPort(r.Raw, from)
		}
	}
}

// seat gives everybody an address that nobody else has, so that no two ends
// seem to be in the same home.
func (a *Air) seat(at netip.AddrPort) *seat {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := at.Port()
	s := a.seats[p]
	if s == nil && !a.closed {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(198, 18, byte(p>>8), byte(p))})
		if err != nil {
			return nil
		}
		c.SetReadBuffer(1 << 20)
		s = &seat{a: a, c: c, at: at, way: make(chan packet, 512)}
		a.seats[p] = s
		go s.listen()
		go s.bring()
	}
	return s
}

func (s *seat) listen() {
	defer close(s.way)
	b := make([]byte, 2048)
	for {
		n, from, err := s.c.ReadFromUDPAddrPort(b)
		if err != nil {
			return
		}
		s.a.mu.Lock()
		x := s.a.seats[from.Port()]
		s.a.mu.Unlock()
		if lose := s.a.Lose.Load(); x == nil || s.a.Broken.Load() || lose > 0 && rand.Int64N(lose) == 0 {
			continue
		}
		select {
		case s.way <- packet{append([]byte(nil), b[:n]...), x.c, time.Now().Add(s.a.delay)}:
		default: // like every router that has too much to do
		}
	}
}

func (s *seat) bring() {
	next := time.Now()
	for p := range s.way {
		if late := time.Now().Add(-5 * time.Millisecond); next.Before(late) {
			next = late // Sleep is seldom exact, and that must not make the line slower
		}
		next = next.Add(time.Duration(float64(len(p.b)+48) / s.a.rate * 1e9))
		if p.when.Before(next) {
			p.when = next
		}
		if d := time.Until(p.when); d > time.Millisecond/2 {
			time.Sleep(d)
		}
		if !s.a.Broken.Load() {
			s.a.bytes.Add(int64(len(p.b)))
			p.from.WriteToUDPAddrPort(p.b, s.at)
		}
	}
}
