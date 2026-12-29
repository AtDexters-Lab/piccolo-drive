package link

import (
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/ranges"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// ErrNotHere says that this computer does not have all of a file.
var ErrNotHere = errors.New("this file is not on this computer")

var (
	errWritten = errors.New("a program is still writing this file")
	errUnheard = errors.New("the box has not said yet what it has of this file")
)

// Where says what is at p. If that has to stay on this computer, the box is asked
// where it is now, because somebody else may have moved it.
func (d *Disk) Where(ctx context.Context, p string) (Info, error) {
	i, err := d.Stat(ctx, p)
	ver := d.C.staying(p)
	id := wire.UploadOf(ver)
	if id == "" || err == nil && i.Ver == "" { // without a version, it is on its way
		return i, err
	}
	a, no := d.R.Arrived(ctx, id, d.O.count.Add(1))
	switch {
	case no == nil && a.Landed != nil && a.Path != "":
		if a.Path != p {
			d.C.moved(p, a.Path, a.Landed.Ver)
		}
		return Info{a.Path, *a.Landed}, nil
	case no == nil || Is(no, wire.NotFound) || Is(no, wire.Gone):
		return Info{}, missing(p) // it was deleted or replaced
	case err == nil && wire.SameSave(i.Ver, ver):
		return i, nil // without the box, what we know is the best we have
	}
	return Info{}, no
}

// Here opens what is at p, see Where, if all of it is on this computer. Reading it
// never uses the line, and nobody notices: the file can be renamed, changed and
// deleted meanwhile.
func (d *Disk) Here(ctx context.Context, p string) (*os.File, Info, error) {
	for range 5 {
		i, err := d.Where(ctx, p)
		if err != nil {
			return nil, i, err
		}
		var name string
		if x := d.O.At(i.Path); x != nil {
			name, i, err = x.whole()
		} else if i.Ver == "" {
			continue // it was completed this very moment
		} else {
			name, err = d.C.whole(i.Ver)
		}
		if err != nil {
			return nil, i, err
		}
		f, err := openLoosely(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue // the same, or it was dropped
		}
		if err != nil {
			return nil, i, err
		}
		if fi, err := f.Stat(); err != nil || fi.Size() != i.Size {
			f.Close()
			return nil, i, ErrNotHere
		}
		return f, i, nil
	}
	return nil, Info{}, ErrNotHere
}

// Upload names the upload that has brought what Here or Where has found, or that is
// going to. It is empty if the owner of the disk has put it there.
func (d *Disk) Upload(i Info) string {
	if x := d.O.At(i.Path); x != nil && i.Ver == "" {
		x.mu.Lock()
		defer x.mu.Unlock()
		return x.id
	}
	return wire.UploadOf(cmp.Or(i.Ver, d.C.staying(i.Path))) // it can have arrived meanwhile
}

// whole returns the name of the file on this computer that has all of the draft.
func (d *Draft) whole() (string, Info, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	i := Info{d.path, d.entryLocked()}
	if d.writers > 0 {
		return "", i, errWritten
	}
	if d.found {
		return "", i, errUnheard
	}
	// After a power cut there can be something where no program has written.
	if gaps := len(d.dirty.Gaps(0, d.size)) > 0; d.f == nil || gaps && (d.stale || d.base != nil && d.keep > 0) {
		return "", i, ErrNotHere
	}
	return filepath.Join(d.o.dir, d.file+".data"), i, nil
}

func (c *Cache) whole(ver string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if l := c.locals[ver]; l != nil && ver != "" {
		return l.name, nil
	}
	return "", ErrNotHere
}

// Stay says whether the file that a program here has saved at p has to stay on
// this computer after it was sent, until that is taken back. It does so when it
// is moved, and also over the next start, but it goes when there is no room.
// Stay returns false if the file does not stay, or is not here.
func (d *Disk) Stay(p string, on bool) bool {
	ver := ""
	if x := d.O.At(p); (x == nil || !x.stays(on)) && on {
		e, _, known := d.T.Now(p)
		if ver = e.Ver; !known { // the folder is just being read again
			ver = d.O.sawAt(p)
		}
		if _, err := d.C.whole(ver); ver == "" || err != nil && x == nil {
			return false
		}
	}
	d.C.stay(p, ver) // of a file that is on its way, no older version has to
	d.C.fewer()
	return on
}

// sawAt returns the version that programs here read or wrote at p last.
func (o *Outbox) sawAt(p string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if f := o.seen[fold(p)]; f != nil {
		return f.Ver
	}
	return ""
}

// stays is for a file on its way. It returns false if that is over.
func (d *Draft) stays(on bool) bool {
	d.mu.Lock()
	was, over := d.stay, d.landed || d.gone
	d.stay = on
	d.mu.Unlock()
	if was != on && !over {
		d.note(quick)
	}
	return !over
}

// Staying names the files that have to stay.
func (d *Disk) Staying() (all []string) {
	d.O.mu.Lock()
	for _, x := range d.O.drafts {
		x.mu.Lock()
		if x.stay {
			all = append(all, x.path)
		}
		x.mu.Unlock()
	}
	d.O.mu.Unlock()
	d.C.mu.Lock()
	for _, x := range d.C.stays {
		all = append(all, x.Path)
	}
	d.C.mu.Unlock()
	slices.Sort(all)
	return slices.Compact(all)
}

// StayNone says that no file has to stay any more.
func (d *Disk) StayNone() {
	for _, p := range d.Staying() {
		d.Stay(p, false)
	}
}

// Follow calls f when a program here has closed a file that it wrote, with "" and
// the file, and when one has moved a file or folder, or somebody else one that is
// still on its way.
func (o *Outbox) Follow(f func(from, to string)) {
	o.mu.Lock()
	o.follow = f
	o.mu.Unlock()
}

func (o *Outbox) done(from, to string) {
	o.say(func() {
		o.mu.Lock()
		f := o.follow
		o.mu.Unlock()
		if f != nil {
			f(from, to)
		}
	})
}

// Quiet is how long ago programs here have last written something.
func (o *Outbox) Quiet() time.Duration { return time.Since(time.Unix(0, o.wrote.Load())) }

// Save puts a finished file of this computer at p, if there is nothing yet, and
// makes the folder for it. It is moved there, so nobody ever finds a part of it.
func (d *Disk) Save(ctx context.Context, p, name string) error {
	dir := path.Dir(path.Clean(p))
	if _, err := d.Stat(ctx, dir); Is(err, wire.NotFound) {
		if err = d.Mkdir(ctx, dir); err != nil && !Is(err, wire.Exists) {
			return err
		}
		d.O.elsewhere("", dir) // no program knows that it is there now
	}
	// A folder that gets another name here takes along what is in it by then. So
	// we look for this one while none can.
	if err := d.renaming.within(ctx); err != nil {
		return err
	}
	defer d.renaming.Unlock()
	p, err := d.free(ctx, p)
	if err == nil {
		err = d.O.bring(p, name)
	}
	if err != nil {
		return err
	}
	d.O.elsewhere("", p)
	return nil
}

// bring makes a finished file of this computer one that is on its way to p. If
// that cannot be, it stays where it was.
func (o *Outbox) bring(p, name string) error {
	id := newID()
	data := filepath.Join(o.dir, id+".data")
	if err := os.Rename(name, data); err != nil {
		return err
	}
	var size int64
	f, err := patiently(time.Now().Add(2*time.Second), func() (f *os.File, err error) {
		if f, err = os.OpenFile(data, os.O_RDWR, 0o600); err != nil {
			return nil, err
		}
		if size, err = f.Seek(0, io.SeekEnd); err != nil {
			f.Close()
		}
		return f, err
	})
	if err != nil {
		os.Rename(data, name)
		return err
	}
	d := o.blank(id, p, f, &open{})
	if d.size, d.high, d.end = size, size, size; size > 0 {
		d.dirty = ranges.Ranges{{0, size}}
	}
	d.allPendingLocked()
	o.mu.Lock()
	if o.drafts[fold(p)] != nil {
		err = exists(p)
	} else {
		o.putLocked(d, fold(p))
	}
	o.mu.Unlock()
	if err != nil {
		f.Close()
		os.Rename(data, name)
		return err
	}
	d.note(flushed) // if that fails, run tries again
	o.wg.Add(1)
	go d.run()
	return nil
}
