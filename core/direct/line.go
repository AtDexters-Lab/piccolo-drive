package direct

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/pion/dtls/v3"
	"github.com/pion/dtls/v3/pkg/crypto/prf"
	"github.com/pion/logging"
	"github.com/pion/sctp"
	"github.com/pion/transport/v5/packetio"
	"golang.org/x/crypto/chacha20poly1305"
)

// line is the encrypted line to the other end. Browsers speak DTLS 1.2, and Pion
// makes its handshake. After that the packets with content are sealed and
// opened here, because Pion starts a goroutine for each of them, and on a
// small box that costs more than the encryption.
type line struct {
	send func([]byte)     // takes one packet to where the other end is
	hand *packetio.Buffer // packets of the handshake, for Pion
	in   chan []byte      // packets with content or a goodbye, still sealed
	done chan struct{}
	stop sync.Once
	conn *dtls.Conn

	mu   sync.Mutex // for sending
	out  seal
	next uint64 // number of the next packet
	buf  []byte

	back  seal // only Read uses these
	last  uint64
	seen  uint64 // the 64 packets up to last, as bits
	ready chan struct{}
}

const (
	kindAlert   = 21
	kindContent = 23
	headSize    = 13
	mostPacket  = 1500
	// Pion has sent its last words of the handshake with the numbers from 0 on.
	firstNumber = 1 << 20
)

func newLine(send func([]byte)) *line {
	h := packetio.NewBuffer()
	h.SetLimitCount(64)
	return &line{send: send, hand: h, in: make(chan []byte, 512), done: make(chan struct{}), ready: make(chan struct{}), next: firstNumber, buf: make([]byte, 0, mostPacket)}
}

// arrived takes a packet from the other end. It has to be quick.
func (l *line) arrived(b []byte) {
	for len(b) >= headSize {
		n := headSize + int(binary.BigEndian.Uint16(b[11:]))
		if n > len(b) {
			return
		}
		if (b[0] == kindContent || b[0] == kindAlert) && b[3] == 0 && b[4] == 1 {
			select {
			case l.in <- bytes.Clone(b[:n]):
			default: // it is sent again
			}
		} else {
			l.hand.Write(b[:n], nil)
		}
		b = b[n:]
	}
}

var quietly = func() *logging.DefaultLoggerFactory {
	f := logging.NewDefaultLoggerFactory()
	f.DefaultLogLevel = logging.LogLevelDisabled
	return f
}()

var errStranger = errors.New("this is somebody else")

