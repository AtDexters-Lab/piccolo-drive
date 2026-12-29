package link

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// open is a file that programs on this computer have open. All that have opened
// the same one share it, whatever its name is by now. So what one of them writes
// is what the others read, and nothing that comes to the old name later has
// anything to do with it. Guarded by the outbox's mu.
type open struct {
	n     int    // how many have it open
	draft *Draft // while it is being written on this computer
	at    *Info  // otherwise what it is on the box; replaced when that changes, and nil if it never was there
}

func (o *Outbox) now(of *open) (*Draft, *Info) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return of.draft, of.at
}

func (o *Outbox) useLocked(of *open) *open {
	of.n++
	o.opens[of] = struct{}{}
	return of
}

func (o *Outbox) leave(of *open) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if of.n--; of.n == 0 {
		delete(o.opens, of)
	}
}

// openHere opens the file that is being written at p, if there is one.
func (o *Outbox) openHere(h *Handle, p string) *Draft {
	o.mu.Lock()
	defer o.mu.Unlock()
	x := o.drafts[fold(p)]
	if x != nil {
		h.of = o.useLocked(x.of)
		h.at = h.of.at
	}
	return x
}

// openThere opens a file on the box. It returns false if one that is being
// written here has come to its place this very moment.
func (o *Outbox) openThere(h *Handle, i Info) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.drafts[fold(i.Path)] != nil {
		return false
	}
	of := o.sameLocked(i.Path, i.Ver)
	if of == nil {
		of = &open{at: &i}
	}
	h.of = o.useLocked(of)
	h.at = of.at
	return true
}

// sameLocked finds what programs have open as this version of the file at p.
func (o *Outbox) sameLocked(p, ver string) *open {
	for of := range o.opens {
		if of.draft == nil && of.at != nil && fold(of.at.Path) == fold(p) && wire.SameSave(of.at.Ver, ver) {
			return of
		}
	}
	return nil
}

// fork starts a file at p from an older version of the one at was. What programs
// have open as that version goes along.
func (o *Outbox) fork(f *File, was, p, over string, replace bool) (*Draft, error) {
	o.mu.Lock()
	of, at := o.sameLocked(was, f.Ver), (*Info)(nil)
	if of != nil {
		at = of.at
	}
	o.mu.Unlock()
	if of == nil {
		of = &open{}
	}
	return o.make(of, at, p, f, over, replace)
}

// renamed has what programs have open go along with a file or folder that a
// program here has given another name on the box.
func (o *Outbox) renamed(from, to string, now wire.Entry) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for of := range o.opens {
		if of.draft != nil || of.at == nil {
			continue
		}
		p := of.at.Path
		if now.Dir && within(p, from) || !now.Dir && fold(p) == fold(from) && wire.SameSave(of.at.Ver, now.Ver) {
			i := *of.at
			i.Path = to + p[len(from):]
			i.Name = path.Base(i.Path)
			of.at = &i
		}
	}
}

// Handle is one open file, as one program sees it.
type Handle struct {
	d       *Disk
	class   int
	mayEdit bool
	of      *open
	begun   atomic.Bool  // the program has some of what is in there
	noEnd   atomic.Int32 // how often a scanner still gets only a moment for the end
	endAt   int64        // where it reads that
	late    time.Time    // when it had not come; both are set before noEnd

	mu     sync.Mutex
	closed bool
	name   string  // what the program calls it
	at     *Info   // of.at as we know it
	is     Info    // what the reader reads
	reader *Reader // when it is on the box
	read   bool
	over   string // the version the program knows
	mine   *Draft // when we count as one of its writers
}

func fileOf(p string, e wire.Entry) *File {
	return &File{Path: p, Ver: e.Ver, Size: e.Size, Arriving: e.Arriving, Growing: e.Growing}
}

// arriveWait is how long a program that wants to change a file waits for the
// rest of it to arrive from another computer.
var arriveWait = 2 * time.Second

