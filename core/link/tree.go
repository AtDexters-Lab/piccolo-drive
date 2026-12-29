package link

import (
	"cmp"
	"context"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// fold makes names comparable the way Windows compares them.
func fold(s string) string { return strings.ToLower(s) }

// within reports whether something is below a folder.
func within(p, dir string) bool { return strings.HasPrefix(fold(p), fold(dir)+"/") }

// Tree remembers the folders it has seen. As long as the box tells us about
// changes, they are right without asking again, so opening a folder a second
// time costs nothing.
type Tree struct {
	r *Remote

	mu     sync.Mutex
	dirs   map[string]*folder // by folded path
	live   bool               // the box is telling us about changes
	lost   time.Time          // when it stopped doing that
	hello  wire.Hello
	gone   map[string]bool     // what we deleted, while the box may still list it
	vacant map[string]*vacated // by folded path, see Vacate
	cut    time.Time           // when we last deleted or renamed a folder
	onDir  func(dir string, before, after []wire.Entry)
	onLive func(live bool)
}

type folder struct {
	path    string
	ents    []wire.Entry
	index   map[string]int // folded name to position in ents
	at      time.Time
	asked   time.Time // when the box last told us what is in it
	used    time.Time
	stale   bool
	edited  time.Time // when we last changed something in it ourselves
	put     time.Time // when that was something new
	told    time.Time // when the box last said that it has changed
	known   bool
	loader  chan struct{}
	err     error
	since   map[string]*wire.Entry // what we have changed since the loader began, see amended
	paid    time.Time              // until when the lists we got so far keep it from asking again
	resting bool                   // it asks again when that is over
}

// inUse reports whether a window may still show the folder.
func (f *folder) inUse() bool { return time.Since(f.used) < 10*time.Minute }

func NewTree(r *Remote) *Tree {
	return &Tree{r: r, dirs: map[string]*folder{}, gone: map[string]bool{}, vacant: map[string]*vacated{}}
}

// Start connects and keeps listening for changes until ctx ends.
func (t *Tree) Start(ctx context.Context) error {
	h, err := t.r.Hello(ctx)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.hello, t.live = h, true
	t.mu.Unlock()
	go t.listen(ctx)
	return nil
}

// Hello returns what is known about the disk.
func (t *Tree) Hello() wire.Hello {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.hello
}

// fits reports whether the disk takes a name. Windows allows 255 letters. Many
// disks allow 255 bytes, and an Indian letter has three.
func (t *Tree) fits(name string) bool {
	return len(name) <= 255 || !t.Hello().Tight && len(utf16.Encode([]rune(name))) <= 255
}

// Live reports whether the box answers.
func (t *Tree) Live() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.live
}

// away is how long the box has not answered.
func (t *Tree) away() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.live {
		return 0
	}
	return time.Since(t.lost)
}

// Watch calls f when somebody else changed a folder we know.
func (t *Tree) Watch(f func(dir string, before, after []wire.Entry)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.onDir = f
}

// OnLive calls f when the box stops answering, and when it answers again.
func (t *Tree) OnLive(f func(live bool)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.onLive = f
}

func (t *Tree) setLive(v bool) {
	t.mu.Lock()
	was := t.live
	t.live = v
	if was && !v {
		t.lost = time.Now()
	}
	f := t.onLive
	t.mu.Unlock()
	if was != v && f != nil {
		f(v)
	}
}

// learn notes what can be new after the box has started again, perhaps with a newer program.
func (t *Tree) learn(n wire.Hello) {
	t.mu.Lock()
	t.hello.Lookup, t.hello.Pairs, t.hello.ReadOnly = n.Lookup, n.Pairs, n.ReadOnly
	t.mu.Unlock()
}

