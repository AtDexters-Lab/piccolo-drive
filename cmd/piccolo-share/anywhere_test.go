package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/AtDexters-Lab/nexus-proxy/client"
	"github.com/google/go-tpm/legacy/tpm2"
	"github.com/google/go-tpm/legacy/tpm2/credactivation"

	app "github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
	"github.com/AtDexters-Lab/piccolo-drive/internal/standin"
)

// namek stands in for Namek and checks what the real one checks.
type namek struct {
	*httptest.Server
	secret string // shared with the relay, whose tokens it writes
	relays []string
	lookup []string           // tell who asks where they were seen
	a      *standin.Authority // who asks it for names

	mu      sync.Mutex
	numbers map[string]bool     // drawn and not used yet
	coming  map[string]newcomer // by the number they got
	disks   map[string]newcomer // registered, by Namek's number for them
	proofs  map[string]string   // what it says to the authority
	joined  int
	tokens  int
	down    bool
}

type newcomer struct {
	id     string // from the first key, so the same disk is the same again
	public []byte
	secret []byte
}

func newNamek(t *testing.T, relays ...string) *namek {
	n := &namek{secret: "only-for-this-test-and-long-enough", relays: relays, a: standin.NewAuthority(t), numbers: map[string]bool{}, coming: map[string]newcomer{}, disks: map[string]newcomer{}, proofs: map[string]string{}}
	n.Server = httptest.NewServer(n)
	t.Cleanup(n.Close)
	n.a.Look = func(name string) (says []string) {
		n.mu.Lock()
		defer n.mu.Unlock()
		if name == "_acme-challenge.localhost" {
			says = slices.Collect(maps.Values(n.proofs))
		}
		return says
	}
	return n
}

func (n *namek) forget() {
	n.mu.Lock()
	defer n.mu.Unlock()
	clear(n.disks)
}

func (n *namek) counts() (joined, tokens int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.joined, n.tokens
}

