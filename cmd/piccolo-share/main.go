// piccolo-share shows a disk or folder to everybody who has its link.
// It is meant to run on the box, next to the disk.
package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/direct"
	"github.com/AtDexters-Lab/piccolo-drive/core/remote"
	"github.com/AtDexters-Lab/piccolo-drive/core/share"
)

// saved is what makes a disk itself: its link, its name and its keys. It is on
// the disk, so the box has nothing of its own. Any box can share the disk, and
// a box can go to somebody else at any moment.
type saved struct {
	Disk   string       `json:"disk,omitempty"` // the one the link is for
	Name   string       `json:"name,omitempty"` // what people see
	Token  string       `json:"token"`
	Cert   []byte       `json:"cert"`
	Key    []byte       `json:"key"`
	Remote *remote.Disk `json:"remote,omitempty"` // for the internet
}

var (
	errNoKeys = errors.New("there are no keys on the disk. Is it mounted? If it is a new one, use -new.")
	errKeys   = errors.New("the file with the disk's keys has something else in it, and with new keys nobody's link would work any more. If there is no way to repair it, use -new.")
)

const exitNoKeys = 78 // starting again does not help

func main() {
	dir := flag.String("dir", "", "the disk or folder to share")
	name := flag.String("name", "", "what people see (default: what it was before)")
	setUp := flag.Bool("new", false, "give a new disk its keys and its name, and stop")
	anywhere := flag.Bool("anywhere", false, "make the disk reachable from anywhere, through our relays")
	namek := flag.String("namek", remote.Namek, "where the disk registers for that")
	authority := flag.String("authority", remote.Authority, "where it gets the certificate that browsers want to see")
	listen := flag.String("listen", ":7443", "address to listen on")
	host := flag.String("host", "", "host and port to print in the link (default: this machine's address)")
	link := flag.String("link", "", "file for the link (default: it is printed)")
	state := flag.String("state", "", "file that keeps the link and the keys (default: on the disk)")
	app := flag.String("app", "", "where our app for Windows can be had, so the page offers it")
	first := flag.String("first", "", "a file on the disk that somebody new sees first, such as Films/Hello.mp4")
	visitors := flag.Bool("visitors", false, "write the names and addresses of visitors into the log")
	readOnly := flag.Bool("readonly", false, "with this link people can open everything and change nothing")
	public := flag.Bool("public", false, "everybody can have this link, for instance from a website: like -readonly, and all visitors together get only a part of the line")
	behind := flag.String("behind", "", "with -public: the cpu.stat of a program that goes first")
	plain := flag.Bool("plain", false, "no encryption, only for measuring")
	flag.Parse()
	log.SetFlags(log.Ltime)
	log.SetOutput(quieter{os.Stderr})
	if *dir == "" {
		log.Fatal("which disk? use -dir")
	}
	k, err := load(*dir, *state, *setUp)
	if err == errNoKeys || err == errKeys {
		log.Printf("%s: %v", where(*dir, *state), err)
		os.Exit(exitNoKeys)
	} else if err != nil {
		log.Fatal(err)
	}
	if k.Disk != "" && share.DiskID(*dir) != k.Disk {
		// Everything would go into the empty folder below it, and seem safe.
		log.Fatalf("the disk of this link is not at %s. Is it mounted? For another disk use another -state file.", *dir)
	}
	if *name == "" {
		*name = cmp.Or(k.Name, "Shared disk")
	}
	if *setUp {
		k.Name = *name
		if err := k.save(*dir, *state); err != nil {
			log.Fatal(err)
		}
		return
	}
	s, err := share.Open(*dir, *name, k.Token)
	if err != nil {
		log.Fatal(err)
	}
	s.App, s.First, s.Visitors, s.ReadOnly = *app, *first, *visitors, *readOnly || *public
	if *public {
		s.Public = share.NewPublic()
	}
	if id := share.DiskID(*dir); k.Disk != id || k.Name != *name {
		k.Disk, k.Name = id, *name
		if err := k.save(*dir, *state); err != nil {
			log.Fatal(err)
		}
	}
	network := "tcp"
	if h, _, _ := net.SplitHostPort(*listen); net.ParseIP(h).To4() != nil {
		network = "tcp4" // or 0.0.0.0 would mean IPv6 too
	}
	l, err := net.Listen(network, *listen)
	if err != nil {
		log.Fatal(err)
	}
	if *host == "" {
		_, port, _ := net.SplitHostPort(l.Addr().String())
		*host = net.JoinHostPort(address(), port)
	}
	var t *tls.Config
	var cert *remote.Cert
	form := "http://%s/d/" + k.Token + "\n"
	if !*plain {
		key, print, err := k.key()
		if err != nil {
			log.Fatal(err)
		}
		// It can be had again at any time, so it is not in the file with the keys.
		file := filepath.Join(filepath.Dir(where(*dir, *state)), "certificate.json")
		was, _ := os.ReadFile(file)
		cert = remote.NewCert(*authority, key, was, func(b []byte) error { return writeWhole(file, b) })
		own := &tls.Certificate{Certificate: [][]byte{k.Cert}, PrivateKey: key}
		t = &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"},
			GetCertificate: func(q *tls.ClientHelloInfo) (*tls.Certificate, error) {
				return cmp.Or(cert.For(q.ServerName), own), nil
			}}
		form = "https://%s/d/" + k.Token + "#" + print + "\n"
		s.Key = print
	}
	tell := func(host string) {
		if *link == "" {
			fmt.Printf(form, host)
		} else if err := writeWhole(*link, fmt.Appendf(nil, form, host)); err != nil {
			log.Print(err)
		}
	}
	tell(*host)
	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	log.Printf("sharing %s as %q", *dir, *name)
	if *public && *behind != "" {
		if err := s.Public.Behind(stop, *behind); err != nil {
			log.Fatal(err)
		}
	}
	var doors sync.WaitGroup
	// Each door has its own places, so a crowd at one does not keep people out
	// at the other.
	serve := func(l net.Listener) {
		if err := s.Serve(stop, l, t); err != nil {
			log.Print(err)
		}
		cancel()
	}
	if *anywhere && !*plain {
		var out atomic.Pointer[remote.Remote]
		if s.Direct, err = direct.New(s.Straight(), func() []string {
			if r := out.Load(); r != nil {
				return r.Lookup()
			}
			return nil
		}); err != nil {
			log.Fatal(err)
		}
		if *public {
			s.Direct.Strangers()
		}
		doors.Go(func() { s.Direct.Run(stop) })
		doors.Go(func() {
			for wait := 5 * time.Second; ; wait = min(2*wait, 5*time.Minute) {
				var d remote.Disk
				if k.Remote != nil {
					d = *k.Remote
				} else {
					log.Print("the disk gets its keys for the internet, this takes a moment")
				}
				r, err := remote.New(*namek, d, cert, func(d remote.Disk) error {
					next := k
					next.Remote = &d
					if err := next.save(*dir, *state); err != nil {
						return err
					}
					k = next
					return nil
				}, func(host string) {
					log.Printf("reachable as %s", host)
					tell(host)
				})
				if err == nil {
					out.Store(r)
					go r.Run(stop)
					serve(r)
					return
				}
				log.Printf("the disk is reachable from this network only: %v (again in %v)", err, wait)
				select {
				case <-stop.Done():
					return
				case <-time.After(wait):
				}
			}
		})
	}
	doors.Go(func() { serve(l) })
	doors.Wait()
	if err := s.Close(); err != nil {
		log.Print(err)
	}
}

