package small

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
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
)

// wanted reports whether a file has the name of a film that needs a small copy.
func wanted(p string) bool {
	l := strings.ToLower(p)
	if e := path.Ext(l); !slices.Contains(kinds, e) && !slices.Contains(raw, e) {
		return false
	}
	name := path.Base(l)
	if wire.InBin(p) || strings.HasPrefix(name, ".") || strings.HasSuffix(stem(name), "_proxy") || strings.Contains(l, "/m4root/sub/") {
		return false
	}
	return !slices.ContainsFunc(strings.Split(path.Dir(l), "/"), func(s string) bool { return slices.Contains(theirs, s) })
}

func stem(name string) string { return strings.TrimSuffix(name, path.Ext(name)) }

// quiet is how long programs must leave a film alone, and all of the disk, before
// we look at it: somebody who copies a folder may bring small copies for it, too.
// The film waits for all of the disk no longer than patience. again is when we try
// again after something was in the way.
var quiet, patience, again = 5 * time.Second, time.Hour, 30 * time.Second // shorter in tests

// gone is after how long a film that is not in its place any more was deleted. If a
// program here has moved it, we have heard of that by then.
var gone = 2 * time.Second

// often is how many times we make the small copy of a film, if something comes in
// between each time.
const often = 5

// Queue makes small copies of the films that programs on this computer save on
// a disk, one after the other, and goes on after a restart. The others get them
// long before the films.
type Queue struct {
	d    *link.Disk
	tool string // our program
	dir  string // on this computer
	news func()

	marks sync.Mutex // taken first; see stay
	mu    sync.Mutex
	films []*film // as they came
	off   bool
	more  chan struct{}
}

type state int

const (
	waits  state = iota
	ready        // it has a small copy
	cannot       // our program cannot make one
	drops        // it needs none, or cannot get one any more
)

type film struct {
	path  string
	state state
	due   time.Time          // not before then
	sure  bool               // somebody has saved it here; otherwise it may be one of others that was only moved
	stop  context.CancelFunc // while it is being worked on
	part  float64            // how much of that is done
	tries int                // how often that has begun since the film was saved
	lost  bool               // it was not in its place the last time
	err   error              // what stood in the way the last time
}

// Status is how the small copies are doing, since the last time that nothing
// was left to do.
type Status struct {
	All, Ready int
	Now        string  // the film that is being worked on
	Part       float64 // how much of that is done
	Not        []Not   // films that cannot have one
}

// Not is a film that cannot have a small copy: ErrUnknown, ErrClear,
// link.ErrNotHere, link.ErrFull, or something is wrong with it.
type Not struct {
	Path string
	Err  error
}

// Open goes on with the films that still have to stay on this computer. tool is our
// program that makes the copies, and dir is where it does that. news is called from
// anywhere when the status has changed.
func Open(d *link.Disk, tool, dir string, news func()) *Queue {
	q := &Queue{d: d, tool: tool, dir: dir, news: news, more: make(chan struct{}, 1)}
	for _, p := range d.Staying() {
		q.films = append(q.films, &film{path: p, due: time.Now().Add(quiet), sure: true})
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("there is no place to make small copies in: %v", err)
	}
	os.Remove(q.made())
	d.O.Follow(q.follow)
	return q
}

// made is the file on this computer that is a small copy as soon as it is finished.
func (q *Queue) made() string { return filepath.Join(q.dir, "now.mov") }

// Set switches it on or off. What was left to do is forgotten then.
func (q *Queue) Set(on bool) {
	q.mu.Lock()
	q.off = !on
	if !on {
		for _, x := range q.films {
			x.state = drops
		}
		q.changedLocked()
		q.films = nil
	}
	q.mu.Unlock()
	if !on {
		q.d.StayNone()
	}
	q.news()
}

func (q *Queue) Status() (s Status) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, x := range q.films {
		if !x.sure {
			continue
		}
		switch x.state {
		case cannot:
			s.Not = append(s.Not, Not{x.path, x.err})
			continue
		case ready:
			s.Ready++
		}
		s.All++
		if x.stop != nil {
			s.Now, s.Part = x.path, x.part
		}
	}
	return s
}

// Seen forgets films that cannot have one: somebody has seen which they are.
func (q *Queue) Seen(not []Not) {
	q.mu.Lock()
	q.films = slices.DeleteFunc(q.films, func(x *film) bool {
		return x.state == cannot && slices.ContainsFunc(not, func(y Not) bool { return y.Path == x.path })
	})
	q.mu.Unlock()
}

