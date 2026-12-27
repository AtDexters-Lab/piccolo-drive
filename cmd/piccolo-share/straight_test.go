package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/pion/webrtc/v4"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// lookup stands in for the part of our relays that tells who asks where it
// sees them.
func lookup(t *testing.T) string {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	go func() {
		b := make([]byte, 1500)
		for {
			n, from, err := c.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			q := &stun.Message{Raw: append([]byte(nil), b[:n]...)}
			if q.Decode() != nil || q.Type != stun.BindingRequest {
				continue
			}
			at := netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
			a, err := stun.Build(q, stun.BindingSuccess, &stun.XORMappedAddress{IP: at.Addr().AsSlice(), Port: int(at.Port())}, stun.Fingerprint)
			if err == nil {
				c.WriteToUDPAddrPort(a.Raw, from)
			}
		}
	}()
	return c.LocalAddr().String()
}

// Somebody opens the link in a browser. The relay brings them the page and
// what is needed to find the box, and everything else comes straight from it.
func TestStraight(t *testing.T) {
	program := build(t)
	dir := newFolder(t, program)
	film := bytes.Repeat([]byte("a film that is long enough to notice. "), 100000)
	os.WriteFile(filepath.Join(dir, "Footage/film.mov"), film, 0o644)
	n := newNamek(t)
	n.lookup = []string{lookup(t)}
	r := newRelay(t, n.secret)
	n.relays = []string{r.at()}
	b := r.box(program, dir, n)
	link, err := url.Parse(b.public())
	if err != nil {
		t.Fatal(err)
	}
	r.trusted(n)
	c := r.outside(n)
	at := fmt.Sprintf("https://localhost:%d%s", r.visits, link.Path)
	resp, err := c.Get(at)
	if err != nil {
		t.Fatal(err)
	}
	page, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || !strings.Contains(string(page), `"lookup":["`+n.lookup[0]+`"]`) {
		t.Fatalf("%v %d: the page does not know who to ask: %.3000s", err, resp.StatusCode, page)
	}

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{ICEServers: []webrtc.ICEServer{{URLs: []string{"stun:" + n.lookup[0]}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	yes, zero := true, uint16(0)
	ch, err := pc.CreateDataChannel("piccolo", &webrtc.DataChannelInit{Negotiated: &yes, ID: &zero})
	if err != nil {
		t.Fatal(err)
	}
	open, said := make(chan struct{}), make(chan webrtc.DataChannelMessage, 1000)
	ch.OnOpen(func() { close(open) })
	ch.OnMessage(func(m webrtc.DataChannelMessage) { said <- m })
	o, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	all := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(o); err != nil {
		t.Fatal(err)
	}
	<-all
	var x wire.Straight
	for i, end := 'a', time.Now().Add(10*time.Second); ; i++ {
		q, _ := http.NewRequest("PUT", at+"/v1/direct/"+strings.Repeat(string(i), 24), strings.NewReader(pc.LocalDescription().SDP))
		q.Header.Set(wire.HeaderDevice, "mia-phone")
		if resp, err = c.Do(q); err != nil {
			t.Fatal(err)
		}
		err = json.NewDecoder(resp.Body).Decode(&x)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%d %v", resp.StatusCode, err)
		}
		if strings.Contains(x.Answer, "a=candidate") {
			break
		} else if time.Now().After(end) {
			t.Fatalf("the box does not say where it is:\n%s", x.Answer)
		}
		time.Sleep(500 * time.Millisecond) // it has just started and is still asking
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: x.Answer}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-open:
	case <-time.After(10 * time.Second):
		t.Fatalf("no way was found with\n%s", x.Answer)
	}

	// From here on nobody needs the relay.
	r.stop()
	if err := ch.SendText(`{"i":1,"m":"GET","p":"f/Footage/film.mov","h":{"range":"bytes=100-3000099"}}`); err != nil {
		t.Fatal(err)
	}
	var got []byte
	status := 0
	for end := time.After(20 * time.Second); ; {
		select {
		case m := <-said:
			if m.IsString {
				var a struct {
					Status int `json:"s"`
				}
				json.Unmarshal(m.Data, &a)
				status = a.Status
				continue
			}
			i := binary.BigEndian.Uint32(m.Data)
			if i&^(1<<31) != 1 {
				t.Fatalf("an answer to question %d", i)
			}
			if got = append(got, m.Data[4:]...); i>>31 == 0 {
				continue
			}
		case <-end:
			t.Fatalf("it stops after %d bytes", len(got))
		}
		break
	}
	if status != 206 || !bytes.Equal(got, film[100:3000100]) {
		t.Fatalf("%d, %d bytes", status, len(got))
	}
}
