package share

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Everything that changes on the disk goes through this file. The owner may be
// working on the same disk at the same moment, and the power can go at any
// time. So each change
//
//   - is written down before it happens (see notes),
//   - never replaces or deletes anything: what is in the way goes aside, and is
//     looked at once more there, and
//   - is answered only when a power cut cannot undo it any more.

// inTurn runs something that changes the disk, after all others.
func (s *Server) inTurn(f func() error) error {
	s.turn.Lock()
	err := errStopping
	if s.ctx.Err() == nil {
		err = f()
	}
	later := s.later
	s.later = nil
	s.turn.Unlock()
	for _, f := range later {
		f()
	}
	return err
}

// changing is inTurn for a request whose answer waits until the disk has it.
func (s *Server) changing(f func() error) error {
	if err := s.inTurn(f); err != nil {
		return err
	}
	return s.safe.settle()
}

// errStopping ends a request without an answer, so the other computer asks
// again until the box is back.
var errStopping = errors.New("the box is being switched off")

// do makes one change. act does it on the disk, or returns an error and leaves
// everything as it was. then follows at once, before anybody can look. sure
// says that after a power cut nobody could tell what has happened unless it was
// written down before. The caller holds turn.
func (s *Server) do(c change, sure bool, act func() error, then func()) error {
	no, err := s.notes.begin(c)
	if err != nil {
		return err
	}
	if sure {
		if err := s.safe.settle(); err != nil {
			s.notes.end(no, false, nil)
			return err
		}
	}
	return s.carry(no, act, nil, then)
}

// carry makes a change that is written down already. now is the note about
// what is there afterwards, if only act knows that exactly.
func (s *Server) carry(no int64, act func() error, now *note, then func()) error {
	s.shape.Lock()
	defer s.shape.Unlock()
	defer s.steps.Add(1)
	err := act()
	s.notes.end(no, err == nil, now)
	if err == nil && then != nil {
		then()
	}
	return err
}

// swap puts what is at c.To aside and c.From in its place. old and moving are
// the notes about them; if one of them turns out to be something else, because
// the owner has put it there this very moment, everything goes back.
func (s *Server) swap(c change, old, moving *note) error {
	if c.Aside != "" {
		if err := s.take(c.To, c.Aside, old); err != nil {
			return err
		}
	}
	if c.From == "" {
		return nil
	}
	err := s.put(c.From, c.To, moving)
	if err != nil && c.Aside != "" {
		s.back(c)
	}
	return err
}

func (s *Server) back(c change) {
	if err := renameFree(s.root, c.Aside, c.To); err != nil {
		log.Printf("the older version of %s stays in %s: %v", c.To, c.Aside, err)
	}
}

// take moves a file out of its place.
func (s *Server) take(rel, aside string, x *note) error {
	if err := renameFree(s.root, rel, aside); err != nil {
		return err
	}
	if x == nil {
		return nil
	}
	if fi, err := s.root.Lstat(aside); err == nil && x.fits(fi) {
		return nil
	}
	s.back(change{To: rel, Aside: aside})
	return errOwners(rel)
}

// stopover is where a file is for a moment while it leaves its place. Every
// place has its own, so after a crash it is clear where the file belongs.
func stopover(from string) string {
	x := sha256.Sum256([]byte(from))
	return own + "/moving-" + hex.EncodeToString(x[:10])
}

// put moves a file or folder to a free place. x is the note about it, or nil
// if it comes from our own folder.
//
// The owner may save something in either place at this very moment. So a file
// is looked at in between, where nobody else can change anything. Once it is in
// its new place nobody looks at it any more: another one that is there by then
// is the owner's, and stays.
func (s *Server) put(from, to string, x *note) error {
	at := to
	if x != nil && !x.Dir || strings.EqualFold(from, to) {
		at = stopover(from) // many disks also change capitals only this way
	}
	err := renameFree(s.root, from, at)
	if err == nil {
		if err = s.isStill(at, from, x); err == nil && at != to {
			err = renameFree(s.root, at, to)
		}
		if err != nil {
			s.home(at, from)
		}
	}
	if errors.Is(err, fs.ErrExist) {
		return errOwners(to)
	}
	return err
}