func (n *namek) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.down {
		http.Error(w, "down", http.StatusBadGateway)
		return
	}
	var in struct {
		AK     []byte `json:"ak_params"`
		EK     []byte `json:"ek_pub"`
		Nonce  string `json:"nonce"`
		Secret []byte `json:"secret"`
		Quote  string `json:"quote"`
		Stage  int    `json:"stage"`
		Theirs string `json:"session_nonce"`
		Digest string `json:"digest"`
		Host   string `json:"hostname"`
	}
	json.NewDecoder(r.Body).Decode(&in)
	number := make([]byte, 32)
	rand.Read(number)
	answer := func(x any) { json.NewEncoder(w).Encode(x) }
	switch r.URL.Path {
	case "/api/v1/devices/enroll":
		ek, err := x509.ParsePKIXPublicKey(in.EK)
		p, err2 := tpm2.DecodePublic(in.AK)
		if err != nil || err2 != nil {
			http.Error(w, "bad keys", http.StatusBadRequest)
			return
		}
		name, _ := p.Name()
		secret := make([]byte, 32)
		rand.Read(secret)
		box, seed, err := credactivation.Generate(name.Digest, ek, 16, secret)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		h := sha256.Sum256(in.EK)
		n.coming[hex.EncodeToString(number)] = newcomer{hex.EncodeToString(h[:8]), in.AK, secret}
		answer(map[string]any{"nonce": hex.EncodeToString(number),
			"enc_credential": append(append(binary.BigEndian.AppendUint16(nil, uint16(len(box))), box...), seed...)})
		return
	case "/api/v1/devices/enroll/attest":
		x, ok := n.coming[in.Nonce]
		delete(n.coming, in.Nonce)
		number, _ = hex.DecodeString(in.Nonce)
		if !ok || !bytes.Equal(x.secret, in.Secret) || !quoted(x.public, number, in.Quote) {
			http.Error(w, "not that device", http.StatusUnauthorized)
			return
		}
		n.disks[x.id] = x
		n.joined++
		answer(map[string]any{"device_id": x.id, "hostname": "localhost", "identity_class": "unverified", "nexus_endpoints": n.relays, "relay_services": map[string][]string{"stun": n.lookup}})
		return
	case "/api/v1/nonce":
		s := base64.RawURLEncoding.EncodeToString(number)
		n.numbers[s] = true
		answer(map[string]any{"nonce": s})
		return
	}
	id, s := r.Header.Get("X-Device-ID"), r.Header.Get("X-Nonce")
	x, ok := n.disks[id]
	drawn := n.numbers[s]
	delete(n.numbers, s)
	number, _ = base64.RawURLEncoding.DecodeString(s)
	if !drawn {
		http.Error(w, "invalid or expired nonce", http.StatusUnauthorized)
	} else if !ok || !quoted(x.public, number, r.Header.Get("X-TPM-Quote")) {
		http.Error(w, "device not found", http.StatusUnauthorized)
	} else if r.URL.Path == "/api/v1/devices/me" {
		answer(map[string]any{"device_id": id, "hostname": "localhost", "status": "active", "nexus_endpoints": n.relays, "relay_services": map[string][]string{"stun": n.lookup}})
	} else if r.URL.Path == "/api/v1/tokens/nexus" {
		p, err := client.NewHMACTokenProvider(client.AttestationOptions{HMACSecret: n.secret, HandshakeMaxAgeSeconds: 5, ReauthIntervalSeconds: 5, ReauthGraceSeconds: 5,
			MaintenanceGraceCapSeconds: 60, TokenTTL: time.Minute}, id, []string{"localhost"}, nil, nil, 1)
		if err != nil {
			panic(err)
		}
		tok, err := p.IssueToken(context.Background(), client.TokenRequest{Stage: []client.TokenStage{client.StageHandshake, client.StageAttest, client.StageReauth}[in.Stage], SessionNonce: in.Theirs})
		if err != nil {
			panic(err)
		}
		n.tokens++
		answer(map[string]any{"token": tok.Value})
	} else if at, ok := strings.CutPrefix(r.URL.Path, "/api/v1/acme/challenges"); ok && r.Method == http.MethodDelete {
		delete(n.proofs, strings.TrimPrefix(at, "/"))
	} else if ok && in.Host == "localhost" {
		n.proofs[s] = in.Digest
		answer(map[string]any{"id": s, "fqdn": "_acme-challenge." + in.Host})
	} else {
		http.NotFound(w, r)
	}
}

func quoted(public, number []byte, quote string) bool {
	b, err := base64.StdEncoding.DecodeString(quote)
	if err != nil || len(b) < 4 {
		return false
	}
	n := binary.BigEndian.Uint32(b)
	if int(n) > len(b)-4 {
		return false
	}
	said := b[4 : 4+n]
	sig, err := tpm2.DecodeSignature(bytes.NewBuffer(b[4+n:]))
	if err != nil || sig.RSA == nil {
		return false
	}
	p, _ := tpm2.DecodePublic(public)
	key, err := p.Key()
	if err != nil {
		return false
	}
	h := sha256.Sum256(said)
	if rsa.VerifyPKCS1v15(key.(*rsa.PublicKey), crypto.SHA256, h[:], sig.RSA.Signature) != nil {
		return false
	}
	a, err := tpm2.DecodeAttestationData(said)
	return err == nil && a.Type == tpm2.TagAttestQuote && bytes.Equal(a.ExtraData, number)
}

// relay is the server our relays run, built from this PC's copy of its source.
type relay struct {
	t             *testing.T
	program, conf string
	lines, visits int // the ports for disks and for people
	cert          string
	cmd           *exec.Cmd
	log           string
}

