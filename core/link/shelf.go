package link

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Shelf puts disks next to each other, each as a folder with its name, so
// together they look like one drive. A disk that has not been reached yet has
// its folder too. Nothing can be added next to these folders.
//
// There is one recycle bin for all of them. Each disk keeps its own part of
// it, because a deleted file stays on the disk it was on.
type Shelf struct {
	mu     sync.Mutex
	places []*Place
	news   teller
}

// Place is the folder of one disk.
type Place struct {
	s     *Shelf
	name  string
	mtime int64
	use   *use // nil while the disk has not been reached
}

// use is the time during which a place has a certain disk.
type use struct {
	d      *Disk
	pl     *Place
	over   bool // guarded by the shelf's mutex
	busy   sync.WaitGroup
	ctx    context.Context
	cancel context.CancelFunc
}

// Opened is an open file of one of the disks.
type Opened struct {
	*Handle
	u *use
}

var (
	// ErrOtherDisk says that something cannot simply be moved to where it
	// should go, because that is on another disk.
	ErrOtherDisk = errors.New("this is on another disk")

	errAway = errors.New("this disk has not been reached yet")
)

// Add makes a place for a disk.
func (s *Shelf) Add(name string) *Place {
	pl := &Place{s: s}
	s.mu.Lock()
	pl.name = s.freeLocked(name, nil)
	s.places = append(s.places, pl)
	e := pl.entry()
	s.mu.Unlock()
	s.news.look("/", nil, []wire.Entry{e})
	return pl
}

// Remove takes a place away, after everything on it has ended.
func (pl *Place) Remove() {
	pl.Set(nil)
	s := pl.s
	s.mu.Lock()
	for i, x := range s.places {
		if x == pl {
			s.places = append(s.places[:i:i], s.places[i+1:]...)
			break
		}
	}
	e := pl.entry()
	s.mu.Unlock()
	s.news.look("/", []wire.Entry{e}, nil)
}

// Name is what the folder is called.
func (pl *Place) Name() string {
	pl.s.mu.Lock()
	defer pl.s.mu.Unlock()
	return pl.name
}

// Rename gives the folder another name, as when the owner of the disk has.
func (pl *Place) Rename(name string) {
	s := pl.s
	s.mu.Lock()
	was := pl.entry()
	pl.name = s.freeLocked(name, pl)
	is := pl.entry()
	s.mu.Unlock()
	if was.Name != is.Name {
		s.news.look("/", []wire.Entry{was}, []wire.Entry{is})
	}
}

// Set gives a place its disk. With nil it takes the disk away: when Set
// returns, nothing uses that any more, and it can be closed.
func (pl *Place) Set(d *Disk) {
	s := pl.s
	s.mu.Lock()
	was := pl.use
	pl.use = nil
	if was != nil {
		was.over = true
	}
	if d != nil {
		d.room.shelf.Store(s)
		u := &use{d: d, pl: pl}
		u.ctx, u.cancel = context.WithCancel(context.Background())
		pl.use = u
	}
	s.mu.Unlock()
	if was != nil {
		was.d.T.Watch(nil)
		was.cancel()
		was.busy.Wait()
	}
	if d == nil {
		return
	}
	d.T.Watch(pl.changed)
	// A window that shows this folder already is still empty.
	ctx, cancel := context.WithTimeout(context.Background(), askWait)
	defer cancel()
	if ents, err := d.ReadDir(ctx, "/"); err == nil {
		pl.changed("/", nil, ents)
	}
}

func (s *Shelf) freeLocked(name string, except *Place) string {
	name = placeName(name)
	try := name
	for n := 2; ; n++ {
		taken := false
		for _, x := range s.places {
			taken = taken || x != except && fold(x.name) == fold(try)
		}
		if !taken {
			return try
		}
		try = fmt.Sprintf("%s (%d)", name, n)
	}
}