// isStill reports whether what has just left a place is what the note about
// that place says.
func (s *Server) isStill(at, from string, x *note) error {
	if x == nil {
		return nil
	}
	fi, err := s.root.Lstat(at)
	switch {
	case err != nil:
		return err
	case !x.fits(fi):
		return errOwners(from)
	case x.Dir:
		return s.allAdded(at, from)
	}
	return nil
}

// home brings back what has left its place for nothing.
func (s *Server) home(at, from string) {
	err := renameFree(s.root, at, from)
	if err == nil {
		return
	}
	log.Printf("%s could not be moved back to %s: %v", at, from, err)
	if at != stopover(from) {
		return
	}
	// The owner has put something else there.
	fi, err := s.root.Lstat(at)
	if err != nil {
		return
	}
	if to, err := s.asideFor(from, fi); err == nil && renameFree(s.root, at, to) == nil {
		log.Printf("it is kept as %s", to)
	}
}

// folder makes a folder again that the owner has deleted while a file was on
// its way there.
func (s *Server) folder(by, rel string) error {
	if _, err := s.root.Stat(rel); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if inBin(rel) {
		return s.root.MkdirAll(rel, 0o755)
	}
	if err := s.folder(by, path.Dir(rel)); err != nil {
		return err
	}
	x := &note{By: by, At: time.Now().UnixMilli(), Dir: true}
	return s.do(change{To: rel, Note: x}, true, func() error { return s.root.Mkdir(rel, 0o755) }, nil)
}

func errOwners(rel string) error {
	return refuse(wire.NotYours, "%s belongs to the owner of the disk", outside(rel))
}

// settleOld finds out from the disk what became of changes that were under way
// when the program ended, and completes or undoes what is half done.
func (s *Server) settleOld() {
	nos, all := s.notes.open()
	for _, no := range nos {
		c := all[no]
		happened, now := s.happened(c)
		log.Printf("the program ended while %s was changing; it has happened: %v", outside(c.To), happened)
		s.notes.end(no, happened, now)
	}
}

func (s *Server) happened(c change) (yes bool, now *note) {
	if c.From != "" {
		if _, err := s.root.Lstat(stopover(c.From)); err == nil {
			s.home(stopover(c.From), c.From)
		}
	}
	at, there := s.exact(c.To)
	if c.Aside != "" && !there {
		old, known := s.notes.about(c.To)
		aside, kept := s.exact(c.Aside)
		if kept && known && (c.From != "" || !old.fits(aside)) {
			s.back(c) // the new one has not come yet, or it was the owner's
			return false, nil
		}
	}
	switch {
	case c.From != "":
		if _, still := s.exact(c.From); still {
			return false, nil
		}
		return there && (c.Note == nil || c.Note.fits(at)), nil
	case c.Note == nil:
		return !there, nil
	case !there || c.Note.Dir != at.IsDir():
		return false, nil
	case c.Note.Dir:
		return true, nil
	}
	// The time of a file was being set. Disks round it differently.
	x := *c.Note
	if d := time.Duration(at.ModTime().UnixNano() - x.MT); at.Size() != x.Size || d.Abs() > 2*time.Second {
		return false, nil
	}
	x.MT = at.ModTime().UnixNano()
	return true, &x
}

// exact looks for a file under exactly this name. Many disks also find it
// under others that differ in capitals.
func (s *Server) exact(rel string) (fs.FileInfo, bool) {
	fi, err := s.root.Lstat(rel)
	if err != nil {
		return nil, false
	}
	d, err := openDir(s.root, path.Dir(rel))
	if err != nil {
		return nil, false
	}
	defer d.Close()
	names, _ := d.Readdirnames(-1)
	return fi, slices.Contains(names, path.Base(rel))
}