// Open opens a file. class says who is asking: Waiting for a program somebody
// works with, Background for things like previews.
func (d *Disk) Open(ctx context.Context, p string, write bool, class int) (*Handle, error) {
	until := time.Now().Add(arriveWait)
	for try := 0; try < 5; try++ {
		h := &Handle{d: d, class: class, mayEdit: write, name: p}
		arriving, growing := false, false
		if x := d.O.openHere(h, p); x != nil {
			h.name = x.info().Path
			if !write {
				return h, nil
			}
			if arriving = !d.O.means(x, class); !arriving {
				if x.Join() {
					h.mine = x
					return h, nil
				}
				d.O.leave(h.of)
				continue // it was completed this very moment
			}
			d.O.leave(h.of)
		} else {
			real, e, err := d.T.Find(ctx, p)
			if err != nil {
				return nil, err
			}
			if e.Dir {
				return nil, &Refused{wire.Problem{Code: wire.Bad, Text: p + " is a folder"}}
			}
			if write && !e.Added {
				return nil, notYours(p)
			}
			if arriving, growing = write && e.Arriving, e.Growing; !arriving {
				h.name, h.is, h.over = real, Info{real, e}, e.Ver
				if class == wire.Waiting {
					h.over, _ = d.O.lastSeen(real, e)
				}
				if !d.O.openThere(h, h.is) {
					continue
				}
				// A program here may have renamed it before that. It tells the list
				// first, and then whoever has the file open.
				if now, there := d.T.Known(real); !there || !wire.SameSave(now.Ver, e.Ver) {
					d.O.leave(h.of)
					continue
				}
				h.reader = d.C.Open(fileOf(real, e), class)
				return h, nil
			}
		}
		// Nobody can change what is not there yet: until it is, the other computer
		// may still send it differently.
		if class != wire.Waiting || growing || time.Now().After(until) {
			return nil, busy(p)
		}
		time.Sleep(40 * time.Millisecond)
		try--
	}
	return nil, missing(p)
}

// free returns the place for a new file as it is really written, if there is
// nothing yet.
func (d *Disk) free(ctx context.Context, p string) (string, error) {
	if d.ReadOnly() {
		return "", notYours(p)
	}
	d.T.StillVacate(p)
	dir, name := path.Split(path.Clean(p))
	real, e, err := d.T.Find(ctx, path.Clean(dir))
	if err != nil {
		return "", err
	}
	if !e.Dir {
		return "", missing(dir)
	}
	p = path.Join(real, name)
	if !d.T.fits(name) {
		return "", tooLong(p)
	}
	if d.O.At(p) != nil {
		return "", exists(p)
	}
	if _, _, err := d.T.Find(ctx, p); err == nil {
		return "", exists(p)
	} else if !Is(err, wire.NotFound) {
		return "", err
	}
	return p, nil
}

// Create starts a new file.
func (d *Disk) Create(ctx context.Context, p string, class int) (*Handle, error) {
	p, err := d.free(ctx, p)
	if err != nil {
		return nil, err
	}
	x, err := d.O.Make(p, nil, d.O.meant(p, class), false)
	if err != nil {
		return nil, err
	}
	d.O.mu.Lock()
	defer d.O.mu.Unlock()
	return &Handle{d: d, class: class, mayEdit: true, name: p, of: d.O.useLocked(x.of), mine: x}, nil
}

// Close ends the use of a file. A changed file starts to go out now.
func (h *Handle) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	h.d.O.leave(h.of)
	if h.mine != nil {
		h.mine.Leave()
		h.mine.jot() // whatever happens to the app now, the program has done its part
		h.d.O.done("", h.mine.info().Path)
	}
	if h.reader != nil {
		h.reader.Close()
	}
}

// nowLocked says what the file is now: one on this computer, one on the box, or
// neither, if a program here was writing it and it was deleted.
func (h *Handle) nowLocked() (*Draft, *Reader) {
	x, at := h.d.O.now(h.of)
	if h.mine != nil && x != h.mine {
		return nil, nil
	}
	if x != nil {
		return x, nil
	}
	if at != h.at { // never nil: it is not taken back
		f := fileOf(at.Path, at.Entry)
		if h.reader != nil && at.Ver == h.at.Ver {
			// A program here has given it another name. The reader may have a
			// later version of it already.
			g := *h.reader.File()
			g.Path, f = at.Path, &g
			h.name, h.is.Path, h.is.Name = at.Path, at.Path, at.Name
		} else {
			// It was changed here, and that is on the box now. All that have it
			// open know that.
			h.is, h.over = *at, at.Ver
		}
		if h.at = at; h.reader == nil {
			h.reader = h.d.C.Open(f, h.class)
		} else {
			h.reader.Exchange(f)
		}
	}
	return nil, h.reader
}

// where says what to read from.
func (h *Handle) where() (*Draft, *Reader) {
	h.mu.Lock()
	defer h.mu.Unlock()
	x, r := h.nowLocked()
	if h.class != wire.Waiting {
		return x, r
	}
	if x != nil {
		x.readAs(h.name)
	} else if r != nil {
		if f := r.File(); !h.read || h.over != f.Ver && wire.SameSave(h.over, f.Ver) {
			h.over = f.Ver
			if fold(f.Path) == fold(h.name) {
				h.d.O.saw(f.Path, f)
			}
		}
		h.read = true
	}
	return x, r
}