// placeName is how a disk's folder can be called in Windows.
func placeName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || strings.ContainsRune(`\/:*?"<>|`, r) {
			return '-'
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 60 {
		s = string(r[:60])
	}
	s = strings.TrimRight(strings.TrimSpace(s), ". ")
	if s == "" || wire.InBin("/"+s) {
		return "Disk"
	}
	return s
}

func (pl *Place) entry() wire.Entry {
	return wire.Entry{Name: pl.name, Dir: true, MTime: pl.mtime}
}

// Path is what something on the disk is called on the shelf.
func (pl *Place) Path(p string) string {
	if wire.InBin(p) {
		return p
	}
	return path.Join("/", pl.Name(), p)
}

// Watch calls f with what has changed without a program on this computer having
// done it, and when a disk came or went. f returns when windows have heard it.
func (s *Shelf) Watch(f func([]News)) { s.news.watch(s.now, f) }

// Look makes sure that open windows know whether something is there.
func (s *Shelf) Look(i Info) { s.news.look(path.Dir(i.Path), nil, []wire.Entry{i.Entry}) }

// now says what is at p without asking a box, if we know that.
func (s *Shelf) now(p string) (e wire.Entry, there, known bool) {
	if wire.InBin(p) {
		known = true
		for _, u := range s.uses() {
			x, here, sure := u.d.Now(p)
			if here {
				return x, true, true
			}
			known = known && sure
		}
		return
	}
	pl, u, inner, err := s.find(context.Background(), p)
	switch {
	case err != nil:
		return e, false, true
	case inner == "/":
		s.mu.Lock()
		defer s.mu.Unlock()
		return pl.entry(), true, true
	case u == nil:
		return
	}
	return u.d.Now(inner)
}

func (pl *Place) changed(dir string, before, after []wire.Entry) {
	if dir == "/" {
		before, after = withoutBin(before), withoutBin(after)
		newest := int64(0)
		for _, e := range after {
			newest = max(newest, e.MTime)
		}
		pl.s.mu.Lock()
		pl.mtime = newest
		pl.s.mu.Unlock()
	}
	pl.s.news.look(pl.Path(dir), before, after)
}

func withoutBin(ents []wire.Entry) []wire.Entry {
	for i, e := range ents {
		if wire.InBin("/" + e.Name) {
			return append(append([]wire.Entry(nil), ents[:i]...), ents[i+1:]...)
		}
	}
	return ents
}

// begin starts something that needs a disk. It has to be ended with done.
func (s *Shelf) begin(ctx context.Context, u *use) (_ context.Context, done func(), err error) {
	s.mu.Lock()
	if u == nil || u.over {
		s.mu.Unlock()
		return ctx, nil, errAway
	}
	u.busy.Add(1)
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(u.ctx, cancel)
	return ctx, func() { stop(); cancel(); u.busy.Done() }, nil
}

// on does something with the disk of u.
func (s *Shelf) on(ctx context.Context, u *use, f func(ctx context.Context, d *Disk) error) error {
	ctx, done, err := s.begin(ctx, u)
	if err != nil {
		return err
	}
	defer done()
	return f(ctx, u.d)
}

// find returns the disk something is on, or would be on, and what it is
// called there. At the top of the shelf and in places without a disk there is
// none.
func (s *Shelf) find(ctx context.Context, p string) (pl *Place, u *use, inner string, err error) {
	p = path.Clean(p)
	if wire.InBin(p) {
		u, err := s.holder(ctx, p)
		if err != nil {
			return nil, nil, "", err
		}
		return u.pl, u, p, nil
	}
	first, rest, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.places {
		if fold(x.name) == fold(first) {
			if inner = "/" + rest; wire.InBin(inner) {
				break // it is shown at the top
			}
			return x, x.use, inner, nil
		}
	}
	return nil, nil, "", missing(p)
}

// caches returns what this computer keeps of the disks here, apart from one.
func (s *Shelf) caches(except *Cache) (all []*Cache) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.places {
		if x.use != nil && x.use.d.C != except {
			all = append(all, x.use.d.C)
		}
	}
	return all
}

