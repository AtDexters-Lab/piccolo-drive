// Package slowline makes a fast connection behave like an internet line: it
// has a limited rate, shared by all connections, and everything takes a while
// to arrive.
package slowline

import (
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Line is a proxy in front of one address.
type Line struct {
	l      net.Listener
	to     string
	delay  time.Duration // one way
	up     way
	down   way
	mu     sync.Mutex
	conns  map[net.Conn]bool
	broken atomic.Bool
}

type way struct {
	mu    sync.Mutex
	rate  float64 // bytes per second
	next  time.Time
	bytes atomic.Int64
}

// New listens on addr and passes everything on to to. Rates are in Mbit/s as
// seen from the computer that connects: down is what it receives.
func New(addr, to string, down, up float64, delay time.Duration) (*Line, error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	x := &Line{l: l, to: to, delay: delay, conns: map[net.Conn]bool{}}
	x.up.rate, x.down.rate = up*1e6/8, down*1e6/8
	go x.accept()
	return x, nil
}

func (x *Line) Addr() string { return x.l.Addr().String() }

// Moved returns how many bytes went each way.
func (x *Line) Moved() (down, up int64) { return x.down.bytes.Load(), x.up.bytes.Load() }

// Break cuts the line, or repairs it.
func (x *Line) Break(on bool) {
	x.broken.Store(on)
	if on {
		x.mu.Lock()
		for c := range x.conns {
			c.Close()
		}
		x.mu.Unlock()
	}
}

func (x *Line) Close() { x.l.Close(); x.Break(true) }

func (x *Line) accept() {
	for {
		c, err := x.l.Accept()
		if err != nil {
			return
		}
		go x.serve(c)
	}
}

func (x *Line) keep(c net.Conn, on bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if on {
		x.conns[c] = true
	} else {
		delete(x.conns, c)
	}
}

func (x *Line) serve(near net.Conn) {
	defer near.Close()
	if x.broken.Load() {
		return
	}
	x.keep(near, true)
	defer x.keep(near, false)
	time.Sleep(2 * x.delay) // opening a connection takes one trip there and back
	far, err := net.Dial("tcp", x.to)
	if err != nil {
		return
	}
	defer far.Close()
	x.keep(far, true)
	defer x.keep(far, false)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); x.pass(far, near, &x.up) }()
	go func() { defer wg.Done(); x.pass(near, far, &x.down) }()
	wg.Wait()
}

type parcel struct {
	b  []byte
	at time.Time
}

func (x *Line) pass(dst, src net.Conn, w *way) {
	road := make(chan parcel, 256) // up to 4 MB on the way per connection
	go func() {
		defer close(road)
		for {
			b := make([]byte, 16<<10)
			n, err := src.Read(b)
			if n > 0 {
				w.mu.Lock()
				now := time.Now()
				if w.next.Before(now) {
					w.next = now
				}
				w.next = w.next.Add(time.Duration(float64(n) / w.rate * 1e9))
				at := w.next
				w.mu.Unlock()
				w.bytes.Add(int64(n))
				road <- parcel{b[:n], at.Add(x.delay)}
				// Do not take much more than the line can carry, or closing a
				// connection would not free the line.
				if ahead := time.Until(at) - 100*time.Millisecond; ahead > 0 {
					time.Sleep(ahead)
				}
			}
			if err != nil {
				return
			}
		}
	}()
	for p := range road {
		if d := time.Until(p.at); d > 0 {
			time.Sleep(d)
		}
		if _, err := dst.Write(p.b); err != nil {
			src.Close()
			for range road {
			}
			return
		}
	}
	if c, ok := dst.(interface{ CloseWrite() error }); ok {
		c.CloseWrite()
	} else {
		dst.Close()
	}
}
