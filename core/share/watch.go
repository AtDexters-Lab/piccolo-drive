package share

import (
	"sync"
	"time"
)

// watch notices what happens on the disk without us: the owner has it on a
// computer and works on it, or copies something there. It only looks at
// folders that somebody has asked for lately, because there can be very many
// others. Asking the disk itself works with every kind of disk.
type watch struct {
	mu   sync.Mutex
	dirs map[string]*watched // by path on the disk
}

type watched struct {
	mtime time.Time // when its list last changed, as far as the others know
	again time.Time // when to look once more although that has not changed
	asked time.Time // when somebody last wanted to see it
}

const (
	watchEvery = 2 * time.Second
	watchFor   = 10 * time.Minute
	watchMost  = 3000
)

func (w *watch) listed(rel string, mtime time.Time) {
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.dirs) >= watchMost && w.dirs[rel] == nil {
		for k, x := range w.dirs {
			if now.Sub(x.asked) > watchFor/10 {
				delete(w.dirs, k)
			}
		}
	}
	if w.dirs == nil || len(w.dirs) >= watchMost {
		w.dirs = map[string]*watched{}
	}
	x := &watched{mtime: mtime, asked: now}
	if mtime.Nanosecond() == 0 && now.Sub(mtime) < 3*time.Second {
		x.again = now.Add(3 * time.Second) // this disk counts in whole seconds
	}
	w.dirs[rel] = x
}

// tell says that we have changed something in a folder.
func (s *Server) tell(dir string) {
	s.ours(dir)
	s.feed.tell(outside(dir))
}

// ours notes that the last change in a folder was our own.
func (s *Server) ours(dir string) {
	fi, err := s.root.Stat(dir)
	if err != nil {
		return
	}
	s.watch.mu.Lock()
	defer s.watch.mu.Unlock()
	if x := s.watch.dirs[dir]; x != nil {
		x.mtime = fi.ModTime()
	}
}

func (s *Server) watching() {
	t := time.NewTicker(watchEvery)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.lookAround()
		}
	}
}

func (s *Server) lookAround() {
	now := time.Now()
	s.watch.mu.Lock()
	dirs := make(map[string]watched, len(s.watch.dirs))
	for rel, x := range s.watch.dirs {
		if now.Sub(x.asked) > watchFor {
			delete(s.watch.dirs, rel)
			continue
		}
		dirs[rel] = *x
	}
	s.watch.mu.Unlock()
	for rel, x := range dirs {
		s.shape.RLock() // so nothing of our own is half done
		fi, err := s.root.Stat(rel)
		s.shape.RUnlock()
		if err == nil && fi.ModTime().Equal(x.mtime) && (x.again.IsZero() || now.Before(x.again)) {
			continue
		}
		s.watch.mu.Lock()
		if y := s.watch.dirs[rel]; y == nil || *y != x {
			s.watch.mu.Unlock()
			continue // somebody has asked for it since, or it was us
		} else if err != nil {
			delete(s.watch.dirs, rel)
		} else {
			y.mtime, y.again = fi.ModTime(), time.Time{}
		}
		s.watch.mu.Unlock()
		s.feed.tell(outside(rel))
	}
}
