package direct

import (
	"bytes"
	"context"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/AtDexters-Lab/piccolo-drive/internal/slowline"
)

func TestCount(t *testing.T) {
	no := netip.Addr{}
	a := netip.MustParseAddr
	for _, c := range []struct {
		who  []netip.Addr
		want int
	}{
		{[]netip.Addr{no, no, a("203.0.113.1"), no, no}, 2}, // our test home
		{[]netip.Addr{a("192.168.0.1"), a("192.168.1.1"), a("100.64.0.1")}, 2},
		{[]netip.Addr{a("192.168.1.1"), a("10.20.0.1"), a("10.20.1.1")}, 1},
		{[]netip.Addr{a("10.0.0.1"), a("203.0.113.1")}, 1},
		{[]netip.Addr{a("192.168.1.1"), no, no, no}, 1},
		{[]netip.Addr{no, no, no, no}, 1},
		{[]netip.Addr{a("203.0.113.1")}, 1}, // the box itself is on the internet
	} {
		if n := count(c.who); n != c.want {
			t.Errorf("%v: %d, not %d", c.who, n, c.want)
		}
	}
}

// The real sockets with IPv6, in a small network that only this test has.
func TestRealIPv6(t *testing.T) {
	if !slowline.Own(t, "ip link add d0 type dummy", "ip link set d0 up", "ip -6 addr add 2001:db8::5/64 dev d0 nodad", "ip -6 route add default dev d0") {
		return
	}
	file := bytes.Repeat([]byte("0123456789abcdef"), 1<<18)
	h, err := New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(file) }), func() []string { return nil })
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { h.Run(ctx); close(done) }()
	defer func() { stop(); <-done }()
	time.Sleep(200 * time.Millisecond)
	b, err := visitIn(h, func(e *webrtc.SettingEngine) { e.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP6}) }, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	g := b.ask("GET", "x", nil)
	if g.err != nil || !bytes.Equal(g.body.Bytes(), file) {
		t.Fatalf("%v, %d bytes", g.err, g.body.Len())
	}
	if by := h.usedBy(); by != "IPv6" {
		t.Errorf("it came through %s", by)
	}
}