// uses returns the disks that answer, or all if none does.
func (s *Shelf) uses() (all []*use) {
	s.mu.Lock()
	for _, x := range s.places {
		if x.use != nil {
			all = append(all, x.use)
		}
	}
	s.mu.Unlock()
	var live []*use
	for _, u := range all {
		if u.d.T.Live() {
			live = append(live, u)
		}
	}
	if len(live) > 0 {
		return live
	}
	return all
}

// holder finds the disk that has something of the bin.
func (s *Shelf) holder(ctx context.Context, p string) (*use, error) {
	all := s.uses()
	if len(all) == 0 {
		return nil, errAway
	}
	answer := missing(p)
	for _, u := range all {
		err := s.on(ctx, u, func(ctx context.Context, d *Disk) error {
			_, err := d.Stat(ctx, p)
			return err
		})
		if err == nil {
			return u, nil
		}
		if !Is(err, wire.NotFound) {
			answer = err
		}
	}
	return nil, answer
}

// isTop reports whether a path is the shelf itself, the folder of a disk or
// the bin: things nobody can change.
func isTop(p string) bool { return strings.Count(path.Clean(p), "/") == 1 }

func (s *Shelf) Stat(ctx context.Context, p string) (i Info, err error) {
	p = path.Clean(p)
	switch {
	case p == "/":
		return Info{p, wire.Entry{Dir: true}}, nil
	case fold(p) == fold(wire.Bin):
		return Info{wire.Bin, wire.Entry{Name: wire.Bin[1:], Dir: true, Added: true}}, nil
	}
	pl, u, inner, err := s.find(ctx, p)
	if err != nil {
		return i, err
	}
	if inner == "/" {
		s.mu.Lock()
		defer s.mu.Unlock()
		return Info{"/" + pl.name, pl.entry()}, nil
	}
	err = s.on(ctx, u, func(ctx context.Context, d *Disk) error {
		i, err = d.Stat(ctx, inner)
		return err
	})
	if err == nil {
		i.Path = pl.Path(i.Path)
	}
	return i, err
}

func (s *Shelf) ReadDir(ctx context.Context, p string) (ents []wire.Entry, err error) {
	p = path.Clean(p)
	if p == "/" {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, x := range s.places {
			ents = append(ents, x.entry())
		}
		return append(ents, wire.Entry{Name: wire.Bin[1:], Dir: true, Added: true}), nil
	}
	if wire.InBin(p) {
		return s.readBin(ctx, p)
	}
	_, u, inner, err := s.find(ctx, p)
	if err != nil {
		return nil, err
	}
	err = s.on(ctx, u, func(ctx context.Context, d *Disk) error {
		ents, err = d.ReadDir(ctx, inner)
		return err
	})
	if inner == "/" {
		ents = withoutBin(ents)
	}
	return ents, err
}