// turn goes on with another version than f, or with more of the same, unless
// that has happened already.
func (h *Handle) turn(f *File, i Info) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reader.File() == f {
		h.is = i
		h.reader.Exchange(fileOf(i.Path, i.Entry))
	}
}

// Info describes the open file as it is now.
func (h *Handle) Info(ctx context.Context) (Info, error) {
	h.mu.Lock()
	x, r := h.nowLocked()
	is, name := h.is, h.name
	h.mu.Unlock()
	if x != nil {
		return x.info(), nil
	}
	if r == nil {
		return Info{}, missing(name)
	}
	if real, e, err := h.d.T.Find(ctx, is.Path); err == nil && wire.SameSave(e.Ver, is.Ver) {
		return Info{real, e}, nil
	}
	return is, nil // something else is there now, or nothing
}

// Prepare gets here what a virus scanner reads. Windows lets one look at a file
// after we have opened it, and before the program gets it. It looks at two files
// at a time, so if it had to wait for the box, everything else on this computer
// would have to wait for it. What it wants was seen in Windows 11: the first 64 KB
// of a film, also the last ones of most other files, and all of a program.
//
// This is as patient as a read, so it outlasts a short break of the line. But
// Windows renames nothing while something is being opened. So it comes before
// everything else, and it does not wait for a box that has been away for longer,
// or for a sender who may have gone. If only the end is missing then, the program
// gets the file, and the scanner gets no more than a moment for it.
func (h *Handle) Prepare(ctx context.Context) error {
	h.mu.Lock()
	x, r := h.nowLocked()
	h.mu.Unlock()
	var f *File
	var p string
	var size, end int64
	var arriving bool
	var read func(context.Context, []byte, int64) (int, error)
	switch {
	case x != nil && x.changes():
		i := x.info()
		p, size, read = i.Path, i.Size, x.ReadAt
	case r != nil:
		f = r.File()
		p, size, arriving = f.Path, f.Size, f.Arriving
		read = func(ctx context.Context, b []byte, off int64) (int, error) { return h.d.C.Read(ctx, f, b, off) }
	default:
		return nil // it is on this computer
	}
	if !film(p) && size > scanned {
		end = max(scanned, size-scanned)
	}
	limit := Patience
	switch {
	case h.d.T.away() > Patience:
		limit = 2 * time.Second
	case arriving:
		limit = startWait
	case f != nil && end > 0:
		h.d.C.Ahead(f, end/blockSize, (size-1)/blockSize+1, wire.Waiting, nil) // both at once
	}
	now, cancel := context.WithTimeout(ctx, limit)
	defer cancel() // then nobody asks for what has not come
	if _, err := read(now, make([]byte, min(scanned, size)), 0); err != nil && now.Err() != nil {
		if arriving && h.d.T.Live() {
			return busy(p)
		}
		return context.Cause(now)
	} // whoever reads it gets to see anything else that is wrong
	if end == 0 {
		return nil
	}
	if arriving {
		now, cancel = context.WithTimeout(ctx, endWait)
		defer cancel()
	}
	if _, err := read(now, make([]byte, size-end), end); err != nil && now.Err() != nil {
		const page = 4096
		h.endAt, h.late = (size+page-1)/page*page-scanned, time.Now()
		h.noEnd.Store(2) // it tries twice, and then lets the program have the file
	}
	return nil
}

// While a file is still arriving, whoever sends it may have gone, or have 2 MB on
// a slow line before the part we need.
var (
	startWait = 10 * time.Second // for its beginning
	endWait   = 2 * time.Second  // and then for its end
)

// scanned is how much a virus scanner reads at once. It does that right after a
// file was opened, unless Windows knows the file already.
const (
	scanned  = 64 << 10
	scanWait = 10 * time.Second
)

// film reports whether p is something of which no scanner reads the end.
func film(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".mov", ".mp4", ".m4v", ".m4a", ".cr3":
		return true
	}
	return false
}

func (h *Handle) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if h.noEnd.Load() > 0 && off == h.endAt && len(p) == scanned && time.Since(h.late) < scanWait && h.noEnd.Add(-1) >= 0 {
		// It may have come meanwhile. The program itself can wait for it.
		now, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		ctx = now
	}
	for try := 0; ; try++ {
		x, r := h.where()
		if x != nil {
			n, err := x.ReadAt(ctx, p, off)
			if errors.Is(err, os.ErrClosed) && try < 5 {
				continue // it was completed this very moment
			}
			if n > 0 {
				h.begun.Store(true)
			}
			return n, err
		}
		if r == nil {
			_, err := h.Info(ctx)
			return 0, err
		}
		f := r.File()
		if f.Arriving {
			// It may be complete by now, or a part has changed since.
			if e, ok := h.d.T.Known(f.Path); ok && wire.SameSave(e.Ver, f.Ver) && *fileOf(f.Path, e) != *f {
				h.turn(f, Info{f.Path, e})
				f = r.File()
			}
		}
		if f.Growing && off+int64(len(p)) > f.Size {
			h.refresh(ctx, r, false)
			f = r.File()
		}
		n, err := r.ReadAt(ctx, p, off)
		if (Is(err, wire.Changed) || Is(err, wire.NotFound)) && try < 3 && h.refresh(ctx, r, true) {
			continue
		}
		if n > 0 {
			h.begun.Store(true)
		}
		return n, err
	}
}