// changedLocked forgets the films that need nothing any more, and wakes up Run.
func (q *Queue) changedLocked() {
	for _, x := range q.films {
		if x.stop != nil && x.state == drops {
			x.stop()
		}
	}
	q.films = slices.DeleteFunc(q.films, func(x *film) bool { return x.state == drops && x.stop == nil })
	select {
	case q.more <- struct{}{}:
	default:
	}
}

// follow hears what programs on this computer do on the disk: from is empty when
// one is done with a file it wrote, and otherwise something was moved, perhaps by
// somebody else.
func (q *Queue) follow(from, to string) {
	var marks []string
	q.mu.Lock()
	if q.off {
		q.mu.Unlock()
		return
	}
	known, changed := false, false
	for _, x := range q.films {
		rest, moved := below(x.path, cmp.Or(from, to))
		if from != "" && !moved && strings.EqualFold(x.path, to) {
			x.state, changed = drops, true // it was replaced
		}
		if !moved || from == "" && rest != "" {
			continue
		}
		known, changed = known || rest == "", true
		if from == "" {
			x.state, x.due, x.sure, x.tries = waits, time.Now().Add(quiet), true, 0
			if x.stop != nil {
				x.stop() // what it makes is of an older version
			}
			marks = append(marks, x.path)
			continue
		}
		x.lost = false
		if x.path = to + rest; !wanted(x.path) {
			x.state = drops
		} else if x.state == ready && rest == "" {
			x.state = waits // its small copy is still where it was
		}
		marks = append(marks, x.path) // it may have moved on before the engine heard that it has to stay
	}
	if !known && wanted(to) {
		if !slices.ContainsFunc(q.films, func(x *film) bool { return x.state == waits }) {
			q.films = slices.DeleteFunc(q.films, func(x *film) bool { return x.state == ready })
		}
		q.films = append(q.films, &film{path: to, due: time.Now().Add(quiet), sure: from == ""})
		marks, changed = append(marks, to), true
	}
	if changed {
		q.changedLocked()
	}
	q.mu.Unlock()
	for _, p := range marks {
		q.stay(p)
	}
	if changed {
		q.news()
	}
}

// stay sees to it that the film at p stays on this computer as long as it waits.
func (q *Queue) stay(p string) {
	q.marks.Lock()
	defer q.marks.Unlock()
	var x *film
	q.mu.Lock()
	if i := slices.IndexFunc(q.films, func(x *film) bool { return x.state == waits && strings.EqualFold(x.path, p) }); i >= 0 {
		x = q.films[i]
	}
	q.mu.Unlock()
	if q.d.Stay(p, x != nil) {
		q.mu.Lock()
		x.sure = true // somebody has saved it here, perhaps under another name
		q.mu.Unlock()
	}
}

// below reports whether p is dir or something in it, and what comes after dir.
func below(p, dir string) (rest string, ok bool) {
	if len(p) < len(dir) || !strings.EqualFold(p[:len(dir)], dir) || len(p) > len(dir) && p[len(dir)] != '/' {
		return "", false
	}
	return p[len(dir):], true
}

// Run makes small copies until ctx ends.
func (q *Queue) Run(ctx context.Context) {
	for ctx.Err() == nil {
		x, wait := q.next()
		if x != nil {
			q.work(ctx, x)
			continue
		}
		select {
		case <-ctx.Done():
		case <-q.more:
		case <-time.After(wait):
		}
	}
}

// next returns the film whose turn it is, or how long to wait for that.
func (q *Queue) next() (*film, time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	wait, busy := time.Hour, quiet-q.d.O.Quiet()
	for _, x := range q.films {
		if x.state != waits {
			continue
		}
		d := time.Until(x.due)
		if d > -patience {
			d = max(d, busy)
		}
		if d <= 0 {
			return x, 0
		}
		wait = min(wait, d)
	}
	return nil, wait
}

func (q *Queue) work(ctx context.Context, x *film) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	q.mu.Lock()
	x.stop, x.part = stop, 0
	q.mu.Unlock()
	at, is, err := q.try(ctx, x)
	q.mu.Lock()
	x.stop = nil
	p := x.path
	if ctx.Err() == nil {
		x.state = is
		lost := is == drops && link.Is(err, wire.NotFound)
		switch {
		case is == ready && !strings.EqualFold(p, at):
			x.state = waits // it was moved at the last moment, and needs one there
		case is == waits:
			x.due = time.Now().Add(again)
		case lost && !x.lost:
			x.state, x.due = waits, time.Now().Add(gone)
		}
		x.lost = lost
	}
	says := false
	if err != nil && ctx.Err() == nil {
		says, x.err = x.err == nil || x.err.Error() != err.Error(), err
	}
	q.changedLocked()
	q.mu.Unlock()
	if says {
		log.Printf("no small copy of %s: %v", p, err)
	}
	q.stay(p)
	q.news()
}

