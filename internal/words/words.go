// Package words is what the app says to people. It is all in one place, so it
// can be read, tested and changed together.
package words

import (
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Disk is how one disk is doing.
type Disk struct {
	Name  string
	Ready bool // it has been reached since the app was started
	Live  bool // its box answers now
	Err   error
	link.Sending
}

// Incomplete reports whether a link has lost its end. That is where it says
// which box it belongs to; without it, Windows finds the box unknown.
func Incomplete(err error) bool {
	var unknown x509.UnknownAuthorityError
	var other x509.HostnameError
	return errors.Is(err, link.ErrLink) || errors.As(err, &unknown) || errors.As(err, &other)
}

// Hopeless reports whether trying again with the same link makes no sense.
func Hopeless(err error) bool {
	return err != nil && (Incomplete(err) || errors.Is(err, link.ErrOtherBox) || link.Is(err, wire.NotFound))
}

// Excuse says why a disk could not be connected, and what helps.
func Excuse(err error) string {
	switch {
	case Incomplete(err):
		return "This is not a complete link. Copy all of it from the message, from https:// to the end."
	case errors.Is(err, link.ErrOtherBox):
		return "This link belongs to another box than the one that answers. Ask for a new link."
	case link.Is(err, wire.NotFound):
		return "This link does not work any more. Ask the person who sent it for a new one."
	}
	return "The disk cannot be reached. Check that this computer is online and that the box next to the disk has power, then try again."
}

// Line says in one line how a disk is doing.
func (d Disk) Line() string {
	switch {
	case Hopeless(d.Err):
		return "Its link no longer works"
	case !d.Ready && d.Err != nil:
		return "Cannot be reached, trying again"
	case !d.Ready:
		return "Connecting…"
	case !d.Live && d.Files > 0:
		return "Cannot be reached. " + Files(d.Files) + " will be sent later"
	case !d.Live:
		return "Cannot be reached, trying again"
	case d.Files > 0 && d.Files == d.Held:
		return Unsent(d.Files)
	case d.Files > 0 && strings.HasPrefix(d.Trouble, wire.Full):
		return "The disk is full. " + Files(d.Files) + " cannot be sent"
	case d.Files > 0:
		what := Files(d.Files)
		if d.Files == 1 && len(d.Names) == 1 {
			what = Short(d.Names[0], 40)
		}
		return "Sending " + what + left(d.Left, d.Rate)
	}
	return "Everything is on the disk"
}

func left(n int64, rate float64) string {
	if n <= 0 {
		return ""
	}
	s := ", " + Size(n) + " left"
	if rate <= 0 {
		return s
	}
	switch t := time.Duration(float64(n) / rate * float64(time.Second)); {
	case t < 90*time.Second || t > 48*time.Hour:
		return s
	case t < 90*time.Minute:
		return s + fmt.Sprintf(", about %d minutes", int(t.Minutes()+0.5))
	default:
		return s + fmt.Sprintf(", about %d hours", max(2, int(t.Hours()+0.5)))
	}
}

// Files counts files.
func Files(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

// Unsent says how many files are only on this computer so far.
func Unsent(n int) string {
	if n == 1 {
		return "1 file has not been sent yet"
	}
	return Files(n) + " have not been sent yet"
}

// Size writes an amount of data the way File Explorer does.
func Size(n int64) string {
	switch {
	case n >= 100<<30:
		return fmt.Sprintf("%d GB", n>>30)
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%d MB", n>>20)
	}
	return fmt.Sprintf("%d KB", max(1, n>>10))
}

// Short takes the middle out of a long name, so its beginning and its ending
// can still be read.
func Short(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	end := (n - 1) / 2
	return string(r[:n-1-end]) + "…" + string(r[len(r)-end:])
}

// Scheme is how links on a web page begin that open the app.
const Scheme = "piccolo-drive"

// Link finds the link to a disk in what somebody pasted or clicked, which may
// be a whole message.
func Link(s string) string {
	for _, w := range strings.Fields(s) {
		if rest, ok := strings.CutPrefix(w, Scheme+":"); ok {
			if w = strings.TrimLeft(rest, "/"); !strings.HasPrefix(w, "http") {
				w = "https://" + w
			}
		}
		if i := strings.Index(w, "http"); i >= 0 && strings.Contains(w[i:], "/d/") {
			if w = strings.TrimRight(w[i:], `.,;:!?)>]"'»”`); strings.HasPrefix(w, "https://") || strings.HasPrefix(w, "http://") {
				return w
			}
		}
	}
	return ""
}

// Hide keeps the secret part of a link out of the log.
func Hide(err error) string {
	s := err.Error()
	if i := strings.Index(s, "/d/"); i >= 0 {
		return s[:i+3] + "…"
	}
	return s
}
