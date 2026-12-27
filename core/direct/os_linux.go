package direct

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func (s *socket) write(b []byte, to netip.AddrPort, hops int) error {
	if hops == 0 {
		_, err := s.WriteToUDPAddrPort(b, to)
		return err
	}
	_, _, err := s.WriteMsgUDPAddrPort(b, note(unix.IPPROTO_IP, unix.IP_TTL, hops), to)
	return err
}

// note is a number for the system that goes with one packet.
func note(level, kind int32, v int) []byte {
	b := make([]byte, unix.CmsgSpace(4))
	h := (*unix.Cmsghdr)(unsafe.Pointer(&b[0]))
	h.Level, h.Type = level, kind
	h.SetLen(unix.CmsgLen(4))
	binary.NativeEndian.PutUint32(b[unix.CmsgLen(0):], uint32(v))
	return b
}

// homeRouters counts the routers in this home. A packet that may pass only so
// many of them is reported by the one where it ended. Many home routers don't
// do that, so all before the first one of the provider count.
func (system) homeRouters(ctx context.Context, to netip.AddrPort) int {
	c, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return 1
	}
	defer c.Close()
	raw, err := c.SyscallConn()
	if err != nil {
		return 1
	}
	raw.Control(func(fd uintptr) { err = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_RECVERR, 1) })
	if err != nil {
		return 1
	}
	const most, port = 6, 33434 // nobody listens at such ports, should a packet ever arrive
	var who [most + 1]netip.Addr
	for range 3 {
		for hops := 1; hops <= most; hops++ {
			// The complaint about an earlier packet comes as an error here, and then this one was not sent.
			for range 3 {
				if _, _, err := c.WriteMsgUDPAddrPort([]byte{0}, note(unix.IPPROTO_IP, unix.IP_TTL, hops), netip.AddrPortFrom(to.Addr(), uint16(port+hops))); err == nil {
					break
				}
			}
		}
		for t := time.Now(); time.Since(t) < 300*time.Millisecond && ctx.Err() == nil; time.Sleep(10 * time.Millisecond) {
			raw.Control(func(fd uintptr) {
				for {
					at, by := whoComplained(int(fd))
					if !by.IsValid() {
						return
					} else if at > port && at <= port+most {
						who[at-port] = by
					}
				}
			})
		}
	}
	return count(who[1:])
}

// whoComplained returns the port a packet was sent to, and who did not pass it on.
func whoComplained(fd int) (port int, by netip.Addr) {
	b, oob := make([]byte, 64), make([]byte, 512)
	_, n, _, to, err := unix.Recvmsg(fd, b, oob, unix.MSG_ERRQUEUE|unix.MSG_DONTWAIT)
	if err != nil {
		return 0, netip.Addr{}
	}
	if a, ok := to.(*unix.SockaddrInet4); ok {
		port = a.Port
	}
	all, err := unix.ParseSocketControlMessage(oob[:n])
	if err != nil {
		return 0, netip.Addr{}
	}
	for _, m := range all {
		// sock_extended_err has 16 bytes, and after it the address of who sent the message.
		if m.Header.Level == unix.IPPROTO_IP && m.Header.Type == unix.IP_RECVERR && len(m.Data) >= 24 && m.Data[4] == unix.SO_EE_ORIGIN_ICMP {
			return port, netip.AddrFrom4([4]byte(m.Data[20:24]))
		}
	}
	return port, netip.IPv4Unspecified()
}