func (s *Shelf) readBin(ctx context.Context, p string) (ents []wire.Entry, err error) {
	there, had := fold(p) == fold(wire.Bin), map[string]bool{}
	for _, u := range s.uses() {
		var some []wire.Entry
		err := s.on(ctx, u, func(ctx context.Context, d *Disk) (err error) {
			some, err = d.ReadDir(ctx, p)
			return err
		})
		if Is(err, wire.NotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		there = true
		for _, e := range some {
			if !had[fold(e.Name)] {
				had[fold(e.Name)] = true
				ents = append(ents, e)
			}
		}
	}
	if !there {
		return nil, missing(p)
	}
	return ents, nil
}

// InUse asks whether a program on another computer is writing a file now.
func (s *Shelf) InUse(ctx context.Context, p string) (yes bool) {
	if _, u, inner, err := s.find(ctx, p); err == nil {
		s.on(ctx, u, func(ctx context.Context, d *Disk) error {
			yes = d.InUse(ctx, inner)
			return nil
		})
	}
	return yes
}

// ReadOnly reports whether p is on a disk that nothing can be added to.
func (s *Shelf) ReadOnly(p string) bool {
	_, u, _, err := s.find(context.Background(), p)
	return err == nil && u != nil && u.d.ReadOnly()
}

// Live reports whether the box of the disk at p answers.
func (s *Shelf) Live(p string) bool {
	if p = path.Clean(p); p == "/" || wire.InBin(p) {
		return true
	}
	_, u, _, err := s.find(context.Background(), p)
	return err == nil && u != nil && u.d.T.Live()
}

// Ask looks at a folder, so its box goes on telling us about changes in it.
func (s *Shelf) Ask(ctx context.Context, dir string) {
	if dir = path.Clean(dir); dir == "/" || wire.InBin(dir) {
		return
	}
	if _, u, inner, err := s.find(ctx, dir); err == nil {
		s.on(ctx, u, func(ctx context.Context, d *Disk) error {
			_, err := d.T.Dir(ctx, inner)
			return err
		})
	}
}

// Renewal is how often to do that.
func Renewal() time.Duration { return renewal }

// Space returns the size of all disks together, and what is free on the one
// that has most room.
func (s *Shelf) Space() (size, free int64) {
	looks := true
	for _, u := range s.uses() {
		n, f := u.d.Space()
		size += n
		free = max(free, f)
		looks = looks && u.d.ReadOnly()
	}
	if looks {
		free = size // or Windows says that there is no room, and not that one may not
	}
	return size, free
}

func (s *Shelf) open(ctx context.Context, u *use, f func(ctx context.Context, d *Disk) (*Handle, error)) (*Opened, error) {
	var h *Handle
	err := s.on(ctx, u, func(ctx context.Context, d *Disk) (err error) {
		h, err = f(ctx, d)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &Opened{h, u}, nil
}

func (s *Shelf) Open(ctx context.Context, p string, write bool, class int) (*Opened, error) {
	_, u, inner, err := s.find(ctx, p)
	if err != nil {
		return nil, err
	}
	return s.open(ctx, u, func(ctx context.Context, d *Disk) (*Handle, error) { return d.Open(ctx, inner, write, class) })
}

func (s *Shelf) Create(ctx context.Context, p string, class int) (*Opened, error) {
	if isTop(p) {
		return nil, notYours(p)
	}
	dir, name := path.Split(path.Clean(p))
	_, u, inner, err := s.find(ctx, dir)
	if err != nil {
		return nil, err
	}
	return s.open(ctx, u, func(ctx context.Context, d *Disk) (*Handle, error) {
		return d.Create(ctx, path.Join(inner, name), class)
	})
}

func (s *Shelf) Mkdir(ctx context.Context, p string) error {
	p = path.Clean(p)
	if isTop(p) {
		if _, err := s.Stat(ctx, p); err == nil {
			return exists(p)
		}
		return notYours(p)
	}
	dir, name := path.Split(p)
	if wire.InBin(p) && isTop(dir) {
		all := s.uses()
		if len(all) == 0 {
			return errAway
		}
		if _, err := s.holder(ctx, p); err == nil {
			return exists(p)
		}
		on := max(0, slices.IndexFunc(all, func(u *use) bool { return !u.d.ReadOnly() }))
		return s.on(ctx, all[on], func(ctx context.Context, d *Disk) error { return d.makeBin(ctx, p) })
	}
	_, u, inner, err := s.find(ctx, dir)
	if err != nil {
		return err
	}
	return s.on(ctx, u, func(ctx context.Context, d *Disk) error { return d.Mkdir(ctx, path.Join(inner, name)) })
}

// makeBin makes sure that a disk has somebody's part of the bin.
func (d *Disk) makeBin(ctx context.Context, p string) error {
	if _, err := d.Stat(ctx, p); !Is(err, wire.NotFound) {
		return err
	}
	if err := d.Mkdir(ctx, wire.Bin); err != nil && !Is(err, wire.Exists) {
		return err
	}
	if err := d.Mkdir(ctx, p); err != nil && !Is(err, wire.Exists) {
		return err
	}
	return nil
}

func (s *Shelf) Remove(ctx context.Context, p string, class int) error {
	if isTop(p) {
		return notYours(p)
	}
	_, u, inner, err := s.find(ctx, p)
	if err != nil {
		return err
	}
	return s.on(ctx, u, func(ctx context.Context, d *Disk) error { return d.Remove(ctx, inner, class) })
}

func (s *Shelf) Rmdir(ctx context.Context, p string) error {
	if isTop(p) {
		return notYours(p)
	}
	_, u, inner, err := s.find(ctx, p)
	for err == nil {
		if err = s.on(ctx, u, func(ctx context.Context, d *Disk) error { return d.Rmdir(ctx, inner) }); err != nil || !wire.InBin(p) {
			return err
		}
		if u, err = s.holder(ctx, p); Is(err, wire.NotFound) {
			return nil // that was the last disk that had it
		}
	}
	return err
}

func (s *Shelf) Rename(ctx context.Context, from, to string, replace bool, class int) error {
	from, to = path.Clean(from), path.Clean(to)
	if isTop(from) {
		return notYours(from)
	}
	if isTop(to) {
		return notYours(to)
	}
	_, u, a, err := s.find(ctx, from)
	if err != nil {
		return err
	}
	b := to
	if !wire.InBin(to) {
		var other *use
		dir, name := path.Split(to)
		if _, other, b, err = s.find(ctx, dir); err != nil {
			return err
		}
		if other != u {
			return ErrOtherDisk
		}
		b = path.Join(b, name)
	}
	return s.on(ctx, u, func(ctx context.Context, d *Disk) error {
		if wire.InBin(b) && !wire.InBin(a) {
			if err := d.makeBin(ctx, path.Dir(b)); err != nil {
				return err
			}
		}
		return d.Rename(ctx, a, b, replace, class)
	})
}

// The operations of an open file end when its disk is taken away.

func (o *Opened) Info(ctx context.Context) (i Info, err error) {
	err = o.u.pl.s.on(ctx, o.u, func(ctx context.Context, _ *Disk) error {
		i, err = o.Handle.Info(ctx)
		return err
	})
	if err == nil {
		i.Path = o.u.pl.Path(i.Path)
	}
	return i, err
}

func (o *Opened) Prepare(ctx context.Context) error {
	return o.u.pl.s.on(ctx, o.u, func(ctx context.Context, _ *Disk) error { return o.Handle.Prepare(ctx) })
}

func (o *Opened) ReadAt(ctx context.Context, p []byte, off int64) (n int, err error) {
	ctx, done, err := o.u.pl.s.begin(ctx, o.u)
	if err != nil {
		return 0, err
	}
	defer done()
	return o.Handle.ReadAt(ctx, p, off)
}

func (o *Opened) WriteAt(ctx context.Context, p []byte, off int64) (n int, err error) {
	ctx, done, err := o.u.pl.s.begin(ctx, o.u)
	if err != nil {
		return 0, err
	}
	defer done()
	return o.Handle.WriteAt(ctx, p, off)
}

func (o *Opened) Truncate(ctx context.Context, size int64) error {
	return o.u.pl.s.on(ctx, o.u, func(ctx context.Context, _ *Disk) error { return o.Handle.Truncate(ctx, size) })
}

func (o *Opened) SetTime(ctx context.Context, ms int64) error {
	return o.u.pl.s.on(ctx, o.u, func(ctx context.Context, _ *Disk) error { return o.Handle.SetTime(ctx, ms) })
}

func (o *Opened) Sync() error {
	return o.u.pl.s.on(context.Background(), o.u, func(context.Context, *Disk) error { return o.Handle.Sync() })
}

// Fits is like that of the disk.
func (o *Opened) Fits(n int) bool { return o.Handle.d.Fits(n) }

func (o *Opened) Close() {
	o.u.pl.s.on(context.Background(), o.u, func(context.Context, *Disk) error {
		o.Handle.Close()
		return nil
	})
}
