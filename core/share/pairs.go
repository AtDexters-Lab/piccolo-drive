package share

import (
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/films"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Editing programs find the small copy of a film by its name and its place, see package
// films. When somebody moves a film or gives it another name, the copy would stay behind,
// and when somebody replaces a film, the copy would show the older one. Nobody thinks of
// that, so the box looks after it: once a folder has been left alone for a moment, and
// from time to time all over the disk. It does not act at once, because a program that
// moves many files may be about to move the copies too.
//
// A copy says itself which film it shows. Only copies that our app has made, and that
// were added through a link, are ever touched. Nothing is deleted: a copy that shows an
// older film goes aside like any file that is replaced. If a program has only changed
// parts of the film since, or that is not known, the copy stays until there is a better
// one. Mostly a program has written something about the film into it, and the pictures are
// the same.

// Pace is how soon the box looks after films and their small copies. Only tests change it.
var Pace = struct {
	Quiet time.Duration // how long a folder has to be left alone. Our app waits longer, see package small.
	Most  time.Duration // after this it is looked at although somebody is still busy there, perhaps moving very many files
	First time.Duration // when all of the disk is looked at after the start
	Again time.Duration // and after how long once more
	Empty time.Duration // when a folder goes after its last small copy
	Own   time.Duration // how long the computer that has added a film has time to make the copy itself; see lend.go
	Idle  time.Duration // when others may fetch one, after somebody has used the disk. Whoever plays a film often stops reading for a moment.
}{2500 * time.Millisecond, 10 * time.Minute, time.Minute, 24 * time.Hour, time.Minute, time.Hour, 2 * time.Second}

// pairs is what we know about films and their small copies.
type pairs struct {
	mu      sync.Mutex
	marks   map[string]shown     // what small copies show, by their version
	heavy   map[string]bool      // films that are too big without a small copy, by their version
	none    map[string]string    // why films are to have no copy, see never
	changed bool                 // none is not on the disk like this
	lacking map[string][]film    // films that need a copy, by their folder
	back    map[string]time.Time // when an app has made a folder again, only to put a file there
	loans   map[string]loan      // films that a computer is making a copy of, by their version

	pen sync.Mutex // held while none is written down
}

// film is a film that is to have a small copy.
type film struct {
	at string // on the disk
	wire.Entry
	of   []string // the upload that has brought it, and before that those it was, see note.Was
	came int64    // when that was, or 0 if the owner has put it there
}

func (f film) id() films.ID { return films.Of(f.Entry) }

// itself is a name for a film that stays the same when it is moved, or when a program
// changes parts of it. The same film elsewhere on the disk has another one.
func (f film) itself() string {
	if len(f.of) == 0 {
		return f.Ver
	}
	return f.of[0]
}

// smallCopy is a file that can be the small copy of a film.
type smallCopy struct {
	at      string
	ver, by string // empty if the owner has put it there
	added   int64
	shown
}

// shown is the film that a small copy shows. It is not ours if somebody else has made it,
// and then we do not know that.
type shown struct {
	id     films.ID
	upload string // that has brought the film, if one has
	ours   bool
	long   time.Duration // or 0 if that is not known
}

// taken is why a film is to have no small copy: somebody has taken it away. Our app says
// the others.
const taken = "taken"

const noneFile = own + "/films.json"

// away is at the end of the name of a small copy whose place another one gets first. It is
// there for a moment only.
const away = "~moving"

// backFor is how long a folder counts as made again. After that it is somebody's.
const backFor = time.Hour

func (s *Server) openPairs() {
	p := &s.pairs
	p.marks, p.none, p.heavy = map[string]shown{}, map[string]string{}, map[string]bool{}
	p.lacking, p.back, p.loans = map[string][]film{}, map[string]time.Time{}, map[string]loan{}
	b, err := s.root.ReadFile(noneFile)
	if err == nil {
		err = json.Unmarshal(b, &p.none)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("which films are to have no small copy: %v", err)
	}
	if p.none == nil {
		p.none = map[string]string{}
	}
}

// saveNone writes down which films are to have no small copy. If the power goes at this
// moment, that is lost, and these films are looked at once more.
func (s *Server) saveNone() {
	p := &s.pairs
	p.pen.Lock()
	defer p.pen.Unlock()
	p.mu.Lock()
	was, b, err := p.changed, []byte(nil), error(nil)
	if was {
		b, err = json.Marshal(p.none)
	}
	p.changed = false
	p.mu.Unlock()
	if !was {
		return
	}
	if err == nil {
		err = writeWhole(s.root, noneFile, b, false)
	}
	if err != nil {
		log.Printf("which films are to have no small copy could not be noted: %v", err)
		p.mu.Lock()
		p.changed = true // the next time, then
		p.mu.Unlock()
	}
}

// never notes that a film is to have no small copy. If somebody has taken it away, that
// holds for this film, and otherwise for its content, wherever that is.
func (p *pairs) never(f film, why string) {
	k := f.id().String()
	if why == taken {
		k = f.itself()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.none[k] != why {
		p.none[k], p.changed = why, true
	}
}

// why says why a film is to have no small copy. It is empty if that is not so.
func (p *pairs) why(f film) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.whyLocked(f)
}

func (p *pairs) whyLocked(f film) string {
	return cmp.Or(p.none[f.itself()], p.none[f.id().String()])
}

// put notes that a film has a small copy beside it. If somebody has taken one away before,
// it was only to move both, one after the other.
func (p *pairs) put(f film) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if k := f.itself(); p.none[k] == taken {
		delete(p.none, k)
		p.changed = true
	}
}

