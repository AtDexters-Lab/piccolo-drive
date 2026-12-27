//go:build !windows

package remote

import (
	"net"
	"os"
	"syscall"
)

// pair returns the two ends of a connection inside this program.
func pair() (a, b net.Conn, err error) {
	syscall.ForkLock.RLock()
	x, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(x[0])
		syscall.CloseOnExec(x[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, err
	}
	f, g := os.NewFile(uintptr(x[0]), "visitor"), os.NewFile(uintptr(x[1]), "visitor")
	defer f.Close() // the connections have copies
	defer g.Close()
	if a, err = net.FileConn(f); err != nil {
		return nil, nil, err
	}
	if b, err = net.FileConn(g); err != nil {
		a.Close()
		return nil, nil, err
	}
	return a, b, nil
}
