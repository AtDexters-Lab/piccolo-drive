package direct

import (
	"context"
	"encoding/binary"
	"net/netip"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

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
		if e := raw.Control(func(fd uintptr) {
			err = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, windows.IP_TTL, n)
		}); e != nil {
			return e
		}
		return err
	}
	s.hops.Lock()
	defer s.hops.Unlock()
	if err := set(hops); err != nil {
		return err
	}
	defer set(128) // as Windows has it
	_, err = s.WriteToUDPAddrPort(b, to)
	return err
}

var (
	iphlpapi        = windows.NewLazySystemDLL("iphlpapi.dll")
	icmpCreateFile  = iphlpapi.NewProc("IcmpCreateFile")
	icmpSendEcho    = iphlpapi.NewProc("IcmpSendEcho")
	icmpCloseHandle = iphlpapi.NewProc("IcmpCloseHandle")
)

// homeRouters counts the routers in this home, as tracert does it: a packet that
// may pass only so many of them is reported by the one where it ended.
func (system) homeRouters(ctx context.Context, to netip.AddrPort) int {
	const most = 6
	var who [most]netip.Addr
	var all sync.WaitGroup
	for i := range most {
		all.Go(func() {
			for range 2 {
				if a := whoEnds(to.Addr(), uint8(i+1)); a.IsValid() || ctx.Err() != nil {
					who[i] = a
					return
				}
			}
		})
	}
	all.Wait()
	return count(who[:])
}

// whoEnds asks for an echo that ends after so many routers, and returns the one
// that has said so.
func whoEnds(to netip.Addr, hops uint8) netip.Addr {
	h, _, _ := icmpCreateFile.Call()
	if windows.Handle(h) == windows.InvalidHandle {
		return netip.Addr{}
	}
	defer icmpCloseHandle.Call(h)
	how := struct {
		ttl, tos, flags, size uint8
		data                  uintptr
	}{ttl: hops}
	a := to.As4()
	word := []byte{0, 0, 0, 0}
	back := make([]byte, 256)
	const wait, expired = 400, 11013 // milliseconds, and what Windows calls it
	n, _, _ := icmpSendEcho.Call(h, uintptr(binary.LittleEndian.Uint32(a[:])), uintptr(unsafe.Pointer(&word[0])), uintptr(len(word)),
		uintptr(unsafe.Pointer(&how)), uintptr(unsafe.Pointer(&back[0])), uintptr(len(back)), wait)
	if n == 0 || binary.LittleEndian.Uint32(back[4:]) != expired {
		return netip.Addr{}
	}
	return netip.AddrFrom4([4]byte(back[:4]))
}
