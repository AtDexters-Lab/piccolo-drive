package films

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/rand/v2"
	"path"
	"slices"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

func box(kind string, b []byte) []byte {
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(b))), kind...), b...)
}

func TestPart(t *testing.T) {
	long := append(binary.BigEndian.AppendUint64(append([]byte{0, 0, 0, 1}, "mdat"...), 16+5000), make([]byte, 5000)...)
	f := slices.Concat(box("ftyp", []byte("qt  ")), long, box("moov", slices.Concat(box("mvhd", make([]byte, 100)), box("udta", box("\xa9cmt", []byte("hello"))))))
	get := func(f []byte, names ...string) string {
		return string(Part(bytes.NewReader(f), int64(len(f)), names...))
	}
	if got := get(f, "moov", "udta", "\xa9cmt"); got != "hello" {
		t.Errorf("%q", got)
	}
	if got := get(f, "moov", "udta", "\xa9nam") + get(f, "none") + get(nil, "moov") + get([]byte("no film at all"), "moov"); got != "" {
		t.Errorf("%q", got)
	}
	r := rand.New(rand.NewPCG(1, 1))
	for range 20000 { // whatever is in it, it comes back
		b := slices.Clone(f)
		for range 1 + r.IntN(4) {
			b[r.IntN(len(b))] = byte(r.Uint32())
		}
		get(b[:r.IntN(len(b))], "moov", "udta", "\xa9cmt")
	}
}

// slow counts how often the disk has to look somewhere.
type slow struct {
	*bytes.Reader
	n int
}

func (s *slow) ReadAt(p []byte, off int64) (int, error) { s.n++; return s.Reader.ReadAt(p, off) }

// The box looks into files that anybody can have put there, while others wait.
func TestManyParts(t *testing.T) {
	f := &slow{Reader: bytes.NewReader(bytes.Repeat(box("free", nil), 1_000_000))}
	if _, _, ours := Shown(f, f.Size()); ours || f.n > mostParts {
		t.Errorf("%v after %d looks", ours, f.n)
	}
}

func TestShown(t *testing.T) {
	for a, up := range map[ID]string{{5, 1_760_000_000_123}: "", {1 << 50, -7}: "abcdefghij0123456789", {0, 0}: "x"} {
		f := slices.Concat(box("ftyp", nil), box("moov", slices.Concat(box("mvhd", nil), box("udta", box("\xa9cmt", []byte("\x00\x40\x00\x00"+a.Mark(up)))))))
		if b, by, ours := Shown(bytes.NewReader(f), int64(len(f))); !ours || b != a || by != up {
			t.Errorf("%v from %q: %v, %q, %v", a, up, b, by, ours)
		}
		if b, ok := Parse(a.String()); !ok || b != a {
			t.Errorf("%v: %v, %v", a, b, ok)
		}
	}
	for _, s := range []string{"", "5", "5-", "-5", "5-6 ", "05-6", "5-6x", "a-b"} {
		if a, ok := Parse(s); ok {
			t.Errorf("%q is %v", s, a)
		}
	}
	f := box("moov", box("udta", box("\xa9cmt", []byte("made by hand"))))
	if a, up, ours := Shown(bytes.NewReader(f), int64(len(f))); ours || a != (ID{}) || up != "" {
		t.Errorf("%v, %q, %v", a, up, ours)
	}
}

// Some disks round the time of a file, by up to two seconds.
func TestLength(t *testing.T) {
	film := func(version byte, ticks uint32, all uint64) []byte {
		b := []byte{version, 0, 0, 0}
		if version == 1 {
			b = append(b, make([]byte, 16)...)
			b = binary.BigEndian.AppendUint32(b, ticks)
			b = binary.BigEndian.AppendUint64(b, all)
		} else {
			b = append(b, make([]byte, 8)...)
			b = binary.BigEndian.AppendUint32(b, ticks)
			b = binary.BigEndian.AppendUint32(b, uint32(all))
		}
		return box("moov", box("mvhd", append(b, make([]byte, 80)...)))
	}
	of := func(b []byte) time.Duration { return Length(bytes.NewReader(b), int64(len(b))) }
	for _, x := range []struct {
		what string
		b    []byte
		want time.Duration
	}{
		{"usual", film(0, 24000, 60000), 2500 * time.Millisecond},
		{"longer than any film", film(1, 1000, 5_000_000_000), 0},
		{"long", film(1, 90000, 90000*7200), 2 * time.Hour},
		{"it does not know", film(0, 1000, math.MaxUint32), 0},
		{"no ticks", film(0, 0, 60000), 0},
		{"nothing in it yet", film(0, 1000, 0), 0},
		{"nonsense", film(1, 1, math.MaxUint64), 0},
		{"cut off", film(0, 24000, 60000)[:30], 0},
		{"cut off later", box("moov", box("mvhd", make([]byte, 19))), 0},
		{"cut off in a long one", box("moov", box("mvhd", append([]byte{1}, make([]byte, 28)...))), 0},
		{"no film", []byte("no film at all"), 0},
	} {
		if got := of(x.b); got != x.want {
			t.Errorf("%s: %v, want %v", x.what, got, x.want)
		}
	}
	if !Light(12e6/8*10, 10*time.Second) || Light(12e6/8*10+1, 10*time.Second) || Light(1, 0) || !Light(1<<20, time.Hour) {
		t.Error("12 Mbit a second is not much")
	}
}

func TestSame(t *testing.T) {
	a := Of(wire.Entry{Size: 5, MTime: 1_760_000_000_123})
	for ms, is := range map[int64]bool{0: true, -3: true, 7: true, -1999: true, 1877: true, 2001: false, -60_000: false} {
		if b := (ID{5, a.MTime + ms}); a.Same(b) != is || b.Same(a) != is {
			t.Errorf("%d ms later: %v", ms, !is)
		}
	}
	if a.Same(ID{6, a.MTime}) {
		t.Error("another size")
	}
}

func TestWanted(t *testing.T) {
	for p, is := range map[string]bool{
		"/A.mov": true, "/Films/C0001.MP4": true, "/x/A001.braw": true, "/x/clip.MXF": true, "/A.txt": false, "/mov": false,
		"/Films/Proxy/A.mov": false, "/Films/proxy/x/A.mov": false, "/Films/A_Proxy.mov": false, "/CacheClip/1.mov": false,
		"/PRIVATE/M4ROOT/SUB/C0001S03.MP4": false, "/PRIVATE/M4ROOT/CLIP/C0001.MP4": true, "/._A.mov": false,
		"/" + wire.Bin[1:] + "/A.mov": false, "/Adobe Premiere Pro Video Previews/x.PRV/Rendered.mov": false,
		"/Wedding.fcpbundle/Day 1/Original Media/A.mov": false, "/fcpbundle/A.mov": true,
	} {
		if Wanted(p) != is {
			t.Errorf("%s: %v", p, !is)
		}
	}
	if path.Join("/", Folder, Stem("A.b.mov")+".mov") != "/Proxy/A.b.mov" {
		t.Error("the name of a small copy")
	}
	for copy, is := range map[string]bool{"a.b.MP4": true, "A.b.mov": true, "A.mov": false, "A.b.txt": false, "A.b.braw": false} {
		if Alike(copy, "A.b.MXF") != is {
			t.Errorf("%s: %v", copy, !is)
		}
	}
}
