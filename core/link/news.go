package link

import (
	"path"
	"slices"
	"sync"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// News is about one name in a folder that some window may show.
type News struct {
	Path string
	Dir  bool
	What What
}

// What there is to say about a name.
type What int

const (
	Came    What = iota // it is there; perhaps it was there before
	Went                // it is not there any more
	Differs             // it is there, with another content
)

// teller tells windows what has changed without a program on this computer
// having done it. Whoever notices a change only says which places to look at
// again. What is there is looked up at the last moment, and once more when the
// windows have heard it. So the last they hear about a place is right, in
// whatever order things have happened.
type teller struct {
	mu      sync.Mutex
	now     func(p string) (e wire.Entry, there, known bool) // does not ask a box
	f       func([]News)                                     // returns when the windows have heard it
	todo    map[string][]News                                // for each place, what windows may show there
	running bool
}

func (t *teller) watch(now func(p string) (e wire.Entry, there, known bool), f func([]News)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.now, t.f = now, f
}

// look says that a folder has changed. It has to be called after the change.
func (t *teller) look(dir string, before, after []wire.Entry) {
	was := make(map[string]wire.Entry, len(before))
	for _, e := range before {
		was[e.Name] = e
	}
	var all []News
	for _, e := range after {
		o, there := was[e.Name]
		delete(was, e.Name)
		if !there || o.Dir != e.Dir || !wire.SameSave(o.Ver, e.Ver) { // windows may have heard that the older one went
			all = append(all, News{path.Join(dir, e.Name), e.Dir, Came})
		} else if !e.Dir && (o.Size != e.Size || o.MTime != e.MTime || o.Ver != e.Ver) {
			all = append(all, News{path.Join(dir, e.Name), false, Differs})
		}
	}
	for _, e := range was {
		all = append(all, News{path.Join(dir, e.Name), e.Dir, Went})
	}
	t.add(all)
}

func (t *teller) add(all []News) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(all) == 0 || t.f == nil {
		return
	}
	if t.todo == nil {
		t.todo = make(map[string][]News, len(all))
	}
	for _, n := range all {
		if k := fold(n.Path); !slices.Contains(t.todo[k], n) {
			t.todo[k] = append(t.todo[k], n)
		}
	}
	if !t.running {
		t.running = true
		go t.run()
	}
}

func (t *teller) run() {
	for {
		t.mu.Lock()
		todo, now, f := t.todo, t.now, t.f
		t.todo = nil
		if len(todo) == 0 || f == nil {
			t.running = false
			t.mu.Unlock()
			return
		}
		t.mu.Unlock()
		var went, came []News
		said := make([]News, 0, len(todo))
		for _, old := range todo {
			n, known := old[0].at(now)
			if !known {
				continue // that folder has gone too, or whoever opens it asks the box
			}
			for _, o := range old {
				if o.Path != n.Path {
					went = append(went, News{o.Path, o.Dir, Went}) // only its capitals have changed
				}
				if n.What == Differs && (o.What != Differs || o.Path != n.Path || o.Dir != n.Dir) {
					n.What = Came
				}
			}
			if n.What == Went {
				went = append(went, n)
			} else {
				came = append(came, n)
			}
			said = append(said, n)
		}
		f(append(went, came...))
		var again []News
		for _, n := range said {
			if x, _ := n.at(now); (x.What == Went) != (n.What == Went) || x.Path != n.Path || x.Dir != n.Dir {
				again = append(again, News{n.Path, n.Dir, Went})
			}
		}
		t.add(again)
	}
}

// at is what is in the same place at this moment.
func (n News) at(now func(p string) (e wire.Entry, there, known bool)) (News, bool) {
	e, there, known := now(n.Path)
	if there {
		return News{path.Join(path.Dir(n.Path), e.Name), e.Dir, Differs}, known
	}
	return News{n.Path, n.Dir, Went}, known
}