func (t *Tree) listen(ctx context.Context) {
	const least = 500 * time.Millisecond
	pause := least
	for ctx.Err() == nil {
		h, c, err := t.Hello(), wire.Changes{}, error(nil)
		if !t.Live() {
			// The box answers what we ask next only when something has changed.
			var n wire.Hello
			if n, err = t.r.Hello(ctx); err == nil {
				t.learn(n)
				t.setLive(true)
				t.mu.Lock()
				for _, f := range t.dirs {
					if f.stale && f.inUse() {
						t.askLocked(ctx, f) // that was not possible until now
					}
				}
				t.mu.Unlock()
			}
		}
		if err == nil {
			c, err = t.r.Changes(ctx, h.Epoch, h.Seq)
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			t.setLive(false)
			if t.r.rest(ctx, pause) {
				pause = 0
			}
			pause = max(least, min(pause*2, 8*time.Second))
			continue
		}
		pause = least
		t.mu.Lock()
		t.hello.Epoch, t.hello.Seq = c.Epoch, c.Seq
		if c.Free > 0 {
			t.hello.Free = c.Free
		}
		mark := func(f *folder) {
			f.stale, f.told = true, time.Now()
			if f.inUse() {
				t.askLocked(ctx, f) // also tells File Explorer when it is there
			}
		}
		if c.Reset {
			for _, f := range t.dirs {
				mark(f)
			}
		}
		for _, d := range c.Dirs {
			if f := t.dirs[fold(d)]; f != nil {
				mark(f)
			} else {
				t.cut = time.Now() // a listing that is on its way may be older
			}
		}
		t.mu.Unlock()
		t.setLive(true)
		if c.Reset { // perhaps the box has learned something new
			if n, err := t.r.Hello(ctx); err == nil {
				t.learn(n)
			}
		}
	}
}

// real finds a folder however its path is spelled, without asking the box
// about folders that are not there.
func (t *Tree) real(ctx context.Context, p string) (*folder, error) {
	t.mu.Lock()
	f := t.dirs[fold(p)]
	t.mu.Unlock()
	if f == nil && p != "/" {
		at, e, err := t.Find(ctx, p)
		if err != nil {
			return nil, err
		}
		if !e.Dir {
			return nil, &Refused{wire.Problem{Code: wire.NotFound, Text: p}}
		}
		p = at
	}
	return t.folder(ctx, p)
}

// Dir returns the content of a folder, from memory when possible.
func (t *Tree) Dir(ctx context.Context, p string) ([]wire.Entry, error) {
	f, err := t.real(ctx, p)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if slices.ContainsFunc(f.ents, t.isGone) {
		return slices.DeleteFunc(slices.Clone(f.ents), t.isGone), nil
	}
	return f.ents, nil
}

func (t *Tree) isGone(e wire.Entry) bool { return e.Ver != "" && t.gone[saveOf(e.Ver)] }

// saveOf is what all versions of one upload have in common.
func saveOf(ver string) string { return cmp.Or(wire.UploadOf(ver), ver) }

