package remote

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AtDexters-Lab/namek-server/pkg/namekclient"
	"github.com/AtDexters-Lab/nexus-proxy/client"
	"github.com/gorilla/websocket"
)

// Namek is where our devices register and get their names.
const Namek = "https://namek.piccolo0.atdexters.com"

const (
	// For each visitor with a slow line up to 4 MB wait in our memory.
	most  = 160
	again = 5 * time.Minute // Namek is asked this often whether something is new
)

// Remote is the disk's way in from the internet. It is the listener where those
// visitors arrive.
type Remote struct {
	namek string
	save  func(Disk) error  // keeps it on the disk
	named func(host string) // is told the disk's name
	keys  *keys
	cert  *Cert // what browsers want to see
	come  chan net.Conn
	open  atomic.Int32  // visitors
	stale chan struct{} // Namek did not know us any more
	shut  chan struct{}
	close sync.Once

	mu    sync.Mutex
	disk  Disk
	nc    *namekclient.Client
	lines map[string]context.CancelFunc // to the relays; only Run uses it
}

// New prepares it. An empty Disk gets keys, which takes some seconds.
func New(namek string, d Disk, c *Cert, save func(Disk) error, named func(host string)) (*Remote, error) {
	if len(d.Opens) == 0 || len(d.Signs) == 0 {
		n, err := newKeys()
		if err != nil {
			return nil, err
		}
		// They are safe before Namek hears of them, so the disk cannot lose a
		// name it has just got.
		if d = n; save(d) != nil {
			return nil, errors.New("the disk's keys cannot be saved")
		}
	}
	k, err := d.keys()
	if err != nil {
		return nil, fmt.Errorf("the disk's keys: %w", err)
	}
	r := &Remote{namek: namek, save: save, named: named, keys: k, cert: c, disk: d, come: make(chan net.Conn), stale: make(chan struct{}, 1),
		shut: make(chan struct{}), lines: map[string]context.CancelFunc{}}
	r.nc = r.client(d.Device)
	return r, nil
}

// Run keeps the disk reachable until ctx ends.
func (r *Remote) Run(ctx context.Context) {
	if r.disk.Host != "" {
		r.named(r.disk.Host)
		r.keep(ctx, r.disk.Relays)
	}
	for wait := time.Duration(0); ; {
		pause := again
		if err := r.refresh(ctx); err == nil {
			wait = 0
		} else if ctx.Err() == nil {
			wait = min(max(2*wait, 5*time.Second), again)
			pause = wait
			log.Printf("Namek: %v (again in %v)", err, pause)
		}
		select {
		case <-ctx.Done():
			return
		case <-r.stale:
		case <-time.After(pause):
		}
	}
}

// refresh asks Namek for the disk's name and the relays to use. A disk Namek
// does not know is registered, and gets the same name again if it had one.
func (r *Remote) refresh(ctx context.Context) error {
	now := r.disk
	forgotten := now.Device == ""
	if !forgotten {
		info, err := r.nc.GetDeviceInfo(ctx)
		if forgotten = unknown(err); !forgotten {
			if err != nil {
				return err
			}
			now.Host, now.Relays, now.Lookup = info.Hostname, info.NexusEndpoints, info.RelayServices["stun"]
		}
	}
	if forgotten {
		// With a client of its own, because this changes the client while
		// others may be asking for tokens with it.
		x, err := r.client("").Enroll(ctx)
		if err != nil {
			return fmt.Errorf("it does not register the disk: %w", err)
		}
		now.Device, now.Host, now.Relays, now.Lookup = x.DeviceID, x.Hostname, x.NexusEndpoints, x.RelayServices["stun"]
		log.Printf("registered as %s", now.Host)
	}
	if len(now.Relays) == 0 { // better the ones we had than none
		now.Relays = r.disk.Relays
	}
	if len(now.Lookup) == 0 {
		now.Lookup = r.disk.Lookup
	}
	if now.Host == "" {
		return errors.New("it has no name for the disk")
	}
	slices.Sort(now.Relays)
	slices.Sort(now.Lookup)
	was := r.disk
	if now.Device != was.Device || now.Host != was.Host || !slices.Equal(now.Relays, was.Relays) || !slices.Equal(now.Lookup, was.Lookup) {
		if err := r.save(now); err != nil {
			log.Printf("the disk's name is not saved, so it is asked for again after a restart: %v", err)
		}
		r.mu.Lock()
		r.disk, r.nc = now, r.client(now.Device)
		r.mu.Unlock()
	}
	if now.Host != was.Host {
		r.named(now.Host)
		r.keep(ctx, nil) // the lines that are open are for the old name
	}
	r.keep(ctx, now.Relays)
	r.cert.look(ctx, r.nc, now.Host)
	if len(now.Relays) == 0 {
		return errors.New("it has no relay for the disk")
	}
	return nil
}

// unknown reports whether Namek no longer knows the disk. That a number it has
// drawn is too old passes by itself.
func unknown(err error) bool {
	var x *namekclient.APIError
	if !errors.As(err, &x) || x.StatusCode != http.StatusUnauthorized {
		return false
	}
	said := strings.ToLower(x.Message)
	return !strings.Contains(said, "nonce expired") && !strings.Contains(said, "expired nonce") && !strings.Contains(said, "nonce invalid")
}