func (q *Queue) where(x *film) string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return x.path
}

// find says where a film is now, and what.
func (q *Queue) find(ctx context.Context, x *film) (link.Info, error) {
	p := q.where(x)
	i, err := q.d.Where(ctx, p)
	q.found(p, i)
	return i, err
}

// found is for a film that we knew at p. Somebody else may have moved it.
func (q *Queue) found(p string, i link.Info) {
	if i.Path != "" && !strings.EqualFold(p, i.Path) {
		q.follow(p, i.Path)
	}
}

// final reports whether the box, or our engine, will not change its mind.
func final(err error) bool {
	var no *link.Refused
	return errors.As(err, &no) && !link.Is(err, wire.Busy) || errors.Is(err, link.ErrNotHere) || errors.Is(err, errOther)
}

var (
	errChanged = errors.New("the film has changed meanwhile")
	errOther   = errors.New("another film has the same name")
	errArrives = errors.New("somebody else is sending a small copy")
	errOften   = errors.New("something has come in between each time")
)

// try does everything for one film. It says how the film stands then, and where it is.
func (q *Queue) try(ctx context.Context, x *film) (at string, is state, err error) {
	p := q.where(x)
	f, i, err := q.d.Here(ctx, p)
	q.found(p, i)
	at = i.Path
	q.mu.Lock()
	sure := x.sure
	x.sure = sure || err == nil
	q.mu.Unlock()
	if errors.Is(err, link.ErrNotHere) && sure {
		return at, cannot, err // there was no room for it
	} else if final(err) {
		return at, drops, err
	} else if err != nil {
		return at, waits, err
	}
	defer f.Close()
	if e := strings.ToLower(path.Ext(at)); slices.Contains(raw, e) {
		return at, cannot, fmt.Errorf("%w: %s", ErrUnknown, e)
	}
	what, err := Look(ctx, q.tool, f)
	if errors.Is(err, ErrUnknown) {
		return at, cannot, err
	} else if err != nil {
		return at, waits, err
	}
	if what.Light() {
		return at, drops, nil
	}
	if _, enough, err := q.has(ctx, i); final(err) {
		return at, drops, err
	} else if err != nil {
		return at, waits, err
	} else if enough {
		return at, ready, nil
	}
	need := int64(what.Length.Seconds() * (most + most/4) / 8) // with its sound
	if !q.d.Room(need) {
		return at, q.full(), link.ErrFull
	}
	q.mu.Lock()
	x.tries++
	tries := x.tries
	q.mu.Unlock()
	if tries > often {
		return at, cannot, errOften
	}
	q.news()
	last, there := 0, time.Now()
	defer os.Remove(q.made())
	err = Make(ctx, q.tool, what, f, q.made(), mark(i.Entry), func(part float64) {
		n := int(part * 100)
		if n == last {
			return
		}
		last = n
		q.mu.Lock()
		x.part = part
		q.mu.Unlock()
		if _, is, known := q.d.Now(q.where(x)); is || !known {
			there = time.Now()
		} else if time.Since(there) > gone {
			there = time.Now()
			if _, err := q.find(ctx, x); final(err) {
				q.mu.Lock()
				x.stop()
				q.mu.Unlock()
			}
		}
		q.news()
	})
	if err != nil && !q.d.Room(need) {
		return at, q.full(), link.ErrFull
	} else if err != nil {
		return at, cannot, err
	}
	for refused, said := 0, ""; ; {
		at, err = q.put(ctx, x, i)
		if err == nil {
			return at, ready, nil
		} else if errors.Is(err, errChanged) || errors.Is(err, fs.ErrNotExist) {
			return at, waits, err
		}
		pause := again
		if link.Is(err, wire.NotFound) || link.Is(err, wire.Exists) {
			pause = gone // this very moment somebody moves the film, or brings a small copy
		} else if final(err) {
			return at, drops, err
		}
		if errors.As(err, new(*link.Refused)) || errors.Is(err, errArrives) {
			refused++
		}
		if refused > 3 {
			return at, waits, err // the others have their turn, and then we see what has become of it
		}
		if err.Error() != said {
			said = err.Error()
			log.Printf("the small copy of %s has to wait: %s", q.where(x), said)
		}
		select {
		case <-ctx.Done():
			return at, waits, err
		case <-time.After(pause):
		}
	}
}

