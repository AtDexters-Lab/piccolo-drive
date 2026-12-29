package share

import (
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Our own folder on the disk. Nobody sees it through a link.
const own = ".piccolo"

// Keys is where the disk's link and keys are, for the program that shares it.
const Keys = own + "/keys.json"

// problem is an error with a code the other side understands.
type problem struct {
	code, text string
}

func (p problem) Error() string { return p.code + ": " + p.text }

func refuse(code, format string, a ...any) error {
	return problem{code, fmt.Sprintf(format, a...)}
}

// writeWhole replaces a file in one step, so a crash leaves the old or the new
// content and never half of it. Without sync that is only so if the caller
// makes sure of the disk before anything else can happen.
func writeWhole(root *os.Root, name string, b []byte, sync bool) error {
	tmp := name + ".new"
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil && sync {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

// person is who is asking.
type person struct {
	name   string
	device string
}

// bin is where this computer's Windows recycle bin lives on the disk.
func (p person) bin() string {
	h := sha256.Sum256([]byte(p.device))
	return own + "/bins/" + strings.ToLower(base32.StdEncoding.EncodeToString(h[:5]))
}

// called is what the log calls somebody: a short mark for the computer, and the
// name if there is one. It is empty if the log is not to speak of visitors.
func (s *Server) called(who person) string {
	if !s.Visitors {
		return ""
	}
	h := sha256.Sum256([]byte(who.device))
	t := "visitor " + strings.ToLower(base32.StdEncoding.EncodeToString(h[:5]))[:5]
	if who.name != "" {
		t += fmt.Sprintf(" (%q)", who.name)
	}
	return t
}

var recycle = wire.Bin[1:]

// locate turns a path from the outside into a path on the disk.
func (s *Server) locate(who person, p string) (string, error) {
	if !strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) || !utf8.ValidString(p) {
		return "", refuse(wire.Bad, "not a path: %q", p)
	}
	rel := strings.TrimPrefix(path.Clean(p), "/")
	if rel == "" {
		return ".", nil
	}
	first, rest, _ := strings.Cut(rel, "/")
	if strings.EqualFold(first, recycle) {
		return path.Join(who.bin(), recycle, rest), nil
	}
	if neverShown(strings.TrimRight(first, ". ")) || s.hidden(rel) || s.short(rel) {
		return "", refuse(wire.NotFound, "%s", p)
	}
	return rel, nil
}

// hidden reports whether a path leads to one of the system folders by another
// name. Some disks have such names, like "PICCOL~1", and the owner can have made
// a link. The disk's keys are in our own folder, so nobody may get there.
func (s *Server) hidden(rel string) bool {
	if fi, err := s.root.Stat(rel); err == nil {
		if keys, err := s.root.Lstat(Keys); err == nil && os.SameFile(fi, keys) {
			return true
		}
	}
	for ; rel != "."; rel = path.Dir(rel) {
		if fi, err := s.root.Stat(rel); err == nil && slices.ContainsFunc(s.system, func(x fs.FileInfo) bool { return os.SameFile(x, fi) }) {
			return true
		}
	}
	return false
}

var shortName = regexp.MustCompile(`~[0-9]`)

// short reports whether something is asked for by a name such as "RECYCL~1",
// which older disks have for every file besides its real one. Nobody has such a
// name from us.
func (s *Server) short(rel string) bool {
	for ; rel != "."; rel = path.Dir(rel) {
		if !shortName.MatchString(path.Base(rel)) {
			continue
		}
		if _, err := s.root.Lstat(rel); err != nil {
			continue
		}
		if _, real := s.exact(rel); !real {
			return true
		}
	}
	return false
}

// sees says where a file is for somebody.
func (p person) sees(rel string) wire.Place {
	if inBin(rel) && !strings.HasPrefix(rel, p.bin()+"/") {
		return wire.Place{Away: true}
	}
	return wire.Place{Path: outside(rel)}
}

// outside turns a path on the disk back into the path people see.
func outside(rel string) string {
	if rel == "." {
		return "/"
	}
	if r, ok := strings.CutPrefix(rel, own+"/bins/"); ok {
		_, r, _ = strings.Cut(r, "/")
		return "/" + r
	}
	return "/" + rel
}

func inBin(rel string) bool { return strings.HasPrefix(rel, own+"/bins/") }

// systemFolders at the top of a disk are nobody's business.
var systemFolders = []string{own, "$recycle.bin", "recycler", "system volume information", "lost+found",
	"pagefile.sys", "hiberfil.sys", "swapfile.sys", "dumpstack.log.tmp",
	".trashes", ".spotlight-v100", ".fseventsd", ".temporaryitems", ".documentrevisions-v100"}

func neverShown(name string) bool {
	return slices.Contains(systemFolders, strings.ToLower(name)) || strings.HasPrefix(strings.ToLower(name), ".trash-")
}

func tucked(name string) bool {
	return name == ".DS_Store" || strings.HasPrefix(name, "._") || strings.EqualFold(name, "thumbs.db") || strings.EqualFold(name, "desktop.ini")
}

// version names a file's content. It changes when the size or the time changes.
func version(rel string, fi fs.FileInfo) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d\x00%d", rel, fi.Size(), fi.ModTime().UnixNano())
	return "f" + strings.ToLower(base32.StdEncoding.EncodeToString(h.Sum(nil)[:10]))
}

func (s *Server) entry(rel string, fi fs.FileInfo) wire.Entry {
	e := wire.Entry{Name: path.Base(rel), Dir: fi.IsDir(), MTime: fi.ModTime().UnixMilli(), Hidden: tucked(path.Base(rel))}
	if !e.Dir {
		e.Size = fi.Size()
	}
	if inBin(rel) {
		e.Added = true
	}
	if x, ok := s.notes.get(rel, fi); ok {
		e.Added, e.By, e.Ver = true, x.By, x.Ver
	}
	if !e.Dir && e.Ver == "" {
		e.Ver = version(rel, fi)
	}
	return s.shown(e)
}

// shown leaves out what people do not see with their link.
func (s *Server) shown(e wire.Entry) wire.Entry {
	if s.ReadOnly {
		e.Added, e.By = false, ""
	}
	return e
}

// statNow is stat for a request that changes nothing itself.
func (s *Server) statNow(rel string) (wire.Entry, error) {
	s.shape.RLock()
	defer s.shape.RUnlock()
	return s.stat(rel)
}

// stat describes one file or folder, including a file that is still arriving.
func (s *Server) stat(rel string) (wire.Entry, error) {
	fi, err := s.root.Stat(rel)
	if err != nil {
		if a := s.arrivals.at(rel); a != nil {
			return s.shown(a.entry()), nil
		}
		return wire.Entry{}, translate(err, outside(rel))
	}
	return s.entry(rel, fi), nil
}

type found struct {
	at string
	fi fs.FileInfo
}

// look reads a folder from the disk.
func (s *Server) look(rel string) (all []found, err error) {
	f, err := openDir(s.root, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil {
		s.watch.listed(rel, fi.ModTime()) // before reading, so nothing slips through
	}
	names, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	for _, d := range names {
		if rel == "." && neverShown(d.Name()) {
			continue
		}
		at := path.Join(rel, d.Name())
		var fi fs.FileInfo
		if d.Type()&fs.ModeSymlink != 0 {
			fi, err = s.root.Stat(at) // refuses links that lead off the disk
		} else {
			fi, err = d.Info()
		}
		if err == nil && (fi.IsDir() || fi.Mode().IsRegular()) {
			all = append(all, found{at, fi})
		}
	}
	return all, nil
}

// list describes one folder.
func (s *Server) list(who person, rel string) (wire.Listing, error) {
	out := wire.Listing{Path: outside(rel), Entries: []wire.Entry{}}
	// Reading a big folder can take seconds, so nobody waits for that. If
	// something changes meanwhile, it is read again, and then it is quick.
	was := s.steps.Load()
	all, err := s.look(rel)
	s.shape.RLock()
	defer s.shape.RUnlock()
	if s.steps.Load() != was {
		all, err = s.look(rel)
	}
	if err != nil {
		return out, translate(err, out.Path)
	}
	seen := make(map[string]bool, len(all))
	for _, x := range all {
		e := s.entry(x.at, x.fi)
		out.Entries = append(out.Entries, e)
		seen[e.Name] = true
	}
	for _, a := range s.arrivals.in(rel) {
		if e := s.shown(a.entry()); !seen[e.Name] {
			out.Entries = append(out.Entries, e)
			seen[e.Name] = true
		}
	}
	if rel == "." {
		if fi, err := s.root.Stat(path.Join(who.bin(), recycle)); err == nil {
			out.Entries = append(out.Entries, wire.Entry{Name: recycle, Dir: true, MTime: fi.ModTime().UnixMilli(), Added: true, Hidden: true})
		}
	}
	sort.Slice(out.Entries, func(i, j int) bool { return out.Entries[i].Name < out.Entries[j].Name })
	return out, nil
}

// allAdded checks that nothing inside a folder belongs to the owner. If the
// folder has just been moved, the notes still know its files by its older name.
func (s *Server) allAdded(rel, noted string) error {
	if inBin(noted) {
		return nil
	}
	return fs.WalkDir(s.root.FS(), rel, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		was := noted + p[len(rel):]
		if _, ok := s.notes.get(was, fi); !ok {
			return errOwners(was)
		}
		return nil
	})
}

func (s *Server) mkdir(who person, rel string) (wire.Entry, error) {
	none := wire.Entry{}
	if s.arrivals.at(rel) != nil {
		return none, refuse(wire.Exists, "%s", outside(rel))
	}
	if inBin(rel) {
		if err := s.root.MkdirAll(path.Dir(rel), 0o755); err != nil {
			return none, translate(err, outside(rel))
		}
		if err := s.root.Mkdir(rel, 0o755); err != nil {
			return none, translate(err, outside(rel))
		}
	} else {
		if _, err := s.root.Lstat(rel); err == nil {
			return none, refuse(wire.Exists, "%s", outside(rel))
		}
		c := change{To: rel, Note: &note{By: who.name, At: time.Now().UnixMilli(), Dir: true}}
		if err := s.do(c, true, func() error { return s.root.Mkdir(rel, 0o755) }, nil); err != nil {
			return none, translate(err, outside(rel))
		}
	}
	s.tell(path.Dir(rel))
	return s.stat(rel)
}

// setTime changes when an added file was last modified. Its content, and so its
// version, stays the same.
func (s *Server) setTime(who person, rel, ver string, ms int64) (wire.Entry, error) {
	none := wire.Entry{}
	fail := func(err error) (wire.Entry, error) { return none, translate(err, outside(rel)) }
	fi, err := s.root.Lstat(rel)
	if err != nil {
		return fail(err)
	}
	x, ok := s.notes.get(rel, fi)
	if !ok && !inBin(rel) {
		return none, errOwners(rel)
	}
	if ver != "" && !wire.Seen(ver, x.Ver) {
		return none, refuse(wire.Changed, "%s", outside(rel))
	}
	t := time.UnixMilli(ms)
	if !ok || x.Dir {
		err = s.root.Chtimes(rel, t, t)
	} else {
		err = s.retime(rel, x, t)
	}
	if err != nil {
		return fail(err)
	}
	if fi, err = s.root.Stat(rel); err != nil {
		return fail(err)
	}
	s.tell(path.Dir(rel))
	return s.entry(rel, fi), nil
}

func (s *Server) retime(rel string, x note, t time.Time) error {
	f, err := s.root.OpenFile(rel, toWrite, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !x.fits(fi) {
		return errOwners(rel)
	}
	soon := x
	soon.MT = t.UnixNano()
	no, err := s.notes.begin(change{To: rel, Note: &soon})
	if err != nil {
		return err
	}
	if err := s.safe.settle(); err != nil {
		s.notes.end(no, false, nil)
		return err
	}
	return s.carry(no, func() error {
		if err := setModified(f, t); err != nil {
			return err
		}
		fi, err := f.Stat()
		if err == nil {
			x.MT = fi.ModTime().UnixNano() // disks round it
		}
		return err
	}, &x, nil)
}

// remove deletes a file or an empty folder. ver is the version the other
// computer knows; a newer one from somebody else stays.
func (s *Server) remove(who person, rel, ver string, dir, quiet bool) error {
	if rel == "." {
		return refuse(wire.NotYours, "the disk itself")
	}
	fi, err := s.root.Lstat(rel)
	if all := s.arrivals.allAt(rel); len(all) > 0 && !dir {
		own := false
		ver = seenBelow(all, ver)
		for _, a := range all {
			if !wire.Seen(ver, a.ver()) {
				continue // a newer version of it, or another file
			}
			if a.device != who.device {
				if err == nil {
					continue // it does not take this place before it is complete
				}
				if s.arrivals.busy(who, rel) {
					return refuse(wire.Busy, "%s", outside(rel))
				}
			}
			own = true
			s.arrivals.deleted(a)
		}
		if err != nil {
			if !own {
				return refuse(wire.Changed, "%s", outside(rel))
			}
			s.vanished(rel, quiet)
			return nil
		}
	}
	if err != nil {
		return translate(err, outside(rel))
	}
	if fi.IsDir() != dir {
		return refuse(wire.Bad, "%s is a different kind", outside(rel))
	}
	x, ok := s.notes.get(rel, fi)
	if !ok && !inBin(rel) {
		return errOwners(rel)
	}
	if ok && !dir && !wire.Seen(ver, x.Ver) {
		return refuse(wire.Changed, "%s", outside(rel))
	}
	if dir && len(s.arrivals.in(rel)) > 0 {
		return refuse(wire.NotEmpty, "%s", outside(rel))
	}
	c := change{To: rel}
	act := func() error { return removeDir(s.root, rel) }
	switch {
	case dir:
	case inBin(rel) && !s.arrivals.needs(x.Ver):
		act = func() error { return s.root.Remove(rel) }
	default:
		// Somebody may be changing it on a computer that is not connected.
		if c.Aside, err = s.asideFor(rel, fi); err != nil {
			return translate(err, outside(rel))
		}
		act = func() error { return s.swap(c, mine(x, ok), nil) }
		defer s.purgeOlder()
	}
	if err := s.do(c, false, act, nil); err != nil {
		return translate(err, outside(rel))
	}
	s.vanished(rel, quiet)
	return nil
}

// mine is a note to compare a file with, or nil if there is none because it
// is in our own folder, where the owner has no files.
func mine(x note, ok bool) *note {
	if !ok {
		return nil
	}
	return &x
}

// vanished tells the others that a file has left its place. Many programs save
// a file by moving the older one away and the new one in. Nobody else needs to
// see it missing in between.
func (s *Server) vanished(rel string, quiet bool) {
	dir := path.Dir(rel)
	if !quiet {
		s.tell(dir)
		return
	}
	s.ours(dir)
	time.AfterFunc(400*time.Millisecond, func() { s.feed.tell(outside(dir)) })
}

// move renames a file or folder. seen names the versions of it that the
// computer asking knows, and over those of the file it replaces. If another
// one is in that place by now, nothing happens. again says that it asks once more,
// because it got no answer.
func (s *Server) move(who person, rel, to, seen, over string, replace, only, quiet, again bool) (wire.Entry, error) {
	none := wire.Entry{}
	if rel == "." || to == "." || to == rel || strings.HasPrefix(to, rel+"/") {
		return none, refuse(wire.Bad, "cannot move %s to %s", outside(rel), outside(to))
	}
	if inBin(to) {
		if err := s.root.MkdirAll(path.Dir(to), 0o755); err != nil {
			return none, translate(err, outside(to))
		}
	}
	fi, err := s.root.Lstat(rel)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return none, translate(err, outside(rel))
	}
	here := err == nil

	// The place it goes to must be free, or hold something that may be replaced.
	all := s.arrivals.allAt(to)
	over = seenBelow(all, over)
	replaced := slices.DeleteFunc(slices.Clone(all), func(a *arrival) bool { return !wire.Seen(over, a.ver()) })
	c := change{From: rel, To: to}
	var target *note
	there := ""
	if at, err := s.root.Lstat(to); err == nil {
		// Many disks do not tell capitals apart. There it can be the file itself
		// that is found under the other name.
		if !here || !strings.EqualFold(rel, to) || !os.SameFile(fi, at) {
			x, ok := s.notes.get(to, at)
			switch {
			case again && !here && len(s.arrivals.allAt(rel)) == 0 && ok && !at.IsDir() && wire.Seen(seen, x.Ver):
				return s.stat(to) // it has happened, and only our answer got lost
			case !ok && !inBin(to):
				return none, errOwners(to)
			case !replace || at.IsDir():
				return none, refuse(wire.Exists, "%s", outside(to))
			case !wire.Seen(over, x.Ver) && !inBin(to):
				return none, refuse(wire.Changed, "%s", outside(to))
			}
			there, target = x.Ver, mine(x, ok)
			if c.Aside, err = s.asideFor(to, at); err != nil {
				return none, translate(err, outside(to))
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return none, translate(err, outside(to))
	}
	if c.Aside == "" {
		if len(all) > 0 && !replace {
			return none, refuse(wire.Exists, "%s", outside(to))
		} else if len(all) > len(replaced) {
			return none, refuse(wire.Changed, "%s", outside(to))
		}
	}
	if busy(who, replaced) {
		return none, refuse(wire.Busy, "%s", outside(to))
	}

	moving := s.arrivals.allAt(rel)
	if !here && len(moving) == 0 {
		return none, refuse(wire.NotFound, "%s", outside(rel))
	}
	folder := here && fi.IsDir()
	only = (only || inBin(to)) && !inBin(rel) && !folder
	if only {
		// Only what was seen goes there. A newer version stays.
		seen = seenBelow(moving, seen)
		moving = slices.DeleteFunc(moving, func(a *arrival) bool { return !wire.Seen(seen, a.ver()) })
	}
	var source *note
	if here {
		x, ok := s.notes.get(rel, fi)
		if !ok && !inBin(rel) {
			return none, errOwners(rel)
		}
		if source = mine(x, ok); folder {
			if err := s.allAdded(rel, rel); err != nil {
				return none, translate(err, outside(rel))
			}
		} else if only {
			here = wire.Seen(seen, x.Ver)
		}
	}
	if !here && len(moving) == 0 {
		return none, refuse(wire.Newer, "%s", outside(rel))
	}
	if busy(who, moving) || folder && s.arrivals.busy(who, rel) {
		return none, refuse(wire.Busy, "%s", outside(rel))
	}

	var moved []*arrival
	then := func() {
		for _, a := range replaced {
			s.arrivals.deleted(a)
		}
		for _, a := range moving {
			s.arrivals.moveTo(a, to, there)
		}
		if moved = moving; folder {
			moved = append(moved, s.arrivals.moveBelow(rel, to)...)
		}
	}
	if here {
		act := func() error { return s.swap(c, target, source) }
		if c.Aside != "" {
			defer s.purgeOlder()
		}
		if err := s.do(c, true, act, then); err != nil {
			return none, translate(err, outside(to))
		}
	} else {
		s.shape.Lock()
		then()
		s.steps.Add(1)
		s.shape.Unlock()
	}
	for _, a := range moved {
		if err := s.arrivals.save(a, nil, true); err != nil {
			log.Printf("the new place of upload %s could not be noted: %v", a.id, err)
		}
	}
	s.vanished(rel, quiet)
	if path.Dir(rel) != path.Dir(to) {
		s.tell(path.Dir(to))
	}
	return s.stat(to)
}

// seenBelow adds what the files on their way that somebody has seen may
// replace: whoever deletes one of them deletes that too.
func seenBelow(all []*arrival, seen string) string {
	for _, a := range all {
		if wire.Seen(seen, a.ver()) {
			seen = wire.Both(a.known(), seen)
		}
	}
	return seen
}

func translate(err error, p string) error {
	var pr problem
	switch {
	case err == nil:
		return nil
	case errors.As(err, &pr):
		return pr
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR), strings.Contains(err.Error(), "path escapes"):
		return refuse(wire.NotFound, "%s", p)
	case isNotEmpty(err): // before the next one, which it would match too
		return refuse(wire.NotEmpty, "%s", p)
	case errors.Is(err, fs.ErrExist):
		return refuse(wire.Exists, "%s", p)
	case isFull(err):
		return refuse(wire.Full, "the disk is full")
	case errors.Is(err, syscall.ENAMETOOLONG):
		return refuse(wire.Long, "%s", p)
	}
	return refuse(wire.Broken, "%s: %v", p, err)
}

func atoi(s string, def int64) int64 {
	if s == "" {
		return def
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return def
	}
	return n
}