func (r *Remote) client(device string) *namekclient.Client {
	o := []namekclient.Option{namekclient.WithHTTPClient(outside), namekclient.WithHardwareModel("piccolo-drive, keys on the disk")}
	if device != "" {
		o = append(o, namekclient.WithDeviceID(device))
	}
	return namekclient.New(r.namek, r.keys, o...)
}

// Lookup returns the servers that say where the internet sees somebody.
func (r *Remote) Lookup() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.disk.Lookup
}

// IssueToken asks Namek for what a relay wants to see: when the line begins,
// after the relay's own question, and again every five minutes.
func (r *Remote) IssueToken(ctx context.Context, q client.TokenRequest) (client.Token, error) {
	r.mu.Lock()
	nc := r.nc
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stage := map[client.TokenStage]int{client.StageHandshake: 0, client.StageAttest: 1, client.StageReauth: 2}[q.Stage]
	t, err := nc.RequestNexusToken(ctx, stage, q.SessionNonce)
	if unknown(err) {
		select {
		case r.stale <- struct{}{}:
		default:
		}
	}
	return client.Token{Value: t}, err
}

// keep has a line open to each of these relays and to no other.
func (r *Remote) keep(ctx context.Context, relays []string) {
	for _, at := range relays {
		if r.lines[at] == nil {
			var c context.Context
			c, r.lines[at] = context.WithCancel(ctx)
			go r.line(c, at)
		}
	}
	for at, stop := range r.lines {
		if !slices.Contains(relays, at) {
			stop()
			delete(r.lines, at)
		}
	}
}

// line keeps the line to one relay. Its client connects again by itself, but
// stops for good after it was refused five times, so then there is a new one.
func (r *Remote) line(ctx context.Context, at string) {
	r.mu.Lock()
	host := r.disk.Host
	r.mu.Unlock()
	for wait := 5 * time.Second; ; wait = min(2*wait, time.Minute) {
		c, err := client.New(client.ClientBackendConfig{Name: "relay", Hostnames: []string{host}, NexusAddress: at, Weight: 1,
			// The same numbers as in piccolod.
			Attestation: client.AttestationOptions{TokenTTL: time.Minute, CacheHandshake: 5 * time.Second, HandshakeMaxAgeSeconds: 5,
				ReauthIntervalSeconds: 300, ReauthGraceSeconds: 30, MaintenanceGraceCapSeconds: 600},
		}, client.WithTokenProvider(r), client.WithConnectHandler(r.visitor), client.WithEventHandler(func(e client.Event) {
			switch e.Type {
			case client.EventConnected:
				log.Printf("%s: connected", at)
			case client.EventDisconnected:
				log.Printf("%s: disconnected %s", at, e.Reason)
			}
		}))
		if err == nil {
			c.Start(ctx)
			c.Stop()
		}
		if ctx.Err() == nil {
			log.Printf("%s: refused (%v), again in %v", at, err, wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

var errNotHere = errors.New("only encrypted visits, and not too many at a time")

// visitor lets somebody in whom a relay brings, still encrypted for the disk's
// own certificate.
func (r *Remote) visitor(ctx context.Context, q client.ConnectRequest) (net.Conn, error) {
	if !q.IsTLS || q.Transport == client.TransportUDP {
		return nil, errNotHere
	}
	v := &visit{r: r}
	if r.open.Add(1) > most {
		r.open.Add(-1)
		return nil, errNotHere
	}
	ours, theirs, err := pair()
	if err != nil {
		r.open.Add(-1)
		return nil, err
	}
	v.Conn = theirs
	select {
	case r.come <- ours:
		return v, nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-r.shut:
		err = net.ErrClosed
	}
	ours.Close()
	v.Close()
	return nil, err
}

type visit struct {
	net.Conn
	r    *Remote
	once sync.Once
}

func (v *visit) Close() error {
	v.once.Do(func() { v.r.open.Add(-1) })
	return v.Conn.Close()
}

func (r *Remote) Accept() (net.Conn, error) {
	select {
	case c := <-r.come:
		return c, nil
	case <-r.shut:
		return nil, net.ErrClosed
	}
}

func (r *Remote) Close() error {
	r.close.Do(func() { close(r.shut) })
	return nil
}

func (r *Remote) Addr() net.Addr { return &net.UnixAddr{Name: "relays", Net: "unix"} }

// A box can change from Wi-Fi to cable at any moment, and a connection that is
// kept for later is dead then. So every question to Namek and to the authority,
// and every line to a relay, begins with a new one, and it is given up quickly.
var (
	dialer  = &net.Dialer{Timeout: 5 * time.Second}
	outside = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		DisableKeepAlives:   true,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}},
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
	}}
)

func init() {
	// The relays' client dials with this one. By itself it would wait 45 seconds.
	websocket.DefaultDialer = &websocket.Dialer{NetDialContext: dialer.DialContext, HandshakeTimeout: 15 * time.Second}
}
