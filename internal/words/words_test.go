package words

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/small"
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

func TestExtra(t *testing.T) {
	for _, x := range []struct {
		extra small.Extra
		want  string
	}{
		{small.Extra{}, ""},
		{small.Extra{Path: "/Day 1/C0001.MP4", Loads: true, Part: .129}, "Fetching C0001.MP4 to make a proxy, 12%"},
		{small.Extra{Path: "/Day 1/C0001.MP4", Part: .4}, "Making a proxy of C0001.MP4, 40%"},
	} {
		if got := (Disk{Small: small.Status{Extra: x.extra}}).Extra(); got != x.want {
			t.Errorf("%q, want %q", got, x.want)
		}
	}
}

func TestProxies(t *testing.T) {
	const end = "\nThe films themselves are on the disk like all others."
	unknown := fmt.Errorf("%w: .r3d", small.ErrUnknown)
	twelve, lines := []small.Not{}, []string{}
	for i := range 12 {
		twelve = append(twelve, small.Not{Path: fmt.Sprintf("/a/%d.R3D", i), Err: unknown})
		lines = append(lines, fmt.Sprintf("a\\%d.R3D: unknown kind of film\n", i))
	}
	five := []small.Not{{Path: "/Day 1/A001.R3D", Err: unknown}, {Path: "/B.mov", Err: small.ErrClear}, {Path: "/C.mov", Err: link.ErrNotHere}, {Path: "/D.mov", Err: errors.New("exit status 1")}, {Path: "/E.mov", Err: link.ErrFull}}
	for _, x := range []struct {
		s                 small.Status
		want, line, which string
	}{
		{small.Status{}, "", "", ""},
		{small.Status{All: 1}, "Proxies: 0 of 1 ready", "", ""},
		{small.Status{All: 1, Now: "/Day 1/C0001.MP4", Part: .409}, "Making a proxy of C0001.MP4, 40%", "", ""},
		{small.Status{All: 1, Ready: 1}, "1 proxy is ready", "", ""},
		{small.Status{All: 12, Ready: 3, Now: "/Day 1/C0004.MP4", Part: .4}, "Proxies: 3 of 12 ready", "", ""},
		{small.Status{All: 12, Ready: 12, Not: five[:1]}, "12 proxies are ready", "1 film has no proxy", "Day 1\\A001.R3D: unknown kind of film\n\nThe film itself is on the disk like all others."},
		{small.Status{Not: five}, "", "5 films have no proxy", "Day 1\\A001.R3D: unknown kind of film\nB.mov: parts of it are transparent\nC.mov: no longer on this computer\nD.mov: it cannot be read\nE.mov: not enough room on this computer\n" + end},
		{small.Status{Not: twelve[:10]}, "", "10 films have no proxy", strings.Join(lines[:10], "") + end},
		{small.Status{Not: twelve}, "", "12 films have no proxy", strings.Join(lines[:9], "") + "and 3 more\n" + end},
	} {
		d := Disk{Small: x.s}
		if got := d.Proxies(); got != x.want {
			t.Errorf("got %q, want %q", got, x.want)
		}
		if line, which := d.NoProxies(); line != x.line || which != x.which {
			t.Errorf("got %q, %q, want %q, %q", line, which, x.line, x.which)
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
