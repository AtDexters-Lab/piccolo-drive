//go:build !linux && !windows

package direct

import (
	"context"
	"net/netip"

	"golang.org/x/sys/unix"
)

// For Mac, iPhone and iPad. So far this has only been built, not run.

func (s *socket) write(b []byte, to netip.AddrPort, hops int) error {
	if hops == 0 {
		s.hops.RLock()
		defer s.hops.RUnlock()
		_, err := s.WriteToUDPAddrPort(b, to)
		return err
	}
	raw, err := s.SyscallConn()
	if err != nil {
		return err
	}
	set := func(n int) (err error) {
		if e := raw.Control(func(fd uintptr) { err = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_TTL, n) }); e != nil {
			return e
		}
		return err
	}
	s.hops.Lock()
	defer s.hops.Unlock()
	if err := set(hops); err != nil {
		return err
	}
	defer set(64)
	_, err = s.WriteToUDPAddrPort(b, to)
	return err
}

// homeRouters would count the routers in this home. These systems tell only an
// administrator which router a packet has ended at, and most homes have one.
func (system) homeRouters(context.Context, netip.AddrPort) int { return 1 }
