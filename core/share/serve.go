package share

import (
	"bytes"
	"context"
	"crypto/tls"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Everybody can reach the box, but only people with the link may use it. So
// whoever has not shown the right key gets little time, little memory and few
// places, and cannot keep the others out.
const (
	mostStrangers = 64
	mostGuests    = 1024 // in all
	quiet         = 60 * time.Second
)

// Serve answers requests until ctx ends. Without t they are not encrypted.
func (s *Server) Serve(ctx context.Context, l net.Listener, t *tls.Config) error {
	d := &door{Listener: l, all: map[*guest]bool{}, far: l.Addr().Network() != "tcp"}
	if l = d; t != nil {
		l = tls.NewListener(l, t)
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       3 * time.Minute,
		MaxHeaderBytes:    128 << 10,
		ErrorLog:          log.New(serverLog{}, "", 0),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if t, ok := c.(*tls.Conn); ok {
				c = t.NetConn()
			}
			return context.WithValue(ctx, guestKey{}, c)
		},
	}
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(closed)
		s.stop() // so nobody waits for anything any more
		d.clear()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
		srv.Close()
	})
	err := srv.Serve(l)
	if stop() { // it ended on its own
		return err
	}
	<-closed
	return nil
}

// serverLog leaves out what strangers can cause as often as they like.
type serverLog struct{}

func (serverLog) Write(b []byte) (int, error) {
	if !bytes.Contains(b, []byte("TLS handshake error")) {
		log.Printf("%s", bytes.TrimSpace(b))
	}
	return len(b), nil
}

type guestKey struct{}

// welcome is called when somebody has shown the right key. From then on a
// request may take as long as it needs.
func welcome(w http.ResponseWriter, r *http.Request) {
	if g, ok := r.Context().Value(guestKey{}).(*guest); ok {
		g.door.know(g)
	}
	http.NewResponseController(w).SetReadDeadline(time.Time{})
}

// far says whether a relay has brought this visitor.
func far(r *http.Request) bool {
	g, ok := r.Context().Value(guestKey{}).(*guest)
	return ok && g.door.far
}

// stillReading gives the other computer time for the next part of what it
// sends, and stillWriting to take the next part of an answer.
func stillReading(w http.ResponseWriter) {
	http.NewResponseController(w).SetReadDeadline(time.Now().Add(quiet))
}

func stillWriting(w http.ResponseWriter) {
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(quiet))
}

// door counts who is there.
type door struct {
	net.Listener
	far       bool // a relay brings them
	mu        sync.Mutex
	all       map[*guest]bool
	strangers []*guest // who has not shown the key yet, oldest first
}

type guest struct {
	net.Conn
	door   *door
	number uint64 // no other one ever has it
}

var guests atomic.Uint64

func (d *door) Accept() (net.Conn, error) {
	for {
		c, err := d.Listener.Accept()
		if err != nil {
			return nil, err
		}
		g := &guest{c, d, guests.Add(1)}
		d.mu.Lock()
		full := len(d.all) >= mostGuests
		var out *guest
		if len(d.strangers) > 0 && (full || len(d.strangers) >= mostStrangers) {
			out, full = d.strangers[0], false
			d.forgetLocked(out)
			delete(d.all, out)
		}
		if !full {
			d.all[g] = true
			d.strangers = append(d.strangers, g)
		}
		d.mu.Unlock()
		if out != nil {
			out.Conn.Close()
		}
		if !full {
			return g, nil
		}
		c.Close()
	}
}

func (d *door) forgetLocked(g *guest) {
	for i, x := range d.strangers {
		if x == g {
			d.strangers = append(d.strangers[:i], d.strangers[i+1:]...)
			return
		}
	}
}

// clear sends the strangers away, because nobody waits for them at the end.
func (d *door) clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, g := range d.strangers {
		g.Conn.Close()
	}
}

func (d *door) know(g *guest) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forgetLocked(g)
}

func (g *guest) Close() error {
	g.door.mu.Lock()
	g.door.forgetLocked(g)
	delete(g.door.all, g)
	g.door.mu.Unlock()
	return g.Conn.Close()
}
