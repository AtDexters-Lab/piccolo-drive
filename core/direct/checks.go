package direct

import (
	"crypto/rand"
	"encoding/binary"
	"net"
	"net/netip"
	"strings"

	"github.com/pion/stun/v4"
)

// Visitors find a way to the box with small questions from every address they
// have to every address of the box, and tell it with one of them which way they
// use. The box only answers. But strict networks let nothing in until somebody
// inside has spoken first, so the box asks too, each door in its own way.

// isCheck tells such a question or answer from the packets of a line.
func isCheck(b []byte) bool { return len(b) > 0 && b[0] < 4 && stun.IsMessage(b) }

func integrity(key string) stun.MessageIntegrity { return stun.NewShortTermIntegrity(key) }

// whose says which peer of ours a question is from, by our own name in it.
func whose(m *stun.Message) string {
	b, err := m.Get(stun.AttrUsername)
	if err != nil {
		return ""
	}
	name, _, _ := strings.Cut(string(b), ":")
	return name
}

// agree answers a question: it came through, and from this address.
func agree(m *stun.Message, key string, from netip.AddrPort) ([]byte, error) {
	r, err := stun.Build(stun.NewTransactionIDSetter(m.TransactionID), stun.BindingSuccess,
		&stun.XORMappedAddress{IP: net.IP(from.Addr().AsSlice()), Port: int(from.Port())}, integrity(key), stun.Fingerprint)
	if err != nil {
		return nil, err
	}
	return r.Raw, nil
}

// ask is our question to the other end. It answers, and asks back on the way the
// question came. use says that this is the way for everything else.
func ask(o *offer, p *peer, use bool) []byte {
	var id [stun.TransactionIDSize]byte
	rand.Read(id[copy(id[:], p.mark[:]):])
	var prio [4]byte
	binary.BigEndian.PutUint32(prio[:], 110<<24|65535<<8|255)
	role := stun.AttrICEControlled
	if p.lead {
		role = stun.AttrICEControlling
	}
	all := []stun.Setter{stun.NewTransactionIDSetter(id), stun.BindingRequest, stun.NewUsername(o.name + ":" + p.name),
		stun.RawAttribute{Type: stun.AttrPriority, Value: prio[:]}, stun.RawAttribute{Type: role, Value: []byte(p.key)[:8]}}
	if use {
		all = append(all, stun.RawAttribute{Type: stun.AttrUseCandidate})
	}
	m, err := stun.Build(append(all, integrity(o.key), stun.Fingerprint)...)
	if err != nil {
		return nil
	}
	return m.Raw
}

// where asks a server on the internet which address it sees us at.
func where() (id [12]byte, q []byte) {
	m := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	return m.TransactionID, m.Raw
}

func seenAt(m *stun.Message) (netip.AddrPort, bool) {
	var x stun.XORMappedAddress
	if x.GetFrom(m) != nil {
		return netip.AddrPort{}, false
	}
	a, ok := netip.AddrFromSlice(x.IP)
	return netip.AddrPortFrom(a.Unmap(), uint16(x.Port)), ok && x.Port > 0
}
