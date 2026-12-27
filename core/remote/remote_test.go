package remote

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

const nobody = "wss://127.0.0.1:1/connect" // a relay where nobody is

// says is what Namek answers about a disk it knows.
type says struct {
	Nonce  string   `json:"nonce"`
	Device string   `json:"device_id"`
	Host   string   `json:"hostname"`
	Status string   `json:"status"`
	Relays []string `json:"nexus_endpoints"`
}

// known is a disk that Namek knows as "7".
func known(t *testing.T, n *says, d Disk, save func(Disk) error, named func(string)) *Remote {
	x := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(n) }))
	t.Cleanup(x.Close)
	n.Nonce, n.Device, n.Status = "bm9uY2U", "7", "active"
	keys, err := newKeys()
	if err != nil {
		t.Fatal(err)
	}
	d.Opens, d.Signs, d.Device = keys.Opens, keys.Signs, "7"
	c := NewCert("", nil, nil, nil)
	c.next = time.Now().Add(time.Hour) // another test
	r, err := New(x.URL, d, c, save, named)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// The lines to the relays are for one name. With a new name there are new ones,
// and with the old name the ones that are open stay.
func TestNewName(t *testing.T) {
	var kept Disk
	var names []string
	n := &says{Host: "old.example", Relays: []string{nobody}}
	r := known(t, n, Disk{Host: "old.example", Relays: []string{nobody}}, func(d Disk) error { kept = d; return nil }, func(host string) { names = append(names, host) })
	stopped := 0
	r.lines[nobody] = func() { stopped++ }
	if err := r.refresh(t.Context()); err != nil || stopped != 0 || len(names) != 0 {
		t.Fatalf("%v, %d lines stopped, told %v", err, stopped, names)
	}
	n.Host = "new.example"
	if err := r.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if stopped != 1 || r.lines[nobody] == nil || kept.Host != n.Host || !slices.Equal(names, []string{n.Host}) {
		t.Fatalf("%d lines stopped, a new one: %v, kept %q, told %v", stopped, r.lines[nobody] != nil, kept.Host, names)
	}
}

// Namek has no relay for a new disk yet, so it is asked again soon. And a disk
// that is full keeps nobody out: the name is used although it cannot be saved.
func TestGoesOn(t *testing.T) {
	var names []string
	n := &says{Host: "a.example"}
	r := known(t, n, Disk{}, func(Disk) error { return errors.New("the disk is full") }, func(host string) { names = append(names, host) })
	if err := r.refresh(t.Context()); err == nil || len(r.lines) != 0 {
		t.Fatalf("%v, %d lines", err, len(r.lines))
	}
	n.Relays = []string{nobody}
	if err := r.refresh(t.Context()); err != nil || r.lines[nobody] == nil || !slices.Equal(names, []string{n.Host}) {
		t.Fatalf("%v, %d lines, told %v", err, len(r.lines), names)
	}
	// Later Namek has none again: better the ones from before than none.
	n.Relays = nil
	if err := r.refresh(t.Context()); err != nil || r.lines[nobody] == nil {
		t.Fatalf("%v, %d lines", err, len(r.lines))
	}
}
