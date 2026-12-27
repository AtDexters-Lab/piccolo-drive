package remote

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AtDexters-Lab/namek-server/pkg/namekclient"
	"golang.org/x/crypto/acme"
)

// Authority is where the disk gets its certificate: https://letsencrypt.org.
const Authority = "https://acme-v02.api.letsencrypt.org/directory"

// Cert is what browsers want to see: a certificate for the disk's name from an
// authority they know. It is for the key the disk has anyway. Our app looks at
// that key and at nothing else, so a link is good for both, and stays good with
// the next certificate.
type Cert struct {
	from string
	key  crypto.Signer
	save func([]byte) error
	now  atomic.Pointer[tls.Certificate]

	mu   sync.Mutex // held while a new one is on its way
	wait time.Duration
	next time.Time     // not before
	me   crypto.Signer // our account there, a new one each time the program runs
}

// paper is how it is kept. Nothing in it is secret.
type paper struct {
	From  string   `json:"from"`
	Chain [][]byte `json:"chain"`
}

// NewCert takes the certificate from last time, if there is one.
func NewCert(from string, key crypto.Signer, was []byte, save func([]byte) error) *Cert {
	c := &Cert{from: from, key: key, save: save}
	var p paper
	if json.Unmarshal(was, &p) == nil && p.From == from {
		if x, err := c.check(p.Chain); err == nil {
			c.now.Store(x)
		}
	}
	return c
}

func (c *Cert) check(chain [][]byte) (*tls.Certificate, error) {
	if len(chain) == 0 {
		return nil, errors.New("the certificate is empty")
	}
	leaf, err := x509.ParseCertificate(chain[0])
	if err != nil {
		return nil, err
	}
	ours, err := x509.MarshalPKIXPublicKey(c.key.Public())
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(leaf.RawSubjectPublicKeyInfo, ours) {
		return nil, errors.New("the certificate is for another key")
	}
	return &tls.Certificate{Certificate: chain, PrivateKey: c.key, Leaf: leaf}, nil
}

// For returns the certificate to show to somebody who asks for this name, or
// nil if there is none.
func (c *Cert) For(name string) *tls.Certificate {
	if x := c.now.Load(); x != nil && name != "" && x.Leaf.VerifyHostname(name) == nil {
		return x
	}
	return nil
}

// due reports whether it is time for a new one: when a third of its life is
// left. A box has no clock of its own and can be off for months, so nothing
// here counts on being asked in time.
func due(x *x509.Certificate) bool {
	return time.Until(x.NotAfter) < x.NotAfter.Sub(x.NotBefore)/3
}

// look gets a new certificate if one is needed. That takes half a minute, and
// nobody waits for it.
func (c *Cert) look(ctx context.Context, nc *namekclient.Client, host string) {
	if x := c.For(host); x != nil && !due(x.Leaf) || !c.mu.TryLock() {
		return
	}
	if time.Now().Before(c.next) {
		c.mu.Unlock()
		return
	}
	go func() {
		defer c.mu.Unlock()
		x, err := c.get(ctx, nc, host)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// They let a disk fail five times an hour.
			c.wait = min(max(2*c.wait, 5*time.Minute), 6*time.Hour)
			c.next = time.Now().Add(c.wait)
			log.Printf("no certificate for browsers yet: %v (again in %v)", err, c.wait)
			return
		}
		c.wait = 0
		c.now.Store(x)
		log.Printf("browsers trust the disk until %s", x.Leaf.NotAfter.Format(time.DateOnly))
		b, err := json.Marshal(paper{c.from, x.Certificate})
		if err == nil {
			err = c.save(b)
		}
		if err != nil {
			log.Printf("the certificate is not saved, so there will be a new one after a restart: %v", err)
		}
	}()
}

func (c *Cert) get(ctx context.Context, nc *namekclient.Client, host string) (*tls.Certificate, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if c.me == nil {
		me, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		c.me = me
	}
	a := &acme.Client{Key: c.me, DirectoryURL: c.from, HTTPClient: outside, UserAgent: "piccolo-drive"}
	if _, err := a.Register(ctx, &acme.Account{}, acme.AcceptTOS); err != nil && err != acme.ErrAccountAlreadyExists {
		return nil, fmt.Errorf("it gives us no account: %w", err)
	}
	o, err := a.AuthorizeOrder(ctx, acme.DomainIDs(host))
	if err != nil {
		return nil, err
	}
	for _, at := range o.AuthzURLs {
		if err := prove(ctx, a, nc, at, host); err != nil {
			return nil, err
		}
	}
	if o, err = a.WaitOrder(ctx, o.URI); err != nil {
		return nil, err
	}
	ask, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: []string{host}}, c.key)
	if err != nil {
		return nil, err
	}
	chain, _, err := a.CreateOrderCert(ctx, o.FinalizeURL, ask, true)
	if err != nil {
		return nil, err
	}
	x, err := c.check(chain)
	if err == nil {
		err = x.Leaf.VerifyHostname(host)
	}
	return x, err
}

// prove shows that the name is the disk's: Namek, who answers when somebody
// asks where that name is, says for a moment what the authority wants to hear.
func prove(ctx context.Context, a *acme.Client, nc *namekclient.Client, at, host string) error {
	z, err := a.GetAuthorization(ctx, at)
	if err != nil || z.Status == acme.StatusValid {
		return err
	}
	var ways []string
	for _, ch := range z.Challenges {
		if ways = append(ways, ch.Type); ch.Type != "dns-01" {
			continue
		}
		say, err := a.DNS01ChallengeRecord(ch.Token)
		if err != nil {
			return err
		}
		said, err := nc.CreateACMEChallenge(ctx, say, host)
		if err != nil {
			return fmt.Errorf("Namek does not answer for us: %w", err)
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			nc.DeleteACMEChallenge(ctx, said.ID) // it forgets it after an hour anyway
		}()
		if _, err := a.Accept(ctx, ch); err != nil {
			return err
		}
		_, err = a.WaitAuthorization(ctx, z.URI)
		return err
	}
	return fmt.Errorf("it knows no way we can prove the name, only %s", strings.Join(ways, ", "))
}