func newRelay(t *testing.T, secret string) *relay {
	dir := t.TempDir()
	r := &relay{t: t, program: filepath.Join(dir, "relay"), conf: filepath.Join(dir, "relay.yaml"), cert: filepath.Join(dir, "cert.pem"), log: filepath.Join(dir, "log")}
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module relay\n\ngo 1.25.0\n\nrequire github.com/AtDexters-Lab/nexus-proxy v0.3.15\n"), 0o600)
	c := exec.Command("go", "build", "-o", r.program, "github.com/AtDexters-Lab/nexus-proxy/cmd/nexus-proxy-server")
	c.Dir, c.Env = dir, append(os.Environ(), "GOFLAGS=-mod=mod", "GOPROXY=off", "GOSUMDB=off")
	if out, err := c.CombinedOutput(); err != nil {
		t.Skipf("the relay cannot be built here: %v: %s", err, out)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	x := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "relay"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, x, x, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := x509.MarshalPKCS8PrivateKey(key)
	os.WriteFile(r.cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(r.cert+".key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k}), 0o600)
	var ls []net.Listener
	for _, p := range []*int{&r.lines, &r.visits} {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		*p = l.Addr().(*net.TCPAddr).Port
		ls = append(ls, l)
	}
	for _, l := range ls {
		l.Close()
	}
	os.WriteFile(r.conf, fmt.Appendf(nil, "backendListenAddress: \"127.0.0.1:%d\"\nrelayPorts: [%d]\nidleTimeoutSeconds: 60\nbackendsJWTSecret: %q\nhubTlsCertFile: %q\nhubTlsKeyFile: %q\n",
		r.lines, r.visits, secret, r.cert, r.cert+".key"), 0o600)
	r.start()
	t.Cleanup(func() {
		r.stop()
		if t.Failed() {
			b, _ := os.ReadFile(r.log)
			t.Logf("the relay says:\n%s", b[max(0, len(b)-4000):])
		}
	})
	return r
}

func (r *relay) start() {
	f, err := os.OpenFile(r.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	r.cmd = exec.Command(r.program, "-config", r.conf)
	r.cmd.Stdout, r.cmd.Stderr = f, f
	r.cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := r.cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
}

func (r *relay) stop() {
	r.cmd.Process.Kill()
	r.cmd.Wait()
}

func (r *relay) at() string { return fmt.Sprintf("wss://127.0.0.1:%d/connect", r.lines) }

// far is a box somewhere, with nothing on it but the program.
type far struct {
	t    *testing.T
	cmd  *exec.Cmd
	link string // the file
	says bytes.Buffer
}

func (r *relay) box(program, dir string, n *namek) *far {
	b := &far{t: r.t, link: filepath.Join(r.t.TempDir(), "link")}
	b.cmd = exec.Command(program, "-dir", dir, "-listen", "127.0.0.1:0", "-link", b.link, "-anywhere", "-namek", n.URL, "-authority", n.a.URL)
	b.cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+r.cert)
	b.cmd.Stdout, b.cmd.Stderr = &b.says, &b.says
	b.cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := b.cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(b.stop)
	return b
}

func (b *far) stop() {
	if b.cmd.ProcessState == nil {
		b.cmd.Process.Signal(os.Interrupt)
		b.cmd.Wait()
		if b.t.Failed() {
			b.t.Logf("the box says:\n%s", b.says.String())
		}
	}
}

// public waits for the link that works from anywhere.
func (b *far) public() string {
	b.t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if x, _ := os.ReadFile(b.link); strings.HasPrefix(string(x), "https://localhost/d/") {
			return strings.TrimSpace(string(x))
		}
	}
	b.t.Fatal("the disk gets no name")
	return ""
}

// near waits for the first link, which works in the disk's own network, and
// opens it.
func (b *far) near(who string) *app.Remote {
	b.t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if l, _ := os.ReadFile(b.link); len(l) > 0 {
			u, err := url.Parse(strings.TrimSpace(string(l)))
			if err != nil {
				b.t.Fatal(err)
			}
			u.Host = net.JoinHostPort("127.0.0.1", u.Port())
			x, err := app.Dial(u.String(), who, who+"-pc")
			if err != nil {
				b.t.Fatal(err)
			}
			return x
		}
	}
	b.t.Fatal("there is no link")
	return nil
}

// visit opens a link as the app does, from the relay's side.
func (r *relay) visit(l, who string) *app.Remote {
	r.t.Helper()
	x, err := app.Dial(strings.Replace(l, "https://localhost/", fmt.Sprintf("https://localhost:%d/", r.visits), 1), who, who+"-pc")
	if err != nil {
		r.t.Fatal(err)
	}
	for end := time.Now().Add(40 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if _, err = x.Hello(r.t.Context()); err == nil {
			return x
		} else if time.Now().After(end) {
			r.t.Fatalf("no answer through the relay: %v", err)
		}
	}
}

// browser is what somebody without our app has. It knows the authority and
// nothing about the disk.
func (r *relay) browser(n *namek) func(path string) (*http.Response, error) {
	c := r.outside(n)
	return func(path string) (*http.Response, error) {
		return c.Get(fmt.Sprintf("https://localhost:%d%s", r.visits, path))
	}
}

func (r *relay) outside(n *namek) *http.Client {
	known := x509.NewCertPool()
	known.AddCert(n.a.Root)
	x := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: known}, ForceAttemptHTTP2: true}
	r.t.Cleanup(x.CloseIdleConnections)
	return &http.Client{Transport: x, Timeout: 20 * time.Second}
}

