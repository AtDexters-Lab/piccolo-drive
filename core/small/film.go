// Package small makes small copies of films. Editing programs and browsers use
// them in place of originals that are too big for the line. Editors call them
// proxies, see package films.
package small

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/films"
)

// Film is what has to be known of a film before its small copy is made.
type Film struct {
	Width, Height int     // as people see it: phones store films lying on their side
	Rate          float64 // pictures a second
	Length        time.Duration
	Timecode      string   // of the first picture; "" if it has none
	Sounds        []string // the kinds of its sound tracks, in their order
	Clear         bool     // parts of it can be transparent
	Comment       string
}

var (
	// ErrUnknown says that a file is no film, or one of a kind that our program
	// cannot read.
	ErrUnknown = errors.New("this kind of film is unknown")

	// ErrClear says that a film has transparent parts. A small copy would show
	// them black, which is worse than none.
	ErrClear = errors.New("this film has transparent parts")

	// errLight says that a film needs no small copy.
	errLight = errors.New("this film is small enough")

	// errMute says that our program does not work here, or not with this film.
	errMute = errors.New("our program has said nothing")
)

// why says why a film is to have no small copy, on no computer. It is empty if err does
// not mean that.
func why(err error) string {
	switch {
	case errors.Is(err, errLight):
		return "light"
	case errors.Is(err, ErrUnknown):
		return "unknown"
	case errors.Is(err, ErrClear):
		return "clear"
	}
	return ""
}

// known are the kinds of film that are tested, as our program calls them.
var known = []string{"h264", "hevc", "prores", "dnxhd", "cfhd", "mpeg2video", "mjpeg"}

var (
	lengthLine = regexp.MustCompile(`^  Duration: (\d+):(\d\d):(\d\d\.\d+),`)
	streamLine = regexp.MustCompile(`^  Stream #0:\d+\S*: (Video|Audio): (\w+)(.*)`)
	sizePart   = regexp.MustCompile(`, (\d+)x(\d+)`)
	ratePart   = regexp.MustCompile(`, ([\d.]+)(k?) (?:fps|tbr)`)
	tagLine    = regexp.MustCompile(`^ +(timecode|comment) *: (.*)`)
	turnLine   = regexp.MustCompile(`(?i)^ +display ?matrix: rotation of -?(90|270)\.`)
	clearPart  = regexp.MustCompile(`, (?:yuva|gbrap|rgba|bgra|argb|abgr|ya\d)\w*`)
)

// Look finds out what kind of film is in f.
func Look(ctx context.Context, tool string, f *os.File) (*Film, error) {
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	// Our program gets the open file and not its name. So nobody notices that it
	// is read: it can be moved and deleted meanwhile, on Windows too.
	cmd := exec.CommandContext(ctx, tool, "-hide_banner", "-i", "fd:")
	var said bytes.Buffer
	cmd.Stdin, cmd.Stderr = f, &capped{&said, 1 << 20}
	quietly(cmd)
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	// It always complains, because it was not told what to make of it.
	if err = run(cmd); ctx.Err() != nil {
		return nil, ctx.Err()
	} else if e := (*exec.ExitError)(nil); err != nil && !errors.As(err, &e) {
		return nil, err
	}
	if !bytes.Contains(said.Bytes(), []byte("nput")) { // it always names its input
		return nil, fmt.Errorf("%w: %v", errMute, err)
	}
	film, err := read(said.String())
	if err != nil {
		return nil, err
	}
	if film.Timecode == "" {
		film.Timecode = sonyTime(f, size, film.Rate)
	}
	return film, nil
}

// read understands what our program says about a film.
func read(said string) (*Film, error) {
	f, kind, film := &Film{}, "", false
	for l := range strings.Lines(said) {
		l = strings.TrimRight(l, "\r\n")
		if m := lengthLine.FindStringSubmatch(l); m != nil {
			h, _ := strconv.Atoi(m[1])
			min, _ := strconv.Atoi(m[2])
			s, _ := strconv.ParseFloat(m[3], 64)
			f.Length = time.Duration(h)*time.Hour + time.Duration(min)*time.Minute + time.Duration(s*float64(time.Second))
		} else if m := tagLine.FindStringSubmatch(l); m != nil {
			if m[1] == "timecode" && f.Timecode == "" {
				f.Timecode = m[2]
			} else if m[1] == "comment" && f.Comment == "" {
				f.Comment = m[2]
			}
		} else if turnLine.MatchString(l) && film {
			f.Width, f.Height = f.Height, f.Width
		} else if m := streamLine.FindStringSubmatch(l); m == nil {
			continue
		} else if film = false; m[1] == "Audio" {
			f.Sounds = append(f.Sounds, m[2])
		} else if kind == "" && !strings.Contains(l, "(attached pic)") {
			film, kind, f.Clear = true, m[2], clearPart.MatchString(m[3])
			if x := sizePart.FindStringSubmatch(m[3]); x != nil {
				f.Width, _ = strconv.Atoi(x[1])
				f.Height, _ = strconv.Atoi(x[2])
			}
			if x := ratePart.FindStringSubmatch(m[3]); x != nil && x[2] == "" {
				f.Rate, _ = strconv.ParseFloat(x[1], 64)
			}
		}
	}
	if !slices.Contains(known, kind) || f.Width == 0 || f.Height == 0 || f.Length <= 0 {
		return nil, fmt.Errorf("%w: %q, %dx%d, %v", ErrUnknown, kind, f.Width, f.Height, f.Length)
	}
	if f.Rate <= 0 {
		f.Rate = 25
	}
	return f, nil
}

var (
	sonyStart = regexp.MustCompile(`<LtcChange\s+frameCount="0"\s+value="([0-9A-Fa-f]{8})"`)
	sonyTwice = regexp.MustCompile(`<LtcChangeTable\s[^>]*(halfStep="true"|tcFps="[56]0")`)
)

// sonyTime finds the timecode that Sony's cameras write into a note of their
// own at the end of a film. DaVinci Resolve reads it, and takes a small copy
// only if that has the same one.
func sonyTime(f io.ReaderAt, size int64, rate float64) string {
	note := films.Part(f, size, "meta")
	if m := sonyStart.FindSubmatch(note); m != nil {
		return sonyCode(string(m[1]), sonyTwice.Match(note), rate)
	}
	return ""
}

// sonyCode reads a timecode that is written backwards: pictures, seconds,
// minutes, hours. The picture has at most 30 numbers; twice says that each of
// them stands for two pictures.
func sonyCode(s string, twice bool, rate float64) string {
	var v [4]int
	for i, most := range []byte{0x3f, 0x7f, 0x7f, 0x3f} {
		b, _ := strconv.ParseUint(s[2*i:2*i+2], 16, 8)
		b &= uint64(most)
		if b&15 > 9 {
			return ""
		}
		v[i] = int(b>>4*10 + b&15)
	}
	if twice {
		v[0] *= 2
	}
	if v[0] >= 60 || v[1] >= 60 || v[2] >= 60 || v[3] >= 24 {
		return ""
	}
	sep := ":"
	if b, _ := strconv.ParseUint(s[:2], 16, 8); b&0x40 != 0 && rate != float64(int(rate)) && rate > 29 && rate < 120 {
		sep = ";" // the numbers leave some out, so that they keep up with the clock
	}
	return fmt.Sprintf("%02d:%02d:%02d%s%02d", v[3], v[2], v[1], sep, v[0])
}
