package small

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// What FFmpeg 8.1.4, as we build it, says about films like those of cameras.
func TestRead(t *testing.T) {
	b, err := os.ReadFile("testdata/said.txt")
	if err != nil {
		t.Fatal(err)
	}
	s := time.Second
	want := map[string]*Film{
		"SONY.MP4":     {Width: 3840, Height: 2160, Rate: 50, Length: 6 * s, Sounds: []string{"aac"}},
		"GOPRO.MP4":    {Width: 3840, Height: 2160, Rate: 59.94, Length: 6010 * time.Millisecond, Timecode: "10:20:30;14", Sounds: []string{"aac"}},
		"PHONE.MOV":    {Width: 2160, Height: 3840, Rate: 30, Length: 6 * s, Sounds: []string{"aac"}},
		"FOUR.mov":     {Width: 1920, Height: 1080, Rate: 23.98, Length: 6010 * time.Millisecond, Timecode: "01:00:00:00", Sounds: []string{"pcm_s24le", "pcm_s24le", "pcm_s24le", "pcm_s24le"}},
		"FIELDS.mxf":   {Width: 1920, Height: 1080, Rate: 25, Length: 6 * s, Timecode: "02:00:00:00", Sounds: []string{"pcm_s24le"}},
		"clear.mov":    {Width: 1920, Height: 1080, Rate: 25, Length: 4 * s, Sounds: []string{"pcm_s24le"}, Clear: true},
		"dnxhr.mov":    {Width: 1920, Height: 1080, Rate: 25, Length: 4 * s, Timecode: "10:00:00:00", Sounds: []string{"pcm_s16le"}},
		"cineform.mov": {Width: 1920, Height: 1080, Rate: 25, Length: 4 * s, Timecode: "10:00:00:00"},
		"avchd.mts":    {Width: 1920, Height: 1080, Rate: 25, Length: 4 * s},
		"apac.mov":     {Width: 2160, Height: 3840, Rate: 30, Length: 6 * s, Sounds: []string{"none"}},
		"sound.mp4":    nil,
		"text.mp4":     nil,
	}
	seen := 0
	for _, x := range strings.Split("\n"+string(b), "\n=== ")[1:] {
		name, said, _ := strings.Cut(x, "\n")
		w, ok := want[name]
		if !ok {
			t.Errorf("%s: what is it?", name)
		}
		seen++
		for _, said := range []string{said, strings.ReplaceAll(said, "\n", "\r\n")} {
			f, err := read(said)
			if w == nil {
				if !errors.Is(err, ErrUnknown) {
					t.Errorf("%s: %+v, %v", name, f, err)
				}
			} else if err != nil || fmt.Sprintf("%+v", *f) != fmt.Sprintf("%+v", *w) {
				t.Errorf("%s: %+v, %v, want %+v", name, f, err, w)
			}
		}
	}
	if seen != len(want) {
		t.Errorf("only %d of %d", seen, len(want))
	}
}

func box(kind string, b []byte) []byte {
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(b))), kind...), b...)
}

// How DaVinci Resolve 21.2.2 understands Sony's note.
func TestSonyTime(t *testing.T) {
	one, two := `tcFps="25" halfStep="false"`, `tcFps="25" halfStep="true"`
	for _, x := range []struct { // as Resolve 21.2.2 reads them
		table, value string
		rate         float64
		want         string
	}{
		{one, "10140203", 25, "03:02:14:10"},
		{one, "10140203", 23.98, "03:02:14:10"},
		{one, "10140203", 29.97, "03:02:14:10"},
		{two, "10140203", 25, "03:02:14:20"},
		{one, "10140203", 50, "03:02:14:10"},
		{two, "10140203", 50, "03:02:14:20"},
		{`tcFps="50" halfStep="false"`, "10140203", 50, "03:02:14:20"},
		{one, "10140203", 100, "03:02:14:10"},
		{two, "10140203", 100, "03:02:14:20"},
		{`tcFps="60" halfStep="false"`, "10140203", 119.88, "03:02:14:20"},
		{one, "50140203", 29.97, "03:02:14;10"}, // the bit for leaving out numbers
		{two, "50140203", 59.94, "03:02:14;20"},
		{one, "50140203", 119.88, "03:02:14;10"},
		{two, "50140203", 239.76, "03:02:14:20"}, // which means nothing here
		{one, "50140203", 25, "03:02:14:10"},
		{one, "90140203", 25, "03:02:14:10"},
		{one, "1A140203", 25, ""},
		{one, "10620203", 25, ""},
		{one, "10140224", 25, ""},
	} {
		note := []byte(`<NonRealTimeMeta><LtcChangeTable ` + x.table + `><LtcChange frameCount="0" value="` + x.value + `" status="increment"/>`)
		f := slices.Concat(box("ftyp", []byte("XAVC")), box("moov", make([]byte, 50)), box("mdat", make([]byte, 5000)), box("meta", note))
		if got := sonyTime(bytes.NewReader(f), int64(len(f)), x.rate); got != x.want {
			t.Errorf("%s of %s at %v: %q, want %q", x.value, x.table, x.rate, got, x.want)
		}
	}
}

