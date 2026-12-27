package remote

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/internal/standin"
)

// names is a Namek that says what it is told to, for as long as it is told to.
type names struct {
	sync.Mutex
	says map[string]string // by the number of the request
	n    int
}

func (n *names) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.Lock()
	defer n.Unlock()
	switch {
	case r.URL.Path == "/api/v1/nonce":
		w.Write([]byte(`{"nonce":"bm9uY2U"}`))
	case r.Method == http.MethodPost:
		var in struct{ Digest, Hostname string }
		json.NewDecoder(r.Body).Decode(&in)
		n.n++
		id := string(rune('a' + n.n))
		n.says[id] = in.Digest
		json.NewEncoder(w).Encode(map[string]string{"id": id, "fqdn": "_acme-challenge." + in.Hostname})
	case r.Method == http.MethodDelete:
		delete(n.says, r.URL.Path[len(r.URL.Path)-1:])
	}
}

func (n *names) look(string) (all []string) {
	n.Lock()
	defer n.Unlock()
	for _, x := range n.says {
		all = append(all, x)
	}
	return all
}

// settled waits until nothing is on its way.
func settled(c *Cert) {
	time.Sleep(20 * time.Millisecond) // it may only just begin
	c.mu.Lock()
	c.mu.Unlock()
}

func TestCert(t *testing.T) {
	const host = "disk.example"
	a := standin.NewAuthority(t)
	n := &names{says: map[string]string{}}
	a.Look = n.look
	at := httptest.NewServer(n)
	defer at.Close()
	keys, err := newKeys()
	if err != nil {
		t.Fatal(err)
	}
	keys.Device = "7"
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	var kept []byte
	keep := func(b []byte) error { kept = b; return nil }
	c := NewCert(a.URL, key, nil, keep)
	r, err := New(at.URL, keys, c, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	look := func(c *Cert, host string, given int) {
		t.Helper()
		c.look(t.Context(), r.nc, host)
		settled(c)
		if got := a.Count(); got != given {
			t.Fatalf("%d certificates given, want %d", got, given)
		}
	}

	// While the authority is away there is none, and it is not asked again at once.
	a.Set(func() { a.Shut = true })
	look(c, host, 0)
	a.Set(func() { a.Shut = false })
	look(c, host, 0)
	if c.For(host) != nil || c.wait != 5*time.Minute || time.Until(c.next) < 4*time.Minute {
		t.Fatalf("wait %v, next %v", c.wait, c.next)
	}
	c.next = time.Time{}

	look(c, host, 1)
	x := c.For(host)
	if x == nil || c.For("other.example") != nil || c.For("") != nil || c.For("192.168.1.50") != nil {
		t.Fatalf("%v", x)
	}
	if err := x.Leaf.CheckSignatureFrom(a.Root); err != nil {
		t.Fatal(err)
	}
	if left := n.look(""); len(left) != 0 {
		t.Fatalf("Namek still says %v", left)
	}
	look(c, host, 1) // there is one

	// After a restart it is the same one, but only for the same key and from the
	// same authority, and never from a file with something else in it.
	if again := NewCert(a.URL, key, kept, keep); again.For(host) == nil {
		t.Fatal("it is lost after a restart")
	}
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	for _, bad := range []*Cert{NewCert(a.URL, other, kept, keep), NewCert("https://staging.example", key, kept, keep), NewCert(a.URL, key, kept[:len(kept)/2], keep), NewCert(a.URL, key, []byte(`{"from":"`+a.URL+`"}`), keep)} {
		if bad.For(host) != nil {
			t.Fatal("it shows a certificate that is not its own")
		}
	}

	// With a new name there is a new one, and one that is old is replaced in time.
	a.Set(func() { a.Old, a.Life = 59*24*time.Hour, 90*24*time.Hour })
	look(c, "new.example", 2)
	if c.For("new.example") == nil || c.For(host) != nil {
		t.Fatal("not the new name")
	}
	look(c, "new.example", 2) // a day too early
	a.Set(func() { a.Old = 61 * 24 * time.Hour })
	look(c, host, 3)
	a.Set(func() { a.Old = time.Hour })
	old := c.For(host)
	a.Set(func() { a.Shut = true })
	look(c, host, 3)
	if c.For(host) != old {
		t.Fatal("the old one is still good")
	}
	a.Set(func() { a.Shut = false })
	c.next = time.Time{}
	c.save = func([]byte) error { return errors.New("the disk is full") }
	look(c, host, 4)
	if c.For(host) == old || due(c.For(host).Leaf) {
		t.Fatal("it is not renewed")
	}
}
