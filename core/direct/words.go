package direct

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// offer is what one end says about itself: SDP, as browsers speak it, of which
// only a few lines matter for a line without sound and pictures.
type offer struct {
	name, key string // for its connection checks
	print     []byte // of its certificate
	mid       string
	addrs     []netip.AddrPort // where it can perhaps be reached, the best first
	near      []uint16         // other ports it was seen with
	changes   bool             // it has another port for everybody
	usual     bool             // it does nothing but wait at its doors
}

var errOffer = errors.New("this is not an offer for a data channel")

const mostAddrs = 24

func readOffer(sdp string) (offer, error) {
	o := offer{mid: "0"}
	for l := range strings.Lines(sdp) {
		k, v, _ := strings.Cut(strings.TrimRight(l, "\r\n"), ":")
		switch k {
		case "a=ice-ufrag":
			o.name = v
		case "a=ice-pwd":
			o.key = v
		case "a=mid":
			o.mid = v
		case "a=fingerprint":
			if kind, hash, _ := strings.Cut(v, " "); strings.EqualFold(kind, "sha-256") {
				o.print, _ = hex.DecodeString(strings.ReplaceAll(hash, ":", ""))
			}
		case "a=candidate":
			if a, ok := candidate(v); ok && len(o.addrs) < mostAddrs && !slices.Contains(o.addrs, a) {
				o.addrs = append(o.addrs, a)
			}
		case "a=piccolo": // our own words, which browsers pass over
			switch f := strings.Fields(v); {
			case len(f) > 0 && f[0] == "changes":
				o.changes = true
			case len(f) > 0 && f[0] == "usual":
				o.usual = true
			case len(f) > 0 && f[0] == "near":
				for _, x := range f[1:] {
					if n, err := strconv.ParseUint(x, 10, 16); err == nil && len(o.near) < 4*samples {
						o.near = append(o.near, uint16(n))
					}
				}
			}
		}
	}
	plain := func(s string) bool { // it goes into our answers
		return strings.IndexFunc(s, func(r rune) bool { return r <= ' ' || r > '~' }) < 0
	}
	if len(o.name) < 4 || len(o.name) > 256 || len(o.key) < 22 || len(o.key) > 256 || len(o.print) != 32 || len(o.mid) > 32 || !plain(o.name) || !plain(o.mid) {
		return o, errOffer
	}
	return o, nil
}

// candidate reads one address where the other end may be reached. Names that only
// mean something in its own network are not for us.
func candidate(v string) (netip.AddrPort, bool) {
	f := strings.Fields(v)
	if len(f) < 8 || f[1] != "1" || !strings.EqualFold(f[2], "udp") {
		return netip.AddrPort{}, false
	}
	a, err := netip.ParseAddr(f[4])
	port, err2 := strconv.ParseUint(f[5], 10, 16)
	if err != nil || err2 != nil || port == 0 {
		return netip.AddrPort{}, false
	}
	a = a.Unmap().WithZone("")
	if !a.IsGlobalUnicast() {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(a, uint16(port)), true
}

// place is where the other end can find us, the best one first.
type place struct {
	at   netip.AddrPort
	kind string // host or srflx
	rank int    // up to 65535, within its kind
}

// words is what we say about ourselves, as an offer or as an answer.
func (p *peer) words(mid string, all []place) string {
	var b strings.Builder
	line := func(f string, a ...any) { fmt.Fprintf(&b, f+"\r\n", a...) }
	line("v=0")
	line("o=- 1 1 IN IP4 0.0.0.0")
	line("s=-")
	line("t=0 0")
	if !p.lead {
		line("a=ice-lite") // the visitor decides which way is used
	}
	line("a=group:BUNDLE %s", mid)
	line("m=application 9 UDP/DTLS/SCTP webrtc-datachannel")
	line("c=IN IP4 0.0.0.0")
	for i, p := range all {
		kind, more := 126, ""
		if p.kind == "srflx" {
			kind, more = 100, " raddr 0.0.0.0 rport 0"
		}
		line("a=candidate:%d 1 udp %d %s %d typ %s%s", i+1, kind<<24|p.rank<<8|255, p.at.Addr(), p.at.Port(), p.kind, more)
	}
	line("a=ice-ufrag:%s", p.name)
	line("a=ice-pwd:%s", p.key)
	line("a=fingerprint:sha-256 %s", p.e.print)
	line("a=setup:%s", map[bool]string{true: "active", false: "passive"}[p.lead])
	line("a=mid:%s", mid)
	line("a=sctp-port:5000")
	line("a=max-message-size:%d", mostMessage)
	if p.e.changes() {
		line("a=piccolo:changes")
	}
	if p.e.usual {
		line("a=piccolo:usual")
	}
	if near := p.seen(); len(near) > 0 {
		line("a=piccolo:near %s", strings.Trim(fmt.Sprint(near), "[]"))
	}
	return b.String()
}

// written is the print of a certificate as SDP wants it.
func written(print []byte) string {
	s := strings.ToUpper(hex.EncodeToString(print))
	parts := make([]string, 0, 32)
	for i := 0; i < len(s); i += 2 {
		parts = append(parts, s[i:i+2])
	}
	return strings.Join(parts, ":")
}
