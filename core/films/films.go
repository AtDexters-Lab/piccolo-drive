// Package films tells films by their names, and which version of which film a small
// copy shows. Editing programs use small copies in place of originals that are too
// big for the line. Editors call them proxies, and expect them in a folder "Proxy"
// beside the originals, under the same name.
package films

import (
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Folder is where editing programs look for the small copies of the films that
// are beside it.
const Folder = "Proxy"

var (
	kinds = []string{".mov", ".mp4", ".m4v", ".mxf", ".mts", ".m2ts", ".avi", ".mkv"}

	// raw are kinds of film that only the programs of their makers can read.
	raw = []string{".braw", ".r3d", ".crm", ".ari", ".arx", ".nev"}

	// theirs are the folders where cameras and editing programs keep small
	// copies and other things that they have made of films.
	theirs = []string{"proxy", "proxies", "proxymedia", "cacheclip", "optimizedmedia", ".gallery", "media cache", "media cache files",
		"adobe premiere pro video previews", "adobe premiere pro audio previews", "render files", "transcoded media"}

	// Folders with such a name look like one file on a Mac. What is in them is the
	// business of one program.
	packed = []string{".fcpbundle", ".fcpcache", ".imovielibrary", ".photoslibrary", ".photolibrary", ".aplibrary"}
)

func kind(name string) string { return strings.ToLower(path.Ext(name)) }

// Kind reports whether a file has the name of a film that our program can read, and
// so also of a small copy.
func Kind(name string) bool { return slices.Contains(kinds, kind(name)) }

// Raw reports whether a file has the name of a film that it cannot read.
func Raw(name string) bool { return slices.Contains(raw, kind(name)) }

// Wanted reports whether the file at p has the name of a film that needs a small copy.
func Wanted(p string) bool {
	if !Kind(p) && !Raw(p) {
		return false
	}
	l := strings.ToLower(p)
	if name := path.Base(l); wire.InBin(p) || strings.HasPrefix(name, ".") || strings.HasSuffix(Stem(name), "_proxy") || strings.Contains(l, "/m4root/sub/") {
		return false
	}
	return !slices.ContainsFunc(strings.Split(path.Dir(l), "/"), Closed)
}

// Closed reports whether no film in a folder with this name, or below it, needs a
// small copy.
func Closed(name string) bool {
	l := strings.ToLower(name)
	return slices.Contains(theirs, l) || slices.Contains(packed, path.Ext(l))
}

// Stem is a name without its ending.
func Stem(name string) string { return strings.TrimSuffix(name, path.Ext(name)) }

// Key is the same for a film and its small copies, if both are in the right place. The
// ending of a name and its capitals make no difference.
func Key(name string) string { return strings.ToLower(Stem(path.Base(name))) }

// Alike reports whether a file in the folder for small copies has the right name to
// be the one of a film.
func Alike(copy, film string) bool { return Kind(copy) && Key(copy) == Key(film) }

// ID tells films apart, and the versions of one film. It stays the same when a film is
// moved or gets another name.
type ID struct {
	Size, MTime int64 // in milliseconds since 1970
}

// Of returns the ID of a file.
func Of(e wire.Entry) ID { return ID{e.Size, e.MTime} }

// Same reports whether two of them mean the same version of a film. Some disks round
// the time of a file, by up to two seconds.
func (a ID) Same(b ID) bool {
	return a.Size == b.Size && (time.Duration(a.MTime-b.MTime)*time.Millisecond).Abs() <= 2*time.Second
}

func (a ID) String() string { return fmt.Sprintf("%d-%d", a.Size, a.MTime) }

// Parse reads what String has written.
func Parse(s string) (a ID, ok bool) {
	n, err := fmt.Sscanf(s, "%d-%d", &a.Size, &a.MTime)
	return a, err == nil && n == 2 && a.String() == s
}

// Mark is what we write into the small copy of a film, so that it can be told which
// version it shows, also on other computers and by the box. upload is the name of the
// upload that has brought the film, if one has. By that it is found when it was moved.
func (a ID) Mark(upload string) string {
	s := fmt.Sprintf("Small copy by Piccolo Drive of a film with %d bytes from %d", a.Size, a.MTime)
	if upload != "" {
		s += ", upload " + upload
	}
	return s
}

var marked = regexp.MustCompile(`Small copy by Piccolo Drive of a film with (\d+) bytes from (-?\d+)(?:, upload ([a-z0-9]+))?`)

// Shown returns the film that a small copy shows, and the upload that has brought it.
// ours is false if we have not made the copy.
func Shown(f io.ReaderAt, size int64) (a ID, upload string, ours bool) {
	m := marked.FindSubmatch(Part(f, size, "moov", "udta", "\xa9cmt"))
	if m == nil {
		return a, "", false
	}
	a.Size, _ = strconv.ParseInt(string(m[1]), 10, 64)
	a.MTime, _ = strconv.ParseInt(string(m[2]), 10, 64)
	return a, string(m[3]), true
}