// shake makes the handshake with the one whose certificate has this print. The
// visitor speaks first.
func (l *line) shake(ctx context.Context, own tls.Certificate, print []byte, visitor bool) error {
	defer context.AfterFunc(ctx, func() { l.hand.Close() })()
	all := []dtls.Option{
		dtls.WithCertificates(own),
		dtls.WithVerifyPeerCertificate(func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errStranger
			}
			if h := sha256.Sum256(raw[0]); subtle.ConstantTimeCompare(h[:], print) != 1 {
				return errStranger
			}
			return nil
		}),
		dtls.WithFlightInterval(300 * time.Millisecond),
		dtls.WithMTU(1200),
		dtls.WithLoggerFactory(quietly),
	}
	c, err := (*dtls.Conn)(nil), error(nil)
	if visitor {
		c, err = dtls.ClientWithOptions(&handshake{l: l}, nowhere{}, append(both[dtls.ClientOption](all),
			dtls.WithCipherSuites(dtls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256, dtls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256),
			dtls.WithInsecureSkipVerify(true))...) // nobody vouches for the box here, its print does
	} else {
		b, n := make([]byte, mostPacket), 0
		if n, _, err = l.hand.Read(b, nil); err != nil {
			return err
		}
		// Pion takes what the visitor likes best. That is often AES, which costs
		// a small box twice as much.
		suite := dtls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256
		if !knows(b[:n], uint16(suite)) {
			suite = dtls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256
		}
		c, err = dtls.ServerWithOptions(&handshake{l: l, first: b[:n]}, nowhere{}, append(both[dtls.ServerOption](all),
			dtls.WithCipherSuites(suite),
			// Browsers ask for the encryption of sound and pictures too, and take a
			// refusal as the end. It stays unused.
			dtls.WithSRTPProtectionProfiles(dtls.SRTP_AEAD_AES_128_GCM, dtls.SRTP_AEAD_AES_256_GCM, dtls.SRTP_AES128_CM_HMAC_SHA1_80, dtls.SRTP_AES128_CM_HMAC_SHA1_32),
			dtls.WithClientAuth(dtls.RequireAnyClientCert),
			dtls.WithInsecureSkipVerifyHello(true))...) // it is known already that the visitor is there
	}
	if err != nil {
		return err
	}
	l.conn = c
	if err := c.HandshakeContext(ctx); err != nil {
		return err
	}
	st, ok := c.ConnectionState()
	if !ok {
		return errors.New("the handshake has no result")
	}
	b, err := st.MarshalBinary()
	if err != nil {
		return err
	}
	var k struct {
		LocalRandom, RemoteRandom [32]byte
		CipherSuiteID             uint16
		MasterSecret              []byte
	}
	if err := gob.NewDecoder(bytes.NewReader(b)).Decode(&k); err != nil {
		return err
	}
	keyLen, ivLen, with := 32, 12, chacha20poly1305.New
	if dtls.CipherSuiteID(k.CipherSuiteID) == dtls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256 {
		keyLen, ivLen, with = 16, 4, func(key []byte) (cipher.AEAD, error) {
			b, err := aes.NewCipher(key)
			if err != nil {
				return nil, err
			}
			return cipher.NewGCM(b)
		}
	}
	v, box, fromVisitor, fromBox := k.RemoteRandom, k.LocalRandom, &l.back, &l.out
	if visitor {
		v, box, fromVisitor, fromBox = k.LocalRandom, k.RemoteRandom, &l.out, &l.back
	}
	keys, err := prf.GenerateEncryptionKeys(k.MasterSecret, v[:], box[:], 0, keyLen, ivLen, sha256.New)
	if err != nil {
		return err
	}
	if fromVisitor.a, err = with(keys.ClientWriteKey); err != nil {
		return err
	}
	if fromBox.a, err = with(keys.ServerWriteKey); err != nil {
		return err
	}
	fromVisitor.iv, fromBox.iv = keys.ClientWriteIV, keys.ServerWriteIV
	close(l.ready)
	return nil
}

// both takes options for either end as options for one of them.
func both[T, O any](some []O) (all []T) {
	for _, o := range some {
		all = append(all, any(o).(T))
	}
	return all
}

// options are the same for both ends.
func options[T any](l *line) []T {
	return both[T]([]sctp.AssociationOption{sctp.WithNetConn(l), sctp.WithLoggerFactory(quietly), sctp.WithMaxMessageSize(mostMessage), sctp.WithEnableZeroChecksum(true), sctp.WithRTOMax(3000),
		// Usually a lost packet halves the speed, which mobile networks don't
		// deserve: with 1 in 100 lost, a film would stop. These were the best of
		// five settings on fast, slow and bad lines.
		sctp.WithMinCwnd(64 << 10), sctp.WithFastRtxWnd(64 << 10), sctp.WithCwndCAStep(4800)})
}

// knows says whether a visitor's first packet names this cipher suite.
func knows(hello []byte, suite uint16) bool {
	const before = headSize + 12 + 2 + 32 // the heads, the version and random bytes
	if len(hello) < before {
		return false
	}
	b := hello[before:]
	for range 2 { // the session and the cookie
		if len(b) == 0 || len(b) < 1+int(b[0]) {
			return false
		}
		b = b[1+int(b[0]):]
	}
	if len(b) < 2 {
		return false
	}
	for all := b[2:min(len(b), 2+int(binary.BigEndian.Uint16(b)))]; len(all) >= 2; all = all[2:] {
		if binary.BigEndian.Uint16(all) == suite {
			return true
		}
	}
	return false
}

// seal encrypts packets in one direction, as RFC 7905 and RFC 5288 say.
type seal struct {
	a  cipher.AEAD
	iv []byte
}

// nonce returns the number that is used once, and how much of it the packet shows.
func (s *seal) nonce(to *[12]byte, number []byte) (shown int) {
	copy(to[:], s.iv)
	if len(s.iv) == 4 {
		copy(to[4:], number)
		return 8
	}
	for i, b := range number {
		to[4+i] ^= b
	}
	return 0
}

