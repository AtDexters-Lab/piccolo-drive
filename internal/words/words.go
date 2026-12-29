// Package words is what the app says to people. It is all in one place, so it
// can be read, tested and changed together.
package words

import (
	"crypto/x509"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/small"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Disk is how one disk is doing.
type Disk struct {
	Name  string
	Ready bool // it has been reached since the app was started
	Live  bool // its box answers now
	Err   error
	link.Sending
	Small small.Status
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

// Proxies says in one line how the small copies of films are doing. Proxies is
// what editing programs call them. It is empty when there is nothing to say.
func (d Disk) Proxies() string {
	switch s := d.Small; {
	case s.All == 0:
		return ""
	case s.All == 1 && s.Ready == 1:
		return "1 proxy is ready"
	case s.All == s.Ready:
		return fmt.Sprintf("%d proxies are ready", s.All)
	case s.All == 1 && s.Now != "":
		return making(s.Now, s.Part)
	default:
		return fmt.Sprintf("Proxies: %d of %d ready", s.Ready, s.All)
	}
}

// Extra says what this computer does for a film that somebody has put on the disk without
// a small copy.
func (d Disk) Extra() string {
	switch x := d.Small.Extra; {
	case x.Path == "":
		return ""
	case x.Loads:
		return fmt.Sprintf("Fetching %s to make a proxy, %d%%", Short(path.Base(x.Path), 40), int(100*x.Part))
	default:
		return making(x.Path, x.Part)
	}
}

func making(p string, part float64) string {
	return fmt.Sprintf("Making a proxy of %s, %d%%", Short(path.Base(p), 40), int(100*part))
}

// NoProxies says how many films cannot have one, if there are any, and which and
// why.
func (d Disk) NoProxies() (line, which string) {
	n := len(d.Small.Not)
	switch n {
	case 0:
		return "", ""
	case 1:
		line = "1 film has no proxy"
	default:
		line = fmt.Sprintf("%d films have no proxy", n)
	}
	for i, x := range d.Small.Not {
		if i == 9 && n > 10 {
			which += fmt.Sprintf("and %d more\n", n-i)
			break
		}
		why := "it cannot be read"
		if errors.Is(x.Err, small.ErrUnknown) {
			why = "unknown kind of film"
		} else if errors.Is(x.Err, small.ErrClear) {
			why = "parts of it are transparent"
		} else if errors.Is(x.Err, link.ErrNotHere) {
			why = "no longer on this computer"
		} else if errors.Is(x.Err, link.ErrFull) {
			why = "not enough room on this computer"
		}
		which += Short(strings.ReplaceAll(x.Path[1:], "/", `\`), 50) + ": " + why + "\n"
	}
	if n == 1 {
		return line, which + "\nThe film itself is on the disk like all others."
	}
	return line, which + "\nThe films themselves are on the disk like all others."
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