func isProxy(name string) bool { return strings.EqualFold(name, films.Folder) }

func (s *Server) namesIn(dir string) ([]fs.DirEntry, error) {
	f, err := openDir(s.root, dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

func (s *Server) filmAt(at string) (f film, ok bool) {
	if !films.Wanted(outside(at)) {
		return f, false
	}
	fi, err := s.root.Lstat(at)
	if err != nil || !fi.Mode().IsRegular() {
		return f, false
	}
	f = film{at: at, Entry: s.entry(at, fi)}
	if x, added := s.notes.get(at, fi); added {
		f.of, f.came = append(slices.Clone(x.Was), wire.UploadOf(x.Ver)), x.At
	}
	return f, true
}

// wasBefore returns the uploads that a file was which somebody replaces now, although a
// program has only changed parts of it. It was there in version ver.
func (s *Server) wasBefore(rel, ver string) []string {
	var all []string
	if x, _ := s.notes.about(rel); x.Ver == ver {
		all = slices.Clone(x.Was)
	}
	if all = append(all, wire.UploadOf(ver)); len(all) > mostWas {
		all = slices.Delete(all, 1, 2)
	}
	return all
}

// copyAt returns what has the name of a small copy. Even if that is a folder, or a link
// that the owner has made, no other can have this place.
func (s *Server) copyAt(at string) (c smallCopy, ok bool) {
	fi, err := s.root.Lstat(at)
	if err != nil || !films.Kind(at) {
		return c, false
	}
	c.at = at
	x, added := s.notes.get(at, fi)
	if !added {
		return c, true
	}
	c.ver, c.by, c.added = x.Ver, x.By, x.At
	p := &s.pairs
	p.mu.Lock()
	is, known := p.marks[c.ver]
	p.mu.Unlock()
	if !known {
		f, err := s.root.OpenFile(at, toRead, 0)
		if err != nil {
			return c, true
		}
		defer f.Close()
		if now, err := f.Stat(); err != nil || !os.SameFile(fi, now) {
			return c, true // it is another one by now
		}
		is.id, is.upload, is.ours = films.Shown(f, fi.Size())
		is.long = films.Length(f, fi.Size())
		p.mu.Lock()
		p.marks[c.ver] = is
		p.mu.Unlock()
	}
	c.shown = is
	return c, true
}

// filmsIn lists the films in a folder that have the same name as this one, but for the
// ending. There can be many other files, so those are not even looked at.
func (s *Server) filmsIn(dir, name string) (all []film) {
	names, _ := s.namesIn(dir)
	for _, d := range names {
		if films.Key(d.Name()) == films.Key(name) {
			if f, ok := s.filmAt(path.Join(dir, d.Name())); ok {
				all = append(all, f)
			}
		}
	}
	return all
}

// filmsComing lists those that are on their way there. Their size and time are not final.
func (s *Server) filmsComing(dir string) (all []film) {
	for _, a := range s.arrivals.in(dir) {
		if f := coming(a); films.Wanted(outside(f.at)) {
			all = append(all, f)
		}
	}
	return all
}

func coming(a *arrival) film {
	return film{at: a.place(), Entry: wire.Entry{Ver: a.ver()}, of: []string{a.id}}
}

// copiesFor returns the folder for the small copies of a film, whatever capitals its name
// has, and what is there for this film. full is true if there is one on its way, or if
// that folder cannot be, because something else has its name.
func (s *Server) copiesFor(at string) (dir string, all []smallCopy, full bool) {
	dir = path.Join(path.Dir(at), films.Folder)
	names, _ := s.namesIn(path.Dir(at))
	for _, d := range names {
		if isProxy(d.Name()) {
			dir, full = path.Join(path.Dir(at), d.Name()), !d.IsDir()
			if !full {
				break
			}
		}
	}
	names, _ = s.namesIn(dir)
	for _, d := range names {
		if films.Alike(d.Name(), at) {
			if c, ok := s.copyAt(path.Join(dir, d.Name())); ok {
				all = append(all, c)
			}
		}
	}
	return dir, all, full || slices.ContainsFunc(s.arrivals.in(dir), func(a *arrival) bool { return films.Alike(a.place(), at) })
}

// taking is called when somebody is about to delete something, or to move it. What it
// returns is to be called when that has happened. Who takes the small copy of a film away
// does not want one, so that film gets no other. The caller holds turn.
func (s *Server) taking(rel string) (then func()) {
	var all []film
	switch fi, err := s.root.Lstat(rel); {
	case err != nil || inBin(rel):
	case fi.IsDir() && isProxy(path.Base(rel)):
		had := map[string]bool{}
		names, _ := s.namesIn(rel)
		for _, d := range names {
			if films.Kind(d.Name()) {
				had[films.Key(d.Name())] = true
			}
		}
		names, _ = s.namesIn(path.Dir(rel))
		for _, d := range names {
			if had[films.Key(d.Name())] {
				if f, ok := s.filmAt(path.Join(path.Dir(rel), d.Name())); ok {
					all = append(all, f)
				}
			}
		}
		for _, f := range s.filmsComing(path.Dir(rel)) {
			if had[films.Key(f.at)] {
				all = append(all, f)
			}
		}
	case !fi.IsDir() && isProxy(path.Base(path.Dir(rel))):
		if c, ok := s.copyAt(rel); ok {
			dir := path.Dir(path.Dir(rel))
			for _, f := range append(s.filmsIn(dir, rel), s.filmsComing(dir)...) {
				if films.Alike(rel, f.at) && (c.shows(f) || c.names(f)) { // whoever deletes a wrong one may want the right one
					all = append(all, f)
				}
			}
		}
	}
	return func() {
		for _, f := range all {
			s.pairs.never(f, taken)
		}
	}
}

// shows reports whether a small copy with the right name is one of this film. If somebody
// else has made it, they know.
func (c smallCopy) shows(f film) bool { return !c.ours || c.id.Same(f.id()) }

// names reports whether it says that it was made of this film. Without that it can also be
// one of another film: two cameras can write films of the same size in the same second.
func (c smallCopy) names(f film) bool { return c.upload != "" && slices.Contains(f.of, c.upload) }

// serves reports whether a film that has this one needs no other that was made of it.
func (c smallCopy) serves(f film) bool { return !c.ours || c.names(f) }

// nearly reports whether it is one of this film before a program has changed parts of it.
// Those of older versions of our app, and those of films that the owner has put there, do
// not say which film they were made of. Then it is one, as far as we know, if both are
// equally long, unless another film in the folder is as it says.
func (s *Server) nearly(c smallCopy, f film) bool {
	if !c.ours || c.upload != "" {
		return c.ours && c.names(f)
	} else if c.long == 0 {
		return true
	}
	x, err := s.root.OpenFile(f.at, toRead, 0)
	if err != nil {
		return true
	}
	defer x.Close()
	long := films.Length(x, f.Size)
	return long == 0 || (long-c.long).Abs() < time.Second
}

func (c smallCopy) isAway() bool { return c.ours && strings.HasSuffix(films.Stem(c.at), away) }

// moved follows a folder, so that we know where the films in it are.
func (p *pairs) moved(rel, to string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.back, rel) // somebody has given it a name
	now := map[string][]film{}
	for dir, all := range p.lacking {
		if dir != rel && !strings.HasPrefix(dir, rel+"/") {
			continue
		}
		delete(p.lacking, dir)
		if inBin(to) {
			continue
		}
		dir = to + dir[len(rel):]
		for i, x := range all {
			all[i].at = path.Join(dir, path.Base(x.at))
		}
		now[dir] = all
	}
	maps.Copy(p.lacking, now)
}

// made is called when somebody has made a folder. again is true if an app has only
// done that because the folder of a file has gone that it is sending.
func (p *pairs) made(rel string, again bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if delete(p.back, rel); again {
		p.back[rel] = time.Now()
	}
}

// pairing looks after films and their small copies as long as the box runs.
type pairing struct {
	s    *Server
	seq  uint64               // what we have heard of changes
	todo map[string]spell     // folders that have changed
	left map[string]time.Time // folders that we have taken small copies out of
	all  []string             // folders that are still to be looked at, when it is all of the disk
	next time.Time            // when that is to begin
	gone map[string]bool      // those in none that were not found yet on the way
	some []film               // films without a small copy that are still to be weighed
}

// spell is when something began, and when it last went on.
type spell struct{ first, last time.Time }

func (s *Server) pairing() {
	defer s.running.Add(-1)
	p := pairing{s: s, seq: s.feed.now(), todo: map[string]spell{}, left: map[string]time.Time{}, next: time.Now().Add(Pace.First)}
	for wait := time.Duration(0); ; wait = p.step() {
		seq, dirs, reset := s.feed.since(s.ctx, p.seq, wait, func() bool { return wait == 0 })
		if s.ctx.Err() != nil {
			return
		}
		p.seq = seq
		p.hear(dirs, reset)
	}
}

// hear notes which folders have changed. all is true if more has happened than anybody
// can remember.
func (p *pairing) hear(dirs []string, all bool) {
	now := time.Now()
	if all {
		p.next = now.Add(Pace.Quiet)
	}
	for _, d := range dirs {
		if d = pairOf(d); d == "" {
			continue
		}
		x, ok := p.todo[d]
		if x.last = now; !ok {
			x.first = now
		}
		p.todo[d] = x
	}
}

// pairOf returns the folder on the disk with the films that a change in dir, as people
// see it, is about. It is empty if there are none.
func pairOf(dir string) string {
	if isProxy(path.Base(dir)) {
		dir = path.Dir(dir)
	}
	if wire.InBin(dir) || slices.ContainsFunc(strings.Split(dir, "/"), films.Closed) {
		return ""
	}
	return path.Clean(strings.TrimPrefix(dir, "/"))
}

// step does what is next, and says how long there is nothing to do after that.
func (p *pairing) step() (wait time.Duration) {
	s, now := p.s, time.Now()
	wait = p.next.Sub(now)
	for d, x := range p.todo {
		t := min(x.last.Add(Pace.Quiet).Sub(now), x.first.Add(Pace.Most).Sub(now))
		if t <= 0 {
			delete(p.todo, d)
			p.pair(d)
			s.saveNone()
			return 0
		}
		wait = min(wait, t)
	}
	for d, x := range p.left {
		t := x.Add(Pace.Empty).Sub(now)
		if t <= 0 {
			delete(p.left, d)
			s.tidy(d)
			return 0
		}
		wait = min(wait, t)
	}
	if n := len(p.all); n > 0 {
		more := p.pair(p.all[n-1])
		if s.ctx.Err() != nil {
			return 0 // it was not looked at all of it
		}
		if p.all = append(p.all[:n-1], more...); len(p.all) == 0 {
			s.forgetNone(p.gone)
			s.saveNone()
		}
		return 0
	}
	if n := len(p.some); n > 0 {
		s.weigh(p.some[n-1])
		if p.some = p.some[:n-1]; n == 1 {
			s.saveNone()
		}
		return 0
	}
	if wait > 0 {
		return wait
	}
	p.next = now.Add(Pace.Again)
	p.all, p.gone = []string{"."}, map[string]bool{}
	arriving := s.arrivals.any()
	s.pairs.mu.Lock()
	defer s.pairs.mu.Unlock()
	for k, why := range s.pairs.none {
		if why == taken || !arriving { // nobody knows yet what the content of those will be
			p.gone[k] = true
		}
	}
	clear(s.pairs.marks) // what is still there comes back on the way
	clear(s.pairs.heavy)
	clear(s.pairs.lacking)
	maps.DeleteFunc(s.pairs.back, func(_ string, t time.Time) bool { return time.Since(t) > backFor })
	maps.DeleteFunc(s.pairs.loans, func(_ string, x loan) bool { return len(x.bad) == 0 && now.After(x.until) })
	return 0
}

// weigh finds out whether a film is small enough without a small copy, if it says itself
// how long it is. So nobody has to fetch all of it for that.
func (s *Server) weigh(f film) {
	p := &s.pairs
	p.mu.Lock()
	known := p.heavy[f.Ver]
	p.mu.Unlock()
	if known {
		return
	}
	s.gate.step(wire.Spare)
	if at := s.notes.find(wire.UploadOf(f.Ver)); at != "" {
		f.at = at // somebody has moved it meanwhile
	}
	x, err := s.root.OpenFile(f.at, toRead, 0)
	if err != nil {
		return // it is not there any more, or tomorrow it can be read
	}
	defer x.Close()
	if fi, err := x.Stat(); err != nil || s.entry(f.at, fi).Ver != f.Ver {
		return
	}
	if films.Light(f.Size, films.Length(x, f.Size)) {
		p.never(f, "light")
		return
	}
	p.mu.Lock()
	p.heavy[f.Ver] = true
	p.mu.Unlock()
}

// forgetNone drops films from none that are not on the disk any more.
func (s *Server) forgetNone(gone map[string]bool) {
	s.notes.strike(gone) // they are in a bin, or somebody has moved them past us
	for k := range gone {
		if s.arrivals.get(k) != nil {
			continue // it is still arriving
		}
		s.pairs.mu.Lock()
		delete(s.pairs.none, k)
		s.pairs.changed = true
		s.pairs.mu.Unlock()
	}
}

// pair compares the films in a folder with the small copies beside them. It returns the
// folders in it. Nobody has to wait meanwhile, so everything is looked at once more
// before something is done.
func (p *pairing) pair(dir string) (folders []string) {
	s := p.s
	s.gate.step(wire.Spare)
	names, err := s.namesIn(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		p.gone = nil // nobody knows which films are in there
	}
	var all []film
	var copies []string
	folder, full := false, false // full is as in copiesFor
	for _, d := range names {
		at := path.Join(dir, d.Name())
		if d.IsDir() && isProxy(d.Name()) {
			names, _ := s.namesIn(at)
			for _, d := range names {
				copies = append(copies, path.Join(at, d.Name()))
			}
			folder = true
		} else if isProxy(d.Name()) {
			full = true
		} else if d.IsDir() && !films.Closed(d.Name()) && (dir != "." || !neverShown(d.Name())) {
			folders = append(folders, at)
		} else if f, ok := s.filmAt(at); ok {
			all = append(all, f)
		}
	}
	named, sized := map[string][]film{}, map[int64][]film{}
	for _, f := range all {
		k := films.Key(f.at)
		named[k], sized[f.Size] = append(named[k], f), append(sized[f.Size], f)
		delete(p.gone, f.itself())
		delete(p.gone, f.id().String())
	}
	there, right := map[string]bool{}, map[string]bool{} // small copies with these names
	old := map[string]bool{}                             // films that have one, but of before a program has changed them
	for _, at := range copies {
		s.gate.step(wire.Spare)
		c, ok := s.copyAt(at)
		if s.ctx.Err() != nil {
			return nil
		} else if !ok {
			continue
		}
		k := films.Key(at)
		other := "" // a film here with another name that it is of, if it does not say so itself
		for _, f := range sized[c.id.Size] {
			if c.upload == "" && c.id.Same(f.id()) {
				other = f.at
			}
		}
		var of, mixed []film // those beside it that it can be of
		for _, f := range named[k] {
			there[k] = true
			switch {
			case !c.shows(f) && (other != "" || !s.nearly(c, f)):
			case s.mixedUp(c, f):
				mixed = append(mixed, f)
			default:
				of = append(of, f)
			}
		}
		if c.ours && len(of) == 0 {
			if _, ok := s.filmOf(c.shown); ok || there[k] || c.isAway() { // otherwise its film is gone. Many keep the small copies.
				if p.astray(c, other, len(mixed) > 0) {
					continue
				}
			}
			of = mixed // there is no place for it at its own film
		}
		for _, f := range of {
			if c.shows(f) {
				right[k] = true
			} else {
				old[f.at] = true
			}
			s.pairs.put(f)
		}
	}
	all = slices.DeleteFunc(all, func(f film) bool {
		k := films.Key(f.at)
		has := there[k] && !old[f.at] || right[k] // or a film with the same name has, and there is no place for another
		return has || full && !folder || films.Raw(f.at) || len(s.arrivals.allAt(f.at)) > 0 || s.pairs.why(f) != ""
	})
	s.pairs.mu.Lock()
	if delete(s.pairs.lacking, dir); len(all) > 0 {
		s.pairs.lacking[dir] = all
	}
	s.pairs.mu.Unlock()
	p.some = append(p.some, all...)
	return folders
}

// mixedUp reports whether a small copy beside a film belongs to another one that is like
// it, and has none. That happens when two films change names. If somebody has copied a
// folder with both, the copies there name the first films, but those have their own.
func (s *Server) mixedUp(c smallCopy, f film) bool {
	if c.upload == "" || c.names(f) {
		return false
	}
	x, ok := s.filmOf(c.shown)
	if !ok {
		return false
	}
	// This is where that one mostly has its own. In a moment bring looks for others, too.
	y, ok := s.copyAt(path.Join(path.Dir(x.at), path.Base(path.Dir(c.at)), films.Stem(path.Base(x.at))+path.Ext(c.at)))
	return !ok || !y.serves(x)
}

// astray is for a small copy of ours that shows none of the films beside it, although
// some may have its name, or that belongs to another one. other is as in outdated. If like
// is true, it does show one of them, so it may stay. gone is false if it has to.
func (p *pairing) astray(c smallCopy, other string, like bool) (gone bool) {
	s := p.s
	err := s.inTurn(func() error {
		if now, ok := s.copyAt(c.at); !ok || now != c {
			gone = true // it is another one by now
			return nil
		}
		if f, ok := s.filmOf(c.shown); ok && s.pairs.why(f) != taken {
			if there, err := s.bring(c, f); there || err != nil {
				if gone = err == nil; gone {
					p.left[path.Dir(c.at)] = time.Now()
				}
				return err
			}
		}
		if c.isAway() || !like && s.outdated(c, "", other) {
			err := s.makeWay(c)
			gone = err == nil
			return err
		}
		return nil
	})
	if err != nil && s.ctx.Err() == nil {
		log.Printf("the small copy %s stays where it is: %v", outside(c.at), err)
	}
	return gone
}

// filmOf returns the film that a small copy shows. That is only certain if we know which
// upload has brought it: two cameras can write films of the same size in the same second.
// ok is false if it is not known, or somebody has deleted or replaced it.
func (s *Server) filmOf(is shown) (f film, ok bool) {
	if is.upload == "" {
		return f, false
	}
	if a := s.arrivals.get(is.upload); a != nil {
		f = coming(a)
		return f, films.Wanted(outside(f.at))
	}
	if at := s.notes.find(is.upload); at != "" {
		return s.filmAt(at)
	}
	return f, false
}

// bring puts a small copy beside f, its film. there is false if that cannot be, because
// the film has another one, or a film with the same name has. The caller holds turn.
func (s *Server) bring(c smallCopy, f film) (there bool, err error) {
	dir, all, full := s.copiesFor(f.at)
	if full || slices.ContainsFunc(all, func(y smallCopy) bool { return y.serves(f) }) {
		return false, nil
	}
	for _, y := range all {
		switch x, ok := s.filmOf(y.shown); {
		case ok && path.Dir(x.at) == path.Dir(f.at) && films.Alike(y.at, x.at):
			return false, nil // it is right there: two films have the same name
		case ok:
			// Films have changed names among themselves. Its turn comes in a moment.
			_, err = s.move(person{}, y.at, films.Stem(y.at)+away+path.Ext(y.at), y.ver, "", false, true, false, false)
		case s.outdated(y, f.at, ""): // nothing is better for this film than its own one
			err = s.makeWay(y)
		default:
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	if _, err := s.root.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if err := s.folder(c.by, dir); err != nil {
			return false, err
		}
		s.tell(path.Dir(dir))
	}
	to := path.Join(dir, films.Stem(path.Base(f.at))+path.Ext(c.at))
	log.Printf("%s goes to %s, where its film is", outside(c.at), outside(to))
	_, err = s.move(person{}, c.at, to, c.ver, "", false, true, false, false)
	return err == nil, err
}

// handOn is called when a small copy is to make way for one of the film that is beside it
// now. If its own film has only just got another name or place, it goes there at once, and
// done is true. The caller holds turn.
func (s *Server) handOn(rel, ver string) (done bool) {
	c, ok := s.copyAt(rel)
	if !ok || !c.ours || !wire.Seen(ver, c.ver) {
		return false
	}
	f, ok := s.filmOf(c.shown)
	if !ok || s.pairs.why(f) == taken {
		return false
	}
	there, err := s.bring(c, f) // it is false if it is there already
	return there && err == nil
}

// outdated reports whether there are films with the name of a small copy of ours, and it
// shows none of them, apart from the one at but: that gets a better one. other is a film
// with another name that it may be of, or empty. The caller holds turn.
func (s *Server) outdated(c smallCopy, but, other string) bool {
	dir := path.Dir(path.Dir(c.at))
	x, ok := s.filmAt(other)
	isOther := ok && c.id.Same(x.id())
	all := s.filmsIn(dir, c.at)
	if len(all) == 0 || slices.ContainsFunc(all, func(f film) bool { return f.at != but && (c.shows(f) || !isOther && s.nearly(c, f)) }) {
		return false
	}
	if slices.ContainsFunc(s.arrivals.in(dir), func(a *arrival) bool { return films.Alike(c.at, a.place()) }) {
		return false // it may be of the one that is on its way
	}
	// Our app sends small files first, so it can even be here before we have heard of
	// its film.
	return but != "" || isOther || s.arrivals.get(c.upload) != nil || s.notes.isOver(c.upload) || time.Since(time.UnixMilli(c.added)) > Pace.Again
}

func (s *Server) makeWay(c smallCopy) error {
	log.Printf("%s goes aside, because it is not the one of the film beside it", outside(c.at))
	return s.remove(person{}, c.at, c.ver, false, false)
}

// tidy removes a folder that we have taken a small copy out of, if nothing is left in it.
// When somebody gives a folder another name while an app sends a small copy to it, the app
// makes the old one again. Then that goes, too.
func (s *Server) tidy(dir string) {
	s.inTurn(func() error {
		for {
			if names, err := s.namesIn(dir); err != nil || len(names) > 0 {
				return nil
			}
			if err := s.remove(person{}, dir, "", true, false); err != nil {
				return nil // it is the owner's, or something is on its way there
			}
			dir = path.Dir(dir)
			s.pairs.mu.Lock()
			again := time.Since(s.pairs.back[dir]) < backFor
			s.pairs.mu.Unlock()
			if !again {
				return nil
			}
		}
	})
}
