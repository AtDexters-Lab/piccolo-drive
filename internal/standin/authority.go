// Package standin has a small stand-in for Let's Encrypt, for tests.
package standin

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
)

// Authority gives out certificates to whoever can prove a name.
type Authority struct {
	*httptest.Server
	Root *x509.Certificate // browsers know this one
	// Look says what Namek answers for a name now.
	Look func(name string) []string

	mu    sync.Mutex
	key   *ecdsa.PrivateKey
	Given int           // certificates so far
	Life  time.Duration // of the next one
	Old   time.Duration // and how long ago it began
	Shut  bool

	me     string // the account's key, as a proof mentions it
	host   string
	proven bool
	chain  []byte
}

const token = "a-token-from-the-authority"

func NewAuthority(t *testing.T) *Authority {
	a := &Authority{Life: 90 * 24 * time.Hour, Old: time.Hour, Look: func(string) []string { return nil }}
	a.key, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	x := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "stand-in authority"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(1000 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, x, x, &a.key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	a.Root, _ = x509.ParseCertificate(der)
	a.Server = httptest.NewServer(a)
	t.Cleanup(a.Close)
	return a
}

// Set changes how it behaves.
func (a *Authority) Set(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f()
}

func (a *Authority) Count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Given
}

func (a *Authority) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Shut {
		http.Error(w, "closed", http.StatusForbidden)
		return
	}
	w.Header().Set("Replay-Nonce", fmt.Sprint("n", time.Now().UnixNano()))
	var in struct{ Protected, Payload string }
	json.NewDecoder(r.Body).Decode(&in)
	part := func(s string, v any) {
		b, _ := base64.RawURLEncoding.DecodeString(s)
		json.Unmarshal(b, v)
	}
	answer := func(code int, place string, v any) {
		if place != "" {
			w.Header().Set("Location", a.URL+place)
		}
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(v)
	}
	type m = map[string]any
	order := func(status string) m {
		return m{"status": status, "identifiers": []m{{"type": "dns", "value": a.host}}, "authorizations": []string{a.URL + "/proof"}, "finalize": a.URL + "/finish", "certificate": a.URL + "/chain"}
	}
	state := map[bool]string{false: "pending", true: "valid"}[a.proven]
	switch r.URL.Path {
	case "/":
		answer(200, "", m{"newNonce": a.URL + "/number", "newAccount": a.URL + "/account", "newOrder": a.URL + "/order", "meta": m{"termsOfService": a.URL + "/terms"}})
	case "/number":
	case "/account":
		var said struct {
			Terms bool `json:"termsOfServiceAgreed"`
		}
		var by struct{ JWK struct{ X, Y string } }
		part(in.Payload, &said)
		part(in.Protected, &by)
		if !said.Terms {
			answer(http.StatusForbidden, "", m{"type": "urn:ietf:params:acme:error:userActionRequired"})
			return
		}
		x, _ := base64.RawURLEncoding.DecodeString(by.JWK.X)
		y, _ := base64.RawURLEncoding.DecodeString(by.JWK.Y)
		me, _ := acme.JWKThumbprint(&ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)})
		if me == a.me {
			answer(http.StatusOK, "/account/1", m{"status": "valid"})
			return
		}
		a.me = me
		answer(http.StatusCreated, "/account/1", m{"status": "valid"})
	case "/order":
		var want struct{ Identifiers []struct{ Value string } }
		part(in.Payload, &want)
		a.host, a.proven = want.Identifiers[0].Value, false
		answer(http.StatusCreated, "/order/1", order("pending"))
	case "/proof":
		answer(200, "", m{"status": state, "identifier": m{"type": "dns", "value": a.host},
			"challenges": []m{{"type": "http-01", "url": a.URL + "/other", "token": token}, {"type": "dns-01", "url": a.URL + "/try", "token": token, "status": state}}})
	case "/try":
		h := sha256.Sum256([]byte(token + "." + a.me))
		want := base64.RawURLEncoding.EncodeToString(h[:])
		for _, x := range a.Look("_acme-challenge." + a.host) {
			a.proven = a.proven || x == want
		}
		if !a.proven {
			answer(http.StatusForbidden, "", m{"type": "urn:ietf:params:acme:error:unauthorized", "detail": "nobody answers that for " + a.host})
			return
		}
		answer(200, "", m{"type": "dns-01", "url": a.URL + "/try", "token": token, "status": "processing"})
	case "/order/1":
		answer(200, "/order/1", order(map[bool]string{false: "pending", true: "ready"}[a.proven]))
	case "/finish":
		var said struct{ CSR string }
		part(in.Payload, &said)
		b, _ := base64.RawURLEncoding.DecodeString(said.CSR)
		q, err := x509.ParseCertificateRequest(b)
		if err != nil || q.CheckSignature() != nil || !a.proven || strings.Join(q.DNSNames, " ") != a.host {
			answer(http.StatusForbidden, "", m{"type": "urn:ietf:params:acme:error:badCSR"})
			return
		}
		a.sign(q.PublicKey)
		answer(200, "/order/1", order("valid"))
	case "/chain":
		w.Header().Set("Content-Type", "application/pem-certificate-chain")
		w.Write(a.chain)
	default:
		http.NotFound(w, r)
	}
}

func (a *Authority) sign(k crypto.PublicKey) {
	a.Given++
	from := time.Now().Add(-a.Old)
	x := &x509.Certificate{SerialNumber: big.NewInt(int64(1 + a.Given)), NotBefore: from, NotAfter: from.Add(a.Life), DNSNames: []string{a.host},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, x, a.Root, k, a.key)
	if err != nil {
		panic(err)
	}
	a.chain = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