func (t *Tree) folder(ctx context.Context, p string) (*folder, error) {
	k := fold(p)
	for {
		t.mu.Lock()
		f := t.dirs[k]
		if f == nil {
			f = &folder{path: p, stale: true}
			t.dirs[k] = f
		}
		f.used = time.Now()
		fresh := f.known && !f.stale && (t.live || time.Since(f.at) < 3*time.Second)
		if fresh || f.known && !t.live {
			if t.live && time.Since(f.asked) > renewal {
				t.askLocked(ctx, f)
			}
			t.mu.Unlock()
			return f, nil // without the box, what we know is the best we have
		}
		if !t.askLocked(ctx, f) {
			t.mu.Unlock()
			return f, nil // we have asked a moment ago, and soon will again
		}
		wait := f.loader
		known := f.known
		t.mu.Unlock()
		var slow <-chan time.Time
		if known {
			slow = time.After(1500 * time.Millisecond)
		}
		select {
		case <-wait:
		case <-slow:
			return f, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		t.mu.Lock()
		err, known := f.err, f.known
		t.mu.Unlock()
		if err != nil && (!known || Is(err, wire.NotFound)) {
			return nil, err
		}
		if known {
			return f, nil
		}
	}
}

// renewal is how often a folder is asked for again while somebody uses it. The
// box only tells us what the owner does there if we have asked lately.
const renewal = 4 * time.Minute

// askLocked asks the box what is in a folder, and says whether that is under
// way. Somebody who copies a thousand files into it changes it a thousand times,
// and a box with a small processor needs a tenth of a second to list them all.
// So with every list the folder uses up some time, the more the longer the list
// is. When it is a second ahead it rests, and asks again after that.
func (t *Tree) askLocked(ctx context.Context, f *folder) bool {
	if f.loader != nil {
		return true
	}
	if rest := time.Until(f.paid.Add(-time.Second)); f.known && rest > 0 {
		if !f.resting {
			f.resting = true
			time.AfterFunc(rest, func() {
				t.mu.Lock()
				defer t.mu.Unlock()
				f.resting = false
				t.againLocked(ctx, f)
			})
		}
		return false
	}
	f.loader, f.since = make(chan struct{}), nil
	go t.load(context.WithoutCancel(ctx), f)
	return true
}

// againLocked asks once more if something has changed since we last did.
func (t *Tree) againLocked(ctx context.Context, f *folder) {
	if f.stale && t.live && t.dirs[fold(f.path)] == f {
		t.askLocked(ctx, f)
	}
}

func (t *Tree) load(ctx context.Context, f *folder) {
	var tell func()
	began := time.Now()
	t.mu.Lock()
	f.stale = false
	t.mu.Unlock()
	ls, err := t.r.Dir(ctx, f.path, false)
	t.mu.Lock()
	f.err = err
	good := err == nil && len(ls) == 1
	if good {
		f.asked = began
		if f.paid.Before(began) {
			f.paid = began
		}
		f.paid = f.paid.Add(min(time.Duration(len(ls[0].Entries))*300*time.Microsecond, 5*time.Second))
		// The list may be older than what we have changed since. It may also be
		// newer, so the box is asked again.
		tell = t.putLocked(f, amended(ls[0].Entries, f.since))
		f.stale = f.stale || len(f.since) > 0
	} else {
		f.stale = true
		if Is(err, wire.NotFound) {
			f.known, f.ents, f.index = false, nil, nil
			if t.dirs[fold(f.path)] == f {
				delete(t.dirs, fold(f.path))
			}
		}
	}
	close(f.loader)
	f.loader, f.since = nil, nil
	if good {
		t.againLocked(ctx, f)
	}
	more := false
	for _, e := range f.ents {
		if e.Dir && !e.Hidden && t.dirs[fold(path.Join(f.path, e.Name))] == nil {
			more = true
		}
	}
	t.mu.Unlock()
	if tell != nil {
		tell()
	}
	if err == nil && more {
		t.inside(ctx, f.path)
	}
}

// amended is a list with some changes, by folded name. What is nil has gone.
func amended(ents []wire.Entry, changes map[string]*wire.Entry) []wire.Entry {
	if len(changes) == 0 {
		return ents
	}
	out := make([]wire.Entry, 0, len(ents)+len(changes))
	for _, e := range ents {
		if _, ok := changes[fold(e.Name)]; !ok {
			out = append(out, e)
		}
	}
	for _, e := range changes {
		if e != nil {
			out = append(out, *e)
		}
	}
	return out
}

// inside fetches the folders right below p, so the next click finds them here.
func (t *Tree) inside(ctx context.Context, p string) {
	began := time.Now()
	ls, err := t.r.Dir(ctx, p, true)
	if err != nil {
		return
	}
	var tell []func()
	t.mu.Lock()
	for _, l := range ls {
		k := fold(l.Path)
		f := t.dirs[k]
		if f == nil {
			if t.cut.After(began) {
				continue // it may not be there any more
			}
			f = &folder{path: l.Path, used: began}
			t.dirs[k] = f
		} else if f.loader != nil || f.known && !f.stale || f.edited.After(began) || f.told.After(began) {
			continue
		}
		f.stale, f.asked = false, began
		if fn := t.putLocked(f, l.Entries); fn != nil {
			tell = append(tell, fn)
		}
	}
	t.mu.Unlock()
	for _, fn := range tell {
		fn()
	}
}

// putLocked stores a listing and returns what to run to announce it.
func (t *Tree) putLocked(f *folder, ents []wire.Entry) func() {
	before, known := f.ents, f.known
	ents = slices.DeleteFunc(ents, func(e wire.Entry) bool {
		return t.isGone(e) || len(t.vacant) > 0 && t.vacant[fold(path.Join(f.path, e.Name))] != nil
	})
	sort.Slice(ents, func(i, j int) bool { return fold(ents[i].Name) < fold(ents[j].Name) })
	f.ents, f.known, f.at = ents, true, time.Now()
	f.index = make(map[string]int, len(ents))
	for i, e := range ents {
		f.index[fold(e.Name)] = i
	}
	if on := t.onDir; on != nil && known {
		p := f.path
		return func() { on(p, before, ents) }
	}
	return nil
}

// missing says that there is no such name in a folder where this computer is
// putting files right now, without waiting for the next list. A program that
// makes many files asks for each of them first, and the change the box has told
// us about is most likely the file before.
func (t *Tree) missing(ctx context.Context, dir, name string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.dirs[fold(dir)]
	if f == nil || !f.known || !f.stale || !t.live || time.Since(f.put) > 5*time.Second {
		return false
	}
	if _, there := f.index[name]; there {
		return false
	}
	f.used = time.Now()
	t.askLocked(ctx, f)
	return true
}

// Find looks a path up and returns it the way it is really written.
func (t *Tree) Find(ctx context.Context, p string) (real string, e wire.Entry, err error) {
	p = path.Clean(p)
	if p == "/" {
		h := t.Hello()
		return "/", wire.Entry{Name: h.Disk, Dir: true}, nil
	}
	dir, name := path.Split(p)
	dir = path.Clean(dir)
	if t.missing(ctx, dir, fold(name)) {
		return "", e, &Refused{wire.Problem{Code: wire.NotFound, Text: p}}
	}
	f, err := t.real(ctx, dir)
	if err != nil {
		return "", e, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	i, ok := f.index[fold(name)]
	if !ok || t.isGone(f.ents[i]) {
		return "", e, &Refused{wire.Problem{Code: wire.NotFound, Text: p}}
	}
	e = f.ents[i]
	return path.Join(f.path, e.Name), e, nil
}

// Vacate keeps a place free for a moment, whatever somebody else puts there.
// Many programs save a file by moving the older one away and the new one in.
// If somebody else has saved it too, theirs must not come in between.
func (t *Tree) Vacate(p string) {
	t.mu.Lock()
	t.vacateLocked(p)
	t.mu.Unlock()
	t.Forget(p)
}

// StillVacate is for the next thing such a program does: what we ask the box
// for it can take a while. If there is something at p by now, that stays.
func (t *Tree) StillVacate(p string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.vacant[fold(p)] != nil {
		t.vacateLocked(p)
	}
}

// vacated is a place that is kept free.
type vacated struct {
	until time.Time
	end   *time.Timer
}

const vacancy = 2 * time.Second

func (t *Tree) vacateLocked(p string) {
	k, until := fold(p), time.Now().Add(vacancy)
	if v := t.vacant[k]; v != nil {
		v.until = until
		v.end.Reset(vacancy)
		return
	}
	v := &vacated{until: until}
	v.end = time.AfterFunc(vacancy, func() {
		t.mu.Lock()
		last := t.vacant[k] == v && !time.Now().Before(v.until)
		if last {
			delete(t.vacant, k)
		}
		t.mu.Unlock()
		if last {
			t.Again(context.Background(), path.Dir(p))
		}
	})
	t.vacant[k] = v
}

// takeLocked ends that, and says whether the place was kept free.
func (t *Tree) takeLocked(k string) bool {
	v := t.vacant[k]
	if v == nil {
		return false
	}
	v.end.Stop()
	delete(t.vacant, k)
	return true
}

func (t *Tree) Vacant(p string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.vacant[fold(p)] != nil
}

// Occupy says that somebody has put something there.
func (t *Tree) Occupy(p string) {
	t.mu.Lock()
	was := t.takeLocked(fold(p))
	t.mu.Unlock()
	if was {
		t.Again(context.Background(), path.Dir(p))
	}
}

// Put records a file or folder we just made or changed, so it shows at once.
func (t *Tree) Put(dir string, e wire.Entry) {
	t.mu.Lock()
	t.takeLocked(fold(path.Join(dir, e.Name)))
	t.mu.Unlock()
	t.edit(dir, fold(e.Name), &e)
}

// Drop records that a file or folder is gone.
func (t *Tree) Drop(p string) {
	t.Forget(path.Clean(p))
	t.mu.Lock()
	t.cut = time.Now()
	k := fold(path.Clean(p))
	for d := range t.dirs {
		if d == k || strings.HasPrefix(d, k+"/") {
			delete(t.dirs, d)
		}
	}
	for x := range t.vacant {
		if x == k || strings.HasPrefix(x, k+"/") {
			t.takeLocked(x) // the next folder here has its own files
		}
	}
	t.mu.Unlock()
}

// Gone records that a file does not exist any more, wherever the box still
// shows it. It takes a version of it, or the name of the upload.
func (t *Tree) Gone(ver string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.gone) > 5000 {
		clear(t.gone)
	}
	t.gone[saveOf(ver)] = true
}

// Again asks the box what is in a folder, although nothing seems to have
// changed there.
func (t *Tree) Again(ctx context.Context, dir string) {
	t.mu.Lock()
	f := t.dirs[fold(dir)]
	if f != nil {
		f.stale = true
	}
	t.mu.Unlock()
	if f != nil {
		go t.Dir(context.WithoutCancel(ctx), dir)
	}
}

// Renew is like Again, but waits for the answer.
func (t *Tree) Renew(ctx context.Context, dir string) {
	t.mu.Lock()
	if f := t.dirs[fold(dir)]; f != nil {
		f.stale, f.paid = true, time.Time{}
	}
	t.mu.Unlock()
	t.Dir(ctx, dir)
}

// Known looks a file up without asking the box.
func (t *Tree) Known(p string) (e wire.Entry, there bool) {
	e, there, _ = t.Now(p)
	return
}

// Now is Known that also says whether we know what is in that folder.
func (t *Tree) Now(p string) (e wire.Entry, there, known bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.dirs[fold(path.Dir(p))]
	if f == nil || !f.known {
		return e, false, false
	}
	if i, ok := f.index[fold(path.Base(p))]; ok && !t.isGone(f.ents[i]) {
		return f.ents[i], true, true
	}
	return e, false, true
}

// Look says that windows may show something else at p than what is there,
// although the box has not told us about a change.
func (t *Tree) Look(ctx context.Context, p string) {
	t.Dir(ctx, path.Dir(p)) // or we would not know what is there
	t.mu.Lock()
	on := t.onDir
	t.mu.Unlock()
	if on != nil {
		on(path.Dir(p), []wire.Entry{{Name: path.Base(p)}}, nil)
	}
}

// Forget takes a name out of its folder, but not what is below it.
func (t *Tree) Forget(p string) {
	t.edit(path.Dir(p), fold(path.Base(p)), nil)
}

// Empty records a folder we just made.
func (t *Tree) Empty(p string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dirs[fold(p)] == nil {
		f := &folder{path: p, used: time.Now(), edited: time.Now(), asked: time.Now()}
		t.dirs[fold(p)] = f
		t.putLocked(f, nil)
	}
}

// edit puts something at a name, or nothing.
func (t *Tree) edit(dir, name string, e *wire.Entry) {
	t.mu.Lock()
	f := t.dirs[fold(dir)]
	if f == nil {
		t.cut = time.Now() // a listing that is on its way does not know this yet
		t.mu.Unlock()
		return
	}
	f.edited = time.Now()
	if e != nil {
		f.put = f.edited
	}
	if f.loader != nil {
		if f.since == nil {
			f.since = map[string]*wire.Entry{}
		}
		f.since[name] = e
	}
	var lost []wire.Entry // somebody had moved them here, and they were deleted there
	if f.known {
		ents := amended(f.ents, map[string]*wire.Entry{name: e})
		for _, e := range ents {
			if t.isGone(e) {
				lost = append(lost, e)
			}
		}
		t.putLocked(f, ents)
	}
	on, p := t.onDir, f.path
	t.mu.Unlock()
	if len(lost) > 0 && on != nil {
		on(p, lost, nil)
	}
}