// put sends one packet, and has l.mu.
func (l *line) put(kind byte, p []byte) {
	number := 1<<48 | l.next // in the epoch after the handshake
	l.next++
	b := append(l.buf[:0], kind, 0xfe, 0xfd)
	b = binary.BigEndian.AppendUint64(b, number)
	var n [12]byte
	shown := l.out.nonce(&n, b[3:11])
	b = binary.BigEndian.AppendUint16(b, uint16(shown+len(p)+l.out.a.Overhead()))
	b = append(b, n[12-shown:]...)
	var about [13]byte
	copy(about[:], b[3:11])
	copy(about[8:], b[:3])
	binary.BigEndian.PutUint16(about[11:], uint16(len(p)))
	b = l.out.a.Seal(b, n[:], p, about[:])
	l.buf = b
	l.send(b)
}

// open reads one packet into p, or says that it is not good.
func (l *line) open(p, b []byte) (int, bool) {
	number := binary.BigEndian.Uint64(b[3:]) & (1<<48 - 1)
	old := uint64(0)
	if number <= l.last {
		if old = l.last - number; old >= 64 || l.seen&(1<<old) != 0 {
			return 0, false
		}
	}
	var n [12]byte
	shown := l.back.nonce(&n, b[3:11])
	b2 := b[headSize:]
	if shown > 0 {
		if len(b2) < shown {
			return 0, false
		}
		copy(n[4:], b2[:shown])
		b2 = b2[shown:]
	}
	size := len(b2) - l.back.a.Overhead()
	if size < 0 || size > len(p) {
		return 0, false
	}
	var about [13]byte
	copy(about[:], b[3:11])
	copy(about[8:], b[:3])
	binary.BigEndian.PutUint16(about[11:], uint16(size))
	if _, err := l.back.a.Open(p[:0], n[:], b2, about[:]); err != nil {
		return 0, false
	}
	if number > l.last {
		l.seen = l.seen<<(number-l.last) | 1 // by 64 or more it is 0
		l.last = number
	} else {
		l.seen |= 1 << old
	}
	return size, true
}

// Read, Write and the rest make it a net.Conn for SCTP. Each call is a packet.
func (l *line) Read(p []byte) (int, error) {
	for {
		select {
		case b := <-l.in:
			n, ok := l.open(p, b)
			if ok && b[0] == kindAlert { // the other end leaves
				l.Close()
				return 0, io.EOF
			} else if ok {
				return n, nil
			}
		case <-l.done:
			return 0, io.EOF
		}
	}
}

func (l *line) Write(p []byte) (int, error) {
	select {
	case <-l.done:
		return 0, net.ErrClosed
	default:
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.put(kindContent, p)
	return len(p), nil
}

// Close says goodbye, so the other end need not wait.
func (l *line) Close() error {
	l.stop.Do(func() {
		select {
		case <-l.ready:
			l.mu.Lock()
			l.put(kindAlert, []byte{1, 0})
			l.mu.Unlock()
		default:
		}
		close(l.done)
		l.hand.Close()
		if l.conn != nil {
			go l.conn.Close() // it wants to say goodbye too, and may wait for that
		}
	})
	return nil
}

func (l *line) LocalAddr() net.Addr              { return nowhere{} }
func (l *line) RemoteAddr() net.Addr             { return nowhere{} }
func (l *line) SetDeadline(time.Time) error      { return nil }
func (l *line) SetReadDeadline(time.Time) error  { return nil }
func (l *line) SetWriteDeadline(time.Time) error { return nil }

// nowhere is the other end's address for those who need not know that it can
// change at any moment.
type nowhere struct{}

func (nowhere) Network() string { return "udp" }
func (nowhere) String() string  { return "visitor" }

// handshake is the line as Pion sees it.
type handshake struct {
	l     *line
	first []byte // was read already
}

func (h *handshake) ReadFrom(p []byte) (int, net.Addr, error) {
	if b := h.first; b != nil {
		h.first = nil
		return copy(p, b), nowhere{}, nil
	}
	n, _, err := h.l.hand.Read(p, nil)
	return n, nowhere{}, err
}

func (h *handshake) WriteTo(p []byte, _ net.Addr) (int, error) {
	h.l.send(p)
	return len(p), nil
}

func (h *handshake) Close() error                      { return h.l.hand.Close() }
func (h *handshake) LocalAddr() net.Addr               { return nowhere{} }
func (h *handshake) SetDeadline(t time.Time) error     { return h.l.hand.SetReadDeadline(t) }
func (h *handshake) SetReadDeadline(t time.Time) error { return h.l.hand.SetReadDeadline(t) }
func (h *handshake) SetWriteDeadline(time.Time) error  { return nil }
