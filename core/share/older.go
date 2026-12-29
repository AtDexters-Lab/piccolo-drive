package share

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// When a file added through a link is replaced by a newer version or deleted,
// the older one is kept for a while: two people may have worked on it at the
// same time, and a program may still be reading it.
const (
	olderDir  = own + "/older"
	keepOlder = 30 * 24 * time.Hour

	// Small copies of films that our app has made go into a folder of their own each day.
	// They can be made again, so they are the first to go when all this takes too much room.
	aside = "-small"
)

// Only tests change these.
var (
	mostOlder = 20_000 // files
	space     = diskSpace
)

var goodVer = regexp.MustCompile(`^[uf][a-z0-9]{10,40}(-[0-9]+)?$`)

// asideFor says where a file is kept that is about to be replaced or deleted.
func (s *Server) asideFor(rel string, fi fs.FileInfo) (string, error) {
	day := olderDir + "/" + time.Now().UTC().Format(time.DateOnly)
	if isProxy(path.Base(path.Dir(rel))) {
		if c, ok := s.copyAt(rel); ok && c.ours {
			day += aside
		}
	}
	if err := s.root.MkdirAll(day, 0o755); err != nil {
		return "", err
	}
	to := day + "/" + s.entry(rel, fi).Ver
	if err := s.root.Remove(to); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return to, nil
}

// openVersion finds one version of a file: in its place, moved, or replaced.
// It returns which version it found, which can be a later one of the same
// upload.
func (s *Server) openVersion(rel, ver string) (_ *os.File, _ string, _ fs.FileInfo, now string, _ error) {
	if at := s.notes.find(wire.UploadOf(ver)); at != "" {
		rel = at
	}
	f, err := s.root.OpenFile(rel, toRead, 0)
	if err == nil {
		fi, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, rel, nil, "", err
		}
		if now = s.entry(rel, fi).Ver; ver == "" || !fi.Mode().IsRegular() || wire.SameSave(now, ver) {
			return f, rel, fi, now, nil
		}
		f.Close()
	}
	if ver == "" || !goodVer.MatchString(ver) {
		return nil, rel, nil, "", err
	}
	for _, day := range s.olderDays() {
		name := s.keptAs(day, ver)
		old, e := s.root.OpenFile(name, toRead, 0)
		if e != nil {
			continue
		}
		fi, e := old.Stat()
		if e != nil {
			old.Close()
			return nil, rel, nil, "", e
		}
		return old, rel, fi, path.Base(name), nil
	}
	return nil, rel, nil, "", err // without an error: the file is there, in another version
}

// keptAs returns the file in which a version was kept on a day.
func (s *Server) keptAs(day, ver string) string {
	name := olderDir + "/" + day + "/" + ver
	id := wire.UploadOf(ver)
	if _, err := s.root.Stat(name); err == nil || id == "" {
		return name
	}
	d, err := s.root.Open(olderDir + "/" + day)
	if err != nil {
		return name
	}
	defer d.Close()
	all, _ := d.Readdirnames(-1)
	for _, x := range all {
		if wire.UploadOf(x) == id {
			return olderDir + "/" + day + "/" + x
		}
	}
	return name
}

// olderDays lists the days we kept something from, oldest first.
func (s *Server) olderDays() []string {
	d, err := s.root.Open(olderDir)
	if err != nil {
		return nil
	}
	defer d.Close()
	days, _ := d.Readdirnames(-1)
	slices.Sort(days)
	return days
}

// purgeOlder makes room some time soon: old versions may take a tenth of what
// is free. Where versions can have most of their content in common, their size
// says little, so there they stay as long as a tenth of the disk is free.
func (s *Server) purgeOlder() {
	if s.purging.Swap(true) {
		return
	}
	s.purge.Store(time.AfterFunc(purgePause, func() {
		s.purging.Store(false)
		s.purgeNow()
	}))
}

var purgePause = 20 * time.Second

func (s *Server) purgeNow() {
	type kept struct {
		name string
		size int64
	}
	var all, first []kept
	var sum int64
	last := time.Now().Add(-keepOlder).UTC().Format(time.DateOnly)
	for _, day := range s.olderDays() {
		if day < last {
			s.inTurn(func() error { return s.root.RemoveAll(olderDir + "/" + day) })
			continue
		}
		d, err := s.root.Open(olderDir + "/" + day)
		if err != nil {
			continue
		}
		files, _ := d.ReadDir(-1)
		d.Close()
		to := &all
		if strings.HasSuffix(day, aside) {
			to = &first
		}
		for _, x := range files {
			if fi, err := x.Info(); err == nil {
				*to = append(*to, kept{olderDir + "/" + day + "/" + x.Name(), fi.Size()})
				sum += fi.Size()
			}
		}
	}
	all = append(first, all...)
	size, free := space(s.dir)
	limit := (free + sum) / 10
	if s.shares && free > size/10 {
		limit = math.MaxInt64
	}
	for ; (sum > limit || len(all) > mostOlder) && len(all) > 0 && s.ctx.Err() == nil; all = all[1:] {
		// In turn, because somebody may be taking one of them back this moment.
		if x := all[0]; s.inTurn(func() error {
			if s.arrivals.needs(path.Base(x.name)) {
				return fs.ErrExist
			}
			return s.root.Remove(x.name)
		}) == nil {
			sum -= x.size
		}
	}
}