// full says how a film stands that there is no room for. As long as something is
// being sent there can be room soon. After that, one film has to give way, so
// that the others get theirs.
func (q *Queue) full() state {
	if s := q.d.O.Sending(); s.Files > s.Held {
		return waits
	}
	return cannot
}

// put gives a film the small copy that was made of it, and says where the film is.
func (q *Queue) put(ctx context.Context, x *film, was link.Info) (at string, err error) {
	is, err := q.find(ctx, x)
	if err != nil {
		return "", err
	}
	if !same(is.Entry, was.Entry) {
		return is.Path, errChanged
	}
	old, enough, err := q.has(ctx, is)
	if enough || err != nil {
		return is.Path, err
	}
	dir := path.Join(path.Dir(is.Path), Folder)
	if old != nil {
		p := path.Join(dir, old.Name)
		if now, err := q.d.Stat(ctx, p); err != nil || !same(now.Entry, *old) {
			return is.Path, errChanged
		}
		if err := q.d.Remove(ctx, p, wire.Background); err != nil && !link.Is(err, wire.NotFound) {
			return is.Path, err
		}
	}
	return is.Path, q.d.Save(ctx, path.Join(dir, stem(is.Name)+".mov"), q.made())
}

// same reports whether two entries are the same version of a file. Some disks round
// its time, by up to two seconds.
func same(a, b wire.Entry) bool {
	return a.Size == b.Size && (time.Duration(a.MTime-b.MTime)*time.Millisecond).Abs() <= 2*time.Second
}

// mark is what we write into a small copy, so that it can be told which version
// of a film it shows, also by our app on other computers.
func mark(e wire.Entry) string {
	return fmt.Sprintf("Small copy by Piccolo Drive of a film with %d bytes from %d", e.Size, e.MTime)
}

var marked = regexp.MustCompile(`Small copy by Piccolo Drive of a film with (\d+) bytes from (-?\d+)`)

// has looks for a small copy that a film has already. It is enough if it shows
// this version, or if we have not made it. old is one of ours that shows an
// older version.
func (q *Queue) has(ctx context.Context, i link.Info) (old *wire.Entry, enough bool, err error) {
	alike := func(e wire.Entry) bool {
		return !e.Dir && strings.EqualFold(stem(e.Name), stem(i.Name)) && slices.Contains(kinds, strings.ToLower(path.Ext(e.Name)))
	}
	dir := path.Join(path.Dir(i.Path), Folder)
	all, err := q.d.ReadDir(ctx, dir)
	if link.Is(err, wire.NotFound) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	for _, e := range all {
		if !alike(e) {
			continue
		}
		if e.Arriving {
			return nil, false, errArrives
		}
		shows, err := q.read(ctx, path.Join(dir, e.Name))
		if err != nil || shows == nil || same(*shows, i.Entry) {
			return nil, err == nil, err
		}
		others, err := q.d.ReadDir(ctx, path.Dir(i.Path))
		if err != nil {
			return nil, false, err
		}
		for _, o := range others {
			if alike(o) && !strings.EqualFold(o.Name, i.Name) && same(*shows, o) {
				return nil, false, errOther
			}
		}
		old = &e
	}
	return old, false, nil
}

// read returns the version of the film that a small copy shows, or nil if we have
// not made it.
func (q *Queue) read(ctx context.Context, p string) (*wire.Entry, error) {
	h, err := q.d.Open(ctx, p, false, wire.Background)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	i, err := h.Info(ctx)
	if err != nil {
		return nil, err
	}
	r := &reads{ctx: ctx, h: h}
	m := marked.FindSubmatch(part(r, i.Size, "moov", "udta", "\xa9cmt"))
	if m == nil || r.err != nil {
		return nil, r.err
	}
	e := new(wire.Entry)
	e.Size, _ = strconv.ParseInt(string(m[1]), 10, 64)
	e.MTime, _ = strconv.ParseInt(string(m[2]), 10, 64)
	return e, nil
}

// reads is an open file of the disk as an io.ReaderAt.
type reads struct {
	ctx context.Context
	h   *link.Handle
	err error
}

func (r *reads) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.h.ReadAt(r.ctx, p, off)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}