func TestPart(t *testing.T) {
	long := append(binary.BigEndian.AppendUint64(append([]byte{0, 0, 0, 1}, "mdat"...), 16+5000), make([]byte, 5000)...)
	f := slices.Concat(box("ftyp", []byte("qt  ")), long, box("moov", slices.Concat(box("mvhd", make([]byte, 100)), box("udta", box("\xa9cmt", []byte("hello"))))))
	get := func(f []byte, names ...string) string {
		return string(part(bytes.NewReader(f), int64(len(f)), names...))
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

func TestFit(t *testing.T) {
	for _, x := range [][4]int{
		{3840, 2160, 1920, 1080}, {2160, 3840, 1080, 1920}, {4096, 2160, 1920, 1012}, {6144, 3456, 1920, 1080}, {5760, 4320, 1440, 1080},
		{1920, 1080, 1920, 1080}, {1280, 720, 1280, 720}, {4001, 3001, 1440, 1080}, {7680, 2160, 1920, 540}, {3, 1, 4, 2},
	} {
		if w, h := (&Film{Width: x[0], Height: x[1]}).fit(); w != x[2] || h != x[3] {
			t.Errorf("%dx%d: %dx%d, want %dx%d", x[0], x[1], w, h, x[2], x[3])
		}
	}
}

// With FFMPEG=FILE, as tools/ffmpeg.sh builds it, this tries the real one with a
// film that a phone has turned, with two sound tracks and a timecode.
func TestReal(t *testing.T) {
	tool := os.Getenv("FFMPEG")
	if tool == "" {
		t.Skip("no FFMPEG")
	}
	ctx := context.Background()
	f, err := os.Open("testdata/tiny.mov")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	is, err := Look(ctx, tool, f)
	if err != nil {
		t.Fatal(err)
	}
	if is.Width != 160 || is.Height != 90 || is.Timecode != "01:02:03;04" || !slices.Equal(is.Sounds, []string{"aac", "alac"}) || !is.Light() {
		t.Errorf("%+v", is)
	}
	to, far := filepath.Join(t.TempDir(), "ünd more.mov"), 0.0
	if err := Make(ctx, tool, is, f, to, "Small copy", func(p float64) { far = p }); err != nil {
		t.Fatal(err)
	}
	made, err := os.Open(to)
	if err != nil {
		t.Fatal(err)
	}
	defer made.Close()
	got, err := Look(ctx, tool, made)
	if err != nil {
		t.Fatal(err)
	}
	want := *is
	want.Sounds, want.Comment, want.Bits, want.Length = []string{"aac", "pcm_s16le"}, "Small copy", got.Bits, got.Length
	if fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", want) || (got.Length-is.Length).Abs() > 50*time.Millisecond || far < .5 {
		t.Errorf("%+v, want %+v; heard of %v", got, want, far)
	}
	stop, cancel := context.WithCancel(ctx)
	cancel()
	if err := Make(stop, tool, is, f, to, "", func(float64) {}); !errors.Is(err, context.Canceled) {
		t.Errorf("stopped: %v", err)
	}
	if _, err := Look(ctx, "no such program", f); err == nil || errors.Is(err, ErrUnknown) {
		t.Errorf("without our program: %v", err)
	}
}