// quieter leaves out what the relays' client says about every visitor.
type quieter struct{ to io.Writer }

func (q quieter) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("DEBUG: ")) || bytes.Contains(b, []byte("INFO: ")) {
		return len(b), nil
	}
	return q.to.Write(b)
}

// where says which file keeps the link and the keys.
func where(dir, state string) string {
	if state != "" {
		return state
	}
	return filepath.Join(dir, share.Keys)
}

func load(dir, state string, fresh bool) (saved, error) {
	var k saved
	file := where(dir, state)
	b, err := os.ReadFile(file)
	if err == nil {
		if err = json.Unmarshal(b, &k); err == nil && k.Token != "" && len(k.Cert) > 0 && len(k.Key) > 0 {
			return k, nil
		}
		// Somebody has changed it. A power cut cannot do that.
		if !fresh {
			return k, errKeys
		}
		log.Printf("there is a new link now. The old file is beside %s.", file)
		if err := os.Rename(file, file+".damaged"); err != nil {
			return k, err
		}
		k = saved{}
	} else if !os.IsNotExist(err) {
		return k, err
	} else if state == "" && !fresh {
		return k, errNoKeys
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return k, err
	}
	t := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: time.Now().AddDate(-1, 0, 0), NotAfter: time.Now().AddDate(20, 0, 0),
		DNSNames: []string{"piccolo-box"}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if k.Cert, err = x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key); err != nil {
		return k, err
	}
	if k.Key, err = x509.MarshalPKCS8PrivateKey(key); err != nil {
		return k, err
	}
	k.Token = share.NewID(16)
	return k, k.save(dir, state)
}

// key returns the disk's key, and how links name it.
func (k saved) key() (key *ecdsa.PrivateKey, print string, err error) {
	x, err := x509.ParsePKCS8PrivateKey(k.Key)
	if err != nil {
		return nil, "", err
	}
	key, ok := x.(*ecdsa.PrivateKey)
	if !ok {
		return nil, "", errKeys
	}
	b, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, "", err
	}
	h := sha256.Sum256(b)
	return key, base64.RawURLEncoding.EncodeToString(h[:]), nil
}

func (k saved) save(dir, state string) error {
	b, err := json.Marshal(k)
	if err != nil {
		return err
	}
	if state == "" {
		if err := os.MkdirAll(filepath.Dir(where(dir, state)), 0o700); err != nil {
			return err
		}
	}
	return writeWhole(where(dir, state), b)
}

// writeWhole writes a file so that after a power cut there is either all of it
// or nothing.
func writeWhole(file string, b []byte) error {
	f, err := os.OpenFile(file+".new", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err := os.Rename(file+".new", file); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(file)); err == nil {
		d.Sync() // the name too
		d.Close()
	}
	return nil
}

// address finds the address other machines on this network can reach us at.
func address() string {
	c, err := net.Dial("udp", "192.0.2.1:9") // sends nothing
	if err != nil {
		return "127.0.0.1"
	}
	defer c.Close()
	h, _, _ := net.SplitHostPort(c.LocalAddr().String())
	return h
}
