package link

import (
	"context"
	"errors"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Disk is a disk behind a link, the way programs on this computer see it.
type Disk struct {
	R *Remote
	T *Tree
	C *Cache
	O *Outbox

	cancel   context.CancelFunc
	straight chan struct{} // closed when nothing goes straight to the box any more
	room     *room
	renaming lock // so nobody waits for two files in different orders
}

// Info describes one file or folder.
type Info struct {
	Path string // as it is really written
	wire.Entry
}

// ReadOnly reports whether nothing can be added to the disk with this link.
func (d *Disk) ReadOnly() bool { return d.T.Hello().ReadOnly }

// Mine reports whether it may be changed and deleted.
func (i Info) Mine() bool { return i.Added }

// InUse asks the box whether a program on another computer is writing a file
// right now.
func (d *Disk) InUse(ctx context.Context, p string) bool {
	e, err := d.R.Stat(ctx, p)
	return err == nil && e.Busy
}

// Options are about this computer.
type Options struct {
	Keep int64        // how much of its disk may be used for what was read, in bytes
	Free func() int64 // how much is left on it; nil if that does not matter
	Run  string       // names the time since it was started; "" to find that out here
}

// Connect opens the disk behind a link. home is a folder on this computer for
// what has to be remembered.
func Connect(link, me, device, home string, o Options) (*Disk, error) {
	r, err := Dial(link, me, device)
	if err != nil {
		return nil, err
	}
	run := o.Run
	if run == "" {
		run = runID()
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &Disk{R: r, T: NewTree(r), cancel: cancel, renaming: newLock(), straight: make(chan struct{})}
	if err := d.T.Start(ctx); err != nil {
		cancel()
		return nil, err
	}
	id := d.T.Hello().DiskID
	if d.C, err = OpenCache(r, filepath.Join(home, id, "parts"), o.Keep, run); err != nil {
		cancel()
		return nil, err
	}
	if d.O, err = OpenOutbox(ctx, r, d.T, d.C, filepath.Join(home, id, "sending"), me, run); err != nil {
		cancel()
		d.C.Close()
		return nil, err
	}
	d.room = &room{free: o.Free, c: d.C, o: d.O}
	go d.room.watch(ctx)
	go func() {
		defer close(d.straight)
		r.line.Keep(ctx, func() []string { return d.T.Hello().Lookup })
	}()
	return d, nil
}

// Straight says whether we go straight to the box now, past the relay.
func (d *Disk) Straight() bool { return d.R.line.Straight() }

// Fits reports whether n more bytes can be written without waiting for room on
// this computer.
func (d *Disk) Fits(n int) bool { return d.room.now() >= int64(n) }

// Left is how many bytes can be written like that. It is less than nothing if this
// computer is too full already.
func (d *Disk) Left() int64 { return d.room.now() }

// Room reports whether there is room for n bytes on this computer, once what is
// not needed here any more has made way.
func (d *Disk) Room(n int64) bool { return d.room.clear(n) }

// Close stops everything. Files that have not gone out yet continue next time.
func (d *Disk) Close() {
	d.cancel()
	d.O.Close()
	d.C.Close()
	select { // the box hears that we leave
	case <-d.straight:
	case <-time.After(2 * time.Second):
	}
}

func missing(p string) error { return &Refused{wire.Problem{Code: wire.NotFound, Text: p}} }
func busy(p string) error    { return &Refused{wire.Problem{Code: wire.Busy, Text: p}} }
func tooLong(p string) error { return &Refused{wire.Problem{Code: wire.Long, Text: p}} }
func exists(p string) error  { return &Refused{wire.Problem{Code: wire.Exists, Text: p}} }
func notYours(p string) error {
	return &Refused{wire.Problem{Code: wire.NotYours, Text: p}}
}

// Now says what is at p without asking the box, if we know that.
func (d *Disk) Now(p string) (e wire.Entry, there, known bool) {
	if x := d.O.At(p); x != nil {
		return x.Entry(), true, true
	}
	return d.T.Now(p)
}

func (d *Disk) Stat(ctx context.Context, p string) (Info, error) {
	if x := d.O.At(p); x != nil {
		return x.info(), nil
	}
	real, e, err := d.T.Find(ctx, p)
	return Info{real, e}, err
}

func (d *Disk) ReadDir(ctx context.Context, p string) ([]wire.Entry, error) {
	real, e, err := d.T.Find(ctx, p)
	if err != nil {
		return nil, err
	}
	if !e.Dir {
		return nil, missing(p)
	}
	ents, err := d.T.Dir(ctx, real)
	if err != nil {
		return nil, err
	}
	drafts := d.O.In(real, false)
	if len(drafts) == 0 {
		return ents, nil
	}
	mine := make(map[string]wire.Entry, len(drafts))
	for _, x := range drafts {
		e := x.Entry()
		mine[fold(e.Name)] = e
	}
	out := make([]wire.Entry, 0, len(ents)+len(mine))
	for _, e := range ents {
		k := fold(e.Name)
		if m, ok := mine[k]; ok {
			e = m
			delete(mine, k)
		}
		out = append(out, e)
	}
	for _, e := range mine {
		out = append(out, e)
	}
	return out, nil
}

// Truncate changes the size of a file nobody has open.
func (d *Disk) Truncate(ctx context.Context, p string, size int64) error {
	h, err := d.Open(ctx, p, true, wire.Waiting)
	if err != nil {
		return err
	}
	defer h.Close()
	return h.Truncate(ctx, size)
}

func (d *Disk) Mkdir(ctx context.Context, p string) error {
	if d.ReadOnly() {
		return notYours(p)
	}
	dir, name := path.Split(path.Clean(p))
	real, _, err := d.T.Find(ctx, path.Clean(dir))
	if err != nil {
		return err
	}
	p = path.Join(real, name)
	if !d.T.fits(name) {
		return tooLong(p)
	}
	if d.O.At(p) != nil {
		return exists(p)
	}
	if _, _, err := d.T.Find(ctx, p); err == nil {
		return exists(p)
	}
	e, err := d.R.Mkdir(ctx, p)
	for try := 0; try < 6 && Is(err, wire.Exists) && ctx.Err() == nil; try++ {
		// We moved something away from there, and the box has yet to hear of it.
		time.Sleep(100 * time.Millisecond << try)
		if _, _, err := d.T.Find(ctx, p); err == nil {
			break
		}
		e, err = d.R.Mkdir(ctx, p)
	}
	if err != nil {
		return err
	}
	d.T.Put(real, e)
	d.T.Empty(p)
	return nil
}

// hold takes hold of the file that is on its way to p, if that is what somebody
// of this class means there.
func (d *Disk) hold(ctx context.Context, p string, class int) (*Draft, error) {
	x := d.O.At(p)
	if x == nil || !d.O.means(x, class) {
		return nil, nil
	}
	if held, err := x.Hold(ctx); !held {
		return nil, err
	}
	return x, nil
}

// Remove deletes a file. A person means the one in the list. A program means
// the one it has read: many delete a file in order to put their own there.
func (d *Disk) Remove(ctx context.Context, p string, class int) error {
	return d.remove(ctx, p, class, func(p, ver string) error { return d.R.Remove(ctx, p, ver, false, class == wire.Waiting) })
}

// MakeWay deletes a file because our app has a newer one for its place, see Save.
func (d *Disk) MakeWay(ctx context.Context, p string) error {
	return d.remove(ctx, p, wire.Background, func(p, ver string) error { return d.R.MakeWay(ctx, p, ver) })
}

func (d *Disk) remove(ctx context.Context, p string, class int, there func(p, ver string) error) error {
	x, err := d.hold(ctx, p, class)
	if err != nil {
		return err
	}
	if x != nil {
		defer x.Release()
		real := x.info().Path
		seen, err := x.seen(), error(nil)
		if seen != "" {
			// The older version on the box goes too, unless somebody else has
			// put a newer one there.
			err = there(real, seen)
			if err != nil && !Is(err, wire.NotFound) && !Is(err, wire.Changed) {
				return err
			}
		}
		d.O.take(x)
		x.giveUp()
		d.deleted(ctx, real, seen, err, class)
		if fold(real) != fold(p) {
			d.O.elsewhere(real, "") // it was put aside a moment ago, and windows show it there
		}
		return nil
	}
	real, e, err := d.T.Find(ctx, p)
	if err != nil {
		if class == wire.Waiting && Is(err, wire.NotFound) {
			d.vacate(p)
		}
		return err
	}
	if e.Dir {
		return &Refused{wire.Problem{Code: wire.Bad, Text: p + " is a folder"}}
	}
	if !e.Added {
		return notYours(p)
	}
	seen := e.Ver
	if class == wire.Waiting {
		seen, _ = d.O.lastSeen(real, e)
	}
	err = there(real, seen)
	if err != nil && !Is(err, wire.NotFound) && !Is(err, wire.Changed) {
		return err
	}
	d.deleted(ctx, real, seen, err, class)
	return nil
}

// deleted takes a file out of its folder. If somebody has saved a newer
// version this very moment, that one stays, and shows up again.
func (d *Disk) deleted(ctx context.Context, p, seen string, answer error, class int) {
	if e, ok := d.T.Known(p); ok && answer == nil && wire.Seen(seen, e.Ver) {
		d.T.Gone(e.Ver)
	}
	if class == wire.Waiting {
		d.vacate(p)
	} else {
		d.T.Forget(p)
	}
	d.O.sawMove(p, "")
	if Is(answer, wire.Changed) {
		d.T.Again(ctx, path.Dir(p))
	}
}

// vacate makes room at p for what a program here is going to put there.
func (d *Disk) vacate(p string) {
	d.T.Vacate(p) // first, so nothing else can come there
	d.O.hide(p)
}

// Rmdir deletes an empty folder.
func (d *Disk) Rmdir(ctx context.Context, p string) error {
	real, e, err := d.T.Find(ctx, p)
	if err != nil {
		return err
	}
	if !e.Added {
		return notYours(p)
	}
	if len(d.O.In(real, true)) > 0 {
		return &Refused{wire.Problem{Code: wire.NotEmpty, Text: p}}
	}
	if err := d.R.Remove(ctx, real, "", true, false); err != nil {
		return err
	}
	d.T.Drop(real)
	return nil
}

// Rename moves a file or folder. If somebody else has changed the file it
// would replace, both are kept.
func (d *Disk) Rename(ctx context.Context, from, to string, replace bool, class int) error {
	d.T.StillVacate(to)
	if x := d.O.At(from); x != nil {
		// Many programs save like this. If the power goes now, half of the new
		// file must not take the place of a whole one.
		d.O.soon(ctx, func() { x.settle(flushed) })
	}
	if err := d.renaming.within(ctx); err != nil {
		return err
	}
	defer d.renaming.Unlock()
	if strings.HasPrefix(fold(to), fold(from)+"/") {
		return &Refused{wire.Problem{Code: wire.Bad, Text: "a folder cannot go into itself"}}
	}
	dir, name := path.Split(path.Clean(to))
	real, e, err := d.T.Find(ctx, path.Clean(dir))
	if err != nil {
		return err
	}
	if !e.Dir {
		return missing(dir)
	}
	to = path.Join(real, name)
	if !d.T.fits(name) {
		return tooLong(to)
	}
	place, over, free := to, "", false
	var old *Draft // on its way to the place we need
	if fold(from) != fold(to) {
		if old, err = d.hold(ctx, to, class); err != nil {
			return err
		}
		if old != nil {
			defer old.Release()
		}
		_, there, err := d.T.Find(ctx, to)
		if (old != nil || err == nil) && (!replace || there.Dir) {
			return exists(to)
		}
		if err == nil && !there.Added {
			return notYours(to)
		}
		if old != nil {
			// Whatever else the box has there is hidden from here. If the app stops
			// before the old one is gone, both go to the box, also if it has not
			// heard of that one yet. Then the new one still takes its place.
			old.mu.Lock()
			over = wire.Both(old.seenLocked(), wire.Mine(old.id))
			old.mu.Unlock()
		} else if err == nil {
			if over = there.Ver; class == wire.Waiting {
				over, _ = d.O.lastSeen(to, there)
			}
		} else {
			over, free = d.O.meant(to, class), true
		}
	}
	was, now, older, err := d.rename(ctx, from, to, over, replace, class)
	taken := ""
	if Is(err, wire.Changed) || Is(err, wire.Exists) && free && class == wire.Waiting {
		// Somebody else's file is there, which nobody here has seen.
		taken = to
		if to, over, err = d.O.asideName(to, over); err != nil {
			return err
		}
		was, now, older, err = d.rename(ctx, from, to, over, over != "", class)
	}
	if err != nil {
		return err
	}
	if old != nil {
		at := old.info().Path
		d.O.take(old)
		old.giveUp()
		if fold(at) != fold(place) {
			d.O.elsewhere(at, "") // as in Remove
		}
	}
	if older != nil {
		if to, err = d.fork(older, was, to, over, replace); err != nil {
			return err
		}
	}
	d.O.sawMove(was, to)
	switch {
	case now.Dir:
		d.T.Drop(was)
		d.T.Drop(to)
	case class == wire.Waiting:
		d.vacate(was)
	default:
		d.T.Forget(was)
		d.T.Again(ctx, path.Dir(was)) // somebody else's newer version may be there
	}
	if now.Name != "" {
		d.T.Put(path.Dir(to), now)
		d.O.renamed(was, to, now)
	}
	if fold(was) != fold(from) && older == nil {
		d.O.elsewhere(was, "")
	}
	if taken != "" {
		d.O.mu.Lock()
		d.O.asideLocked(taken, to, now.Ver)
		d.O.mu.Unlock()
		d.T.Occupy(taken)
		d.O.elsewhere(taken, to)
		d.O.tell(Event{Aside, taken, to})
	}
	d.O.soon(ctx, d.O.remember) // before the program hears that it is done
	if now.Name != "" || older != nil {
		d.C.moved(was, to, now.Ver)
	}
	d.O.done(was, to)
	return nil
}

// fork makes a file from an older version of the one at was, which the box still
// has. A program that keeps the older version of what it saves gets the one it
// has read, and a newer one of somebody else stays in its place. at is where the
// file is then: if something has come to its place, it gets another name.
func (d *Disk) fork(f *File, was, to, over string, replace bool) (at string, err error) {
	for range 5 {
		var x *Draft
		if x, err = d.O.fork(f, was, to, over, replace); err == nil {
			x.Leave()
			return to, nil
		}
		if Is(err, wire.Exists) {
			if to, over, err = d.O.asideName(to, over); err != nil {
				return to, err
			}
			replace = over != ""
		} else if err != errTurned {
			return to, err
		}
	}
	return to, busy(to)
}

// rename returns the old place as it was really written, and what is in the
// new one if that is on the box already.
func (d *Disk) rename(ctx context.Context, from, to, over string, replace bool, class int) (was string, now wire.Entry, older *File, err error) {
	for x := d.O.At(from); x != nil && d.O.means(x, class); x = d.O.At(from) {
		if was, err = d.O.Move(ctx, x, to, over, replace, class == wire.Waiting); err != errDone {
			return
		}
		time.Sleep(time.Millisecond)
	}
	was, e, err := d.T.Find(ctx, from)
	if err != nil {
		return
	}
	if !e.Added {
		return was, now, nil, notYours(from)
	}
	seen, known := e.Ver, (*File)(nil)
	if class == wire.Waiting && !e.Dir && !wire.InBin(to) {
		seen, known = d.O.lastSeen(was, e)
	}
	move := func() error {
		now, err = d.R.Move(ctx, Moving{was, to, seen, over, replace, known != nil, !e.Dir && class == wire.Waiting})
		return err
	}
	if e.Dir {
		err = d.O.MoveDir(ctx, was, to, move)
		return
	}
	if no := (*Refused)(nil); move() != nil && !errors.As(err, &no) {
		d.O.unsure(to, seen)
	}
	if Is(err, wire.Newer) || known != nil && Is(err, wire.NotFound) {
		// Somebody has saved it since it was read here, or is doing that now.
		d.T.Again(ctx, path.Dir(was))
		if older = d.older(known, was, e); older != nil {
			err = nil
		} else {
			err = busy(was)
		}
	}
	return
}

// older is the complete version a program here has read, if there is one. e is
// what the list shows at p.
func (d *Disk) older(f *File, p string, e wire.Entry) *File {
	if f == nil {
		return nil
	}
	if fold(f.Path) != fold(p) { // it was put aside
		now, there := d.T.Known(f.Path)
		if !there {
			return nil
		}
		p, e = f.Path, now
	} else if !f.Arriving {
		return f
	}
	if e.Arriving || !wire.Seen(f.Ver, e.Ver) && !wire.SameSave(f.Ver, e.Ver) {
		return nil
	}
	return fileOf(p, e)
}

// Space returns the size of the disk and what is free on it.
func (d *Disk) Space() (size, free int64) {
	h := d.T.Hello()
	return h.Size, max(0, h.Free-d.O.Sending().Left)
}

// Patience is how long a program waits for a part of a file before it gets an
// error instead.
const Patience = 30 * time.Second
