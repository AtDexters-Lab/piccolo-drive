package direct

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"time"
)

// system is the real network.
type system struct{}

type socket struct {
	*net.UDPConn
	hops sync.RWMutex // where they can only be set for all packets
}

func (system) open(at netip.Addr) (conn, error) {
	network := "udp4"
	if at.Is6() {
		network = "udp6"
	}
	c, err := net.ListenUDP(network, net.UDPAddrFromAddrPort(netip.AddrPortFrom(at, 0)))
	if err != nil {
		return nil, err
	}
	c.SetReadBuffer(1 << 20)
	c.SetWriteBuffer(1 << 20)
	return &socket{UDPConn: c}, nil
}

func (s *socket) read(b []byte) (int, netip.AddrPort, error) {
	n, from, err := s.ReadFromUDPAddrPort(b)
	return n, netip.AddrPortFrom(from.Addr().Unmap(), from.Port()), err
}

func (s *socket) port() uint16 { return s.LocalAddr().(*net.UDPAddr).AddrPort().Port() }
func (s *socket) close() error { return s.Close() }

func (system) resolve(ctx context.Context, name string) []netip.AddrPort {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	host, port, err := net.SplitHostPort(name)
	if err != nil {
		return nil
	}
	n, err := net.DefaultResolver.LookupPort(ctx, "udp", port)
	if err != nil {
		return nil
	}
	ips, _ := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	var all []netip.AddrPort
	for _, a := range ips {
		all = append(all, netip.AddrPortFrom(a.Unmap(), uint16(n)))
	}
	return all
}

func (system) addresses() (home []netip.Addr, six netip.Addr) {
	// The system says which address it would use. This sends nothing.
	from := func(network, to string) netip.Addr {
		c, err := net.Dial(network, to)
		if err != nil {
			return netip.Addr{}
		}
		defer c.Close()
		return c.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
	}
	if a := from("udp4", "192.0.2.1:9"); a.IsValid() && !a.IsLoopback() {
		home = append(home, a)
	}
	if a := from("udp6", "[2001:db8::1]:9"); a.IsValid() && a.IsGlobalUnicast() && !a.IsPrivate() {
		six = a.WithZone("")
	}
	return home, six
}

// count says how many of these are at home.
func count(who []netip.Addr) int {
	n := 0
	for i, a := range who {
		// Providers use 10.x and 100.64.x inside their own networks.
		if home := a.IsPrivate() && (i == 0 || a.As4()[0] != 10); home {
			n = i + 1
		} else if a.IsValid() {
			n = i
			break
		}
	}
	return max(n, 1)
}