// trusted waits until the disk has its certificate.
func (r *relay) trusted(n *namek) func(path string) (*http.Response, error) {
	r.t.Helper()
	open := r.browser(n)
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		x, err := open("/")
		if err == nil {
			x.Body.Close()
			if x.ProtoMajor != 2 {
				r.t.Fatalf("it speaks %s", x.Proto)
			}
			return open
		}
		if time.Now().After(end) {
			r.t.Fatalf("browsers do not trust the disk: %v", err)
		}
	}
}

func build(t *testing.T) string {
	program := filepath.Join(t.TempDir(), "piccolo-share")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", program, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return program
}

// newFolder is a disk that has just been set up.
func newFolder(t *testing.T, program string) string {
	dir := filepath.Join(t.TempDir(), "disk")
	os.MkdirAll(filepath.Join(dir, "Footage"), 0o755)
	os.WriteFile(filepath.Join(dir, "Footage/notes.txt"), []byte("the owner's notes"), 0o644)
	if out, err := exec.Command(program, "-dir", dir, "-new", "-name", "Raj's disk").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return dir
}

// The whole way: a disk registers, gets its name, is opened through a relay,
// and goes on in another box as if nothing had happened.
func TestAnywhere(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about half a minute")
	}
	program := build(t)
	dir := newFolder(t, program)
	n := newNamek(t)
	r := newRelay(t, n.secret)
	n.relays = []string{r.at()}

	b := r.box(program, dir, n)
	l := b.public()
	raj := r.visit(l, "raj")
	h, err := raj.Hello(t.Context())
	if err != nil || h.Disk != "Raj's disk" {
		t.Fatalf("%+v %v", h, err)
	}
	read := func(who *app.Remote, p string, from, to int64) []byte {
		t.Helper()
		f, _, err := who.Read(t.Context(), p, "", from, to, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		x, err := io.ReadAll(f)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	if x := read(raj, "/Footage/notes.txt", 0, 17); string(x) != "the owner's notes" {
		t.Fatalf("%q", x)
	}
	r.trusted(n)
	// A big file there and back, in parts, some at the same time.
	film := make([]byte, 24<<20)
	rand.Read(film)
	send := func(who *app.Remote, id, p string, b []byte) {
		t.Helper()
		size := int64(len(b))
		if _, err := who.New(t.Context(), id, p, size, 1, false, "", ""); err != nil {
			t.Fatal(err)
		}
		for at := int64(0); at < size; at += 1 << 20 {
			part := min(size-at, 1<<20)
			if _, err := who.Send(t.Context(), id, 0, at, size, false, io.NewSectionReader(bytes.NewReader(b), at, part)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := who.Done(t.Context(), id, 0, p, size, 1, size, 0, ""); err != nil {
			t.Fatal(err)
		}
	}
	send(raj, "aaaaaaaaaaaaaaaaaaaa", "/film.mov", film)
	at := time.Now()
	var wg sync.WaitGroup
	got := make([]byte, len(film))
	for i := range 6 {
		wg.Go(func() {
			from := int64(i) * 4 << 20
			copy(got[from:], read(raj, "/film.mov", from, from+4<<20))
		})
	}
	wg.Wait()
	if !bytes.Equal(got, film) {
		t.Fatal("the film is another one")
	}
	t.Logf("24 MB through the relay in %v", time.Since(at))
	time.Sleep(12 * time.Second) // the relay asks for a new token every five seconds
	if _, tokens := n.counts(); tokens < 4 {
		t.Fatalf("%d tokens", tokens)
	}
	if _, err := raj.Stat(t.Context(), "/film.mov"); err != nil {
		t.Fatal(err)
	}

	// The same disk in another box.
	b.stop()
	moved := dir + " in another box"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	b = r.box(program, moved, n)
	if x := b.public(); x != l {
		t.Fatalf("another link: %s, it was %s", x, l)
	}
	if h, err := r.visit(l, "raj").Hello(t.Context()); err != nil || h.Disk != "Raj's disk" {
		t.Fatalf("%+v %v", h, err)
	}
	if _, err := raj.Stat(t.Context(), "/film.mov"); err != nil {
		t.Fatal(err)
	}
	if joined, _ := n.counts(); joined != 1 {
		t.Fatalf("it registered %d times", joined)
	}
	r.trusted(n)
	if x := n.a.Count(); x != 1 {
		t.Fatalf("it got %d certificates", x)
	}

	// Namek has lost its records, and the relay starts again.
	n.forget()
	r.stop()
	r.start()
	if _, err := r.visit(l, "raj").Stat(t.Context(), "/film.mov"); err != nil {
		t.Fatal(err)
	}
	if joined, _ := n.counts(); joined != 2 {
		t.Fatalf("it registered %d times", joined)
	}
	if x := b.public(); x != l {
		t.Fatal("the link is another one now")
	}

	// Setting it up again gives it a new name, not new keys.
	b.stop()
	if out, err := exec.Command(program, "-dir", moved, "-new", "-name", "Raj").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	b = r.box(program, moved, n)
	if x := b.public(); x != l {
		t.Fatal("the link is another one now")
	}
	if h, err := r.visit(l, "raj").Hello(t.Context()); err != nil || h.Disk != "Raj" {
		t.Fatalf("%+v %v", h, err)
	}
}

// Without the disk there is nothing to share, and the empty folder in its place
// must not turn into a new one.
func TestNoKeysNoDisk(t *testing.T) {
	program, dir := build(t), t.TempDir()
	out, err := exec.Command(program, "-dir", dir, "-listen", "127.0.0.1:0", "-anywhere", "-namek", "http://127.0.0.1:1").CombinedOutput()
	x, ok := err.(*exec.ExitError)
	if !ok || x.ExitCode() != exitNoKeys || !strings.Contains(string(out), "Is it mounted?") {
		t.Fatalf("it says %q (%v)", out, err)
	}
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		t.Fatalf("it has put %v there", left)
	}
}

// With new keys nobody's link would work any more. So a disk only gets them
// when somebody says so, also when the file with the old ones is unusable.
func TestUnusableKeys(t *testing.T) {
	program := build(t)
	dir := newFolder(t, program)
	keys := filepath.Join(dir, ".piccolo/keys.json")
	for _, bad := range []string{"", "{", "{}", `{"token":"abc"}`} {
		os.WriteFile(keys, []byte(bad), 0o600)
		out, err := exec.Command(program, "-dir", dir, "-listen", "127.0.0.1:0").CombinedOutput()
		x, ok := err.(*exec.ExitError)
		if !ok || x.ExitCode() != exitNoKeys || !strings.Contains(string(out), "something else in it") {
			t.Fatalf("%q: it says %q (%v)", bad, out, err)
		}
		if now, _ := os.ReadFile(keys); string(now) != bad {
			t.Fatalf("%q has become %q", bad, now)
		}
	}
	if out, err := exec.Command(program, "-dir", dir, "-new", "-name", "Raj").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if old, _ := os.ReadFile(keys + ".damaged"); string(old) != `{"token":"abc"}` {
		t.Fatalf("the old file is %q", old)
	}
	if k, err := load(dir, "", false); err != nil || k.Name != "Raj" || len(k.Token) < 16 {
		t.Fatalf("%q %d %v", k.Name, len(k.Token), err)
	}
}

// While Namek is away the disk works in its own network, and it registers as
// soon as Namek is back.
func TestNamekIsAway(t *testing.T) {
	program := build(t)
	dir := newFolder(t, program)
	n := newNamek(t)
	r := newRelay(t, n.secret)
	n.relays, n.down = []string{r.at()}, true
	b := r.box(program, dir, n)
	x := b.near("raj")
	if _, err := x.Hello(t.Context()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	n.mu.Lock()
	n.down = false
	n.mu.Unlock()
	r.visit(b.public(), "raj")
	// The one from the start still works.
	if _, err := x.Hello(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Nobody who has the link gets at the keys, by whatever name.
func TestKeysStayOnTheDisk(t *testing.T) {
	program := build(t)
	dir := newFolder(t, program)
	for from, to := range map[string]string{"look.txt": ".piccolo/keys.json", "all": ".piccolo", "Footage/up": "../.piccolo", "Footage/again": "../all", "Footage/look": "../look.txt"} {
		if err := os.Symlink(to, filepath.Join(dir, from)); err != nil {
			t.Fatal(err)
		}
	}
	b := &far{t: t, link: filepath.Join(t.TempDir(), "link")}
	b.cmd = exec.Command(program, "-dir", dir, "-listen", "127.0.0.1:0", "-link", b.link)
	b.cmd.Stderr = &b.says
	if err := b.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer b.stop()
	raj := b.near("raj")
	keys := filepath.Join(dir, ".piccolo/keys.json")
	was, err := os.ReadFile(keys)
	if err != nil || len(was) == 0 {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(keys); fi.Mode().Perm() != 0o600 {
		t.Fatalf("others on the box can read them: %v", fi.Mode())
	}
	if err := os.Link(keys, filepath.Join(dir, "Footage/hard link")); err != nil {
		t.Fatal(err)
	}
	ways := []string{"/.piccolo/keys.json", "/.PICCOLO/KEYS.JSON", "/.piccolo./keys.json", "/.piccolo /keys.json", "/./.piccolo/./keys.json", "/Footage/../.piccolo/keys.json", "//.piccolo//keys.json",
		"/look.txt", "/all/keys.json", "/Footage/up/keys.json", "/Footage/again/keys.json", "/Footage/look", "/Footage/hard link"}
	for i, p := range ways {
		if f, _, err := raj.Read(t.Context(), p, "", 0, 100, 0); err == nil {
			x, _ := io.ReadAll(f)
			f.Close()
			t.Errorf("%s could be read: %q", p, x)
		}
		if e, err := raj.Stat(t.Context(), p); err == nil {
			t.Errorf("%s is shown: %+v", p, e)
		}
		id := fmt.Sprintf("bbbbbbbbbbbbbbbbbbb%c", 'a'+i)
		if _, err := raj.New(t.Context(), id, p, 1, 1, true, wire.Mine(id), ""); err == nil {
			raj.Send(t.Context(), id, 0, 0, 1, false, io.NewSectionReader(strings.NewReader("x"), 0, 1))
			raj.Done(t.Context(), id, 0, p, 1, 1, 1, 0, "")
			t.Errorf("%s could be written", p)
		}
		if _, err := raj.Move(t.Context(), app.Moving{From: p, To: "/mine.txt"}); err == nil {
			t.Errorf("%s could be moved", p)
		}
	}
	for _, p := range []string{"/.piccolo", "/all", "/Footage/up", "/Footage/again"} {
		if x, err := raj.Dir(t.Context(), p, false); err == nil {
			t.Errorf("%s could be listed: %+v", p, x)
		}
	}
	if now, _ := os.ReadFile(keys); !bytes.Equal(now, was) {
		t.Error("the keys have changed")
	}
	if x, err := raj.Dir(t.Context(), "/", false); err != nil || !slices.ContainsFunc(x[0].Entries, func(e wire.Entry) bool { return e.Name == "Footage" }) {
		t.Fatalf("%+v %v", x, err)
	}
}
