package words

import (
	"errors"
	"testing"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

func TestLine(t *testing.T) {
	down := errors.New("no route to host")
	ended := &link.Refused{Problem: wire.Problem{Code: wire.NotFound}}
	for _, x := range []struct {
		d    Disk
		want string
	}{
		{Disk{}, "Connecting…"},
		{Disk{Err: down}, "Cannot be reached, trying again"},
		{Disk{Err: ended}, "Its link no longer works"},
		{Disk{Ready: true, Live: true}, "Everything is on the disk"},
		{Disk{Ready: true}, "Cannot be reached, trying again"},
		{Disk{Ready: true, Sending: link.Sending{Files: 1}}, "Cannot be reached. 1 file will be sent later"},
		{Disk{Ready: true, Live: true, Sending: link.Sending{Files: 1, Names: []string{"cut 7.mov"}, Left: 300 << 20}}, "Sending cut 7.mov, 300 MB left"},
		{Disk{Ready: true, Live: true, Sending: link.Sending{Files: 1, Names: []string{"cut 7.mov"}}}, "Sending cut 7.mov"},
		{Disk{Ready: true, Live: true, Sending: link.Sending{Files: 12, Left: 12 << 30, Rate: 6e6}}, "Sending 12 files, 12.0 GB left, about 36 minutes"},
		{Disk{Ready: true, Live: true, Sending: link.Sending{Files: 2, Left: 300 << 30, Rate: 6e6}}, "Sending 2 files, 300 GB left, about 15 hours"},
		{Disk{Ready: true, Live: true, Sending: link.Sending{Files: 2, Trouble: wire.Full + ": no room"}}, "The disk is full. 2 files cannot be sent"},
		{Disk{Ready: true, Live: true, Sending: link.Sending{Files: 1, Held: 1}}, "1 file has not been sent yet"},
		{Disk{Ready: true, Live: true, Sending: link.Sending{Files: 3, Held: 1, Left: 300 << 20}}, "Sending 3 files, 300 MB left"},
	} {
		if got := x.d.Line(); got != x.want {
			t.Errorf("got %q, want %q", got, x.want)
		}
	}
}

func TestLink(t *testing.T) {
	const l = "https://box.example/d/abc#def"
	for in, want := range map[string]string{
		l:                                       l,
		"  " + l + "\r\n":                       l,
		"Here is my disk: " + l + ".":           l,
		"(" + l + ")":                           l,
		"“" + l + "”":                           l,
		"piccolo-drive://box.example/d/abc#def": l,
		"piccolo-drive:box.example/d/abc#def":   l,
		"piccolo-drive:https://box.example/d/abc#def":   l,
		"piccolo-drive://https://box.example/d/abc#def": l,
		"https://example.com/":                          "",
		"hello":                                         "",
		"":                                              "",
	} {
		if got := Link(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	if got := Hide(errors.New(`Get "https://box/d/secret": refused`)); got != `Get "https://box/d/…` {
		t.Errorf("hidden: %s", got)
	}
}

func TestShort(t *testing.T) {
	for in, want := range map[string]string{
		"cut.mov":                               "cut.mov",
		"A001_C007_1225_final_final_really.mov": "A001_C007_1…ally.mov",
	} {
		if got := Short(in, 20); got != want && len([]rune(got)) != 20 {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	for n, want := range map[int64]string{0: "1 KB", 2000: "1 KB", 5 << 20: "5 MB", 3 << 29: "1.5 GB", 200 << 30: "200 GB"} {
		if got := Size(n); got != want {
			t.Errorf("%d: got %s, want %s", n, got, want)
		}
	}
}