// refresh looks for a newer version of the file and reports whether there is
// one. sure says that there must be: the box said so, but has perhaps not sent
// us the news about the folder yet. If somebody has put another file in its
// place, a program that has begun to read the first one cannot go on in that.
func (h *Handle) refresh(ctx context.Context, r *Reader, sure bool) bool {
	f := r.File()
	for try := 0; ; try++ {
		real, e, err := h.d.T.Find(ctx, f.Path)
		if err != nil || e.Dir {
			return false
		}
		if e.Ver != f.Ver || e.Size != f.Size || e.Growing != f.Growing {
			if h.begun.Load() && !wire.SameSave(e.Ver, f.Ver) {
				return false
			}
			h.turn(f, Info{real, e})
			return true
		}
		if !sure || try == 3 {
			return false
		}
		time.Sleep(time.Duration(try) * 20 * time.Millisecond)
		h.d.T.Renew(ctx, path.Dir(real))
	}
}

// own makes sure that this program writes to a file on this computer.
func (h *Handle) own() (*Draft, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for range 5 {
		x, r := h.nowLocked()
		switch {
		case x == nil && r == nil:
			return nil, missing(h.name)
		case x != nil && x == h.mine:
			return x, nil
		case !h.mayEdit:
			return nil, notYours(h.name)
		case x != nil:
			if x.Join() {
				h.mine = x
				return x, nil
			}
			continue // it was completed this very moment
		}
		f := r.File()
		if f.Arriving {
			return nil, busy(f.Path) // somebody has replaced it since it was opened
		}
		x, err := h.d.O.change(h.of, h.at, f, cmp.Or(h.over, f.Ver))
		if err == errTurned {
			continue
		}
		if Is(err, wire.Exists) {
			return nil, busy(f.Path) // that is another file
		}
		if err != nil {
			return nil, err
		}
		h.mine = x
		if _, there := h.d.T.Known(h.at.Path); !there {
			h.d.O.elsewhere("", h.at.Path) // somebody has deleted it since, and now it is there again
		}
		return x, nil
	}
	return nil, busy(h.name)
}

func (h *Handle) WriteAt(ctx context.Context, p []byte, off int64) (int, error) {
	h.d.O.wrote.Store(time.Now().UnixNano())
	x, err := h.own()
	if err == nil {
		err = h.d.room.take(ctx, x, int64(len(p)))
	}
	if err != nil {
		return 0, err
	}
	return x.WriteAt(p, off)
}

func (h *Handle) Truncate(ctx context.Context, size int64) error {
	i, err := h.Info(ctx)
	if err == nil && i.Size == size {
		return nil
	}
	x, err := h.own()
	if err != nil {
		return err
	}
	if size > i.Size && !h.d.room.could(x, size-i.Size) {
		return ErrFull // better now than after an hour of copying
	}
	return x.Truncate(size)
}

// SetTime changes when it was last modified.
func (h *Handle) SetTime(ctx context.Context, ms int64) error {
	for range 5 {
		if x, _ := h.d.O.now(h.of); x != nil {
			if x.SetTime(ms) {
				return nil
			}
			continue // it was completed this very moment
		}
		i, err := h.Info(ctx)
		if err != nil {
			return err
		}
		if !i.Added {
			return notYours(i.Path)
		}
		if i.MTime == ms {
			return nil
		}
		e, err := h.d.R.SetTime(ctx, i.Path, i.Ver, ms)
		switch {
		case err == nil:
			h.d.T.Put(path.Dir(i.Path), e)
		case Is(err, wire.Changed) || Is(err, wire.NotFound):
			return nil // it is not there any more, and nobody asks how old it was
		}
		return err
	}
	return busy(h.name)
}

// Class says who has opened it, as in Open.
func (h *Handle) Class() int { return h.class }

// Sync makes what was written safe on this computer.
func (h *Handle) Sync() error {
	if x, _ := h.d.O.now(h.of); x != nil {
		return x.note(flushed)
	}
	return nil
}
