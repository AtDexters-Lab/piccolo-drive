package share

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// feed tells connected computers which folders changed.
type feed struct {
	mu   sync.Mutex
	seq  uint64
	ring []event // oldest first
	wake chan struct{}
}

type event struct {
	seq uint64
	dir string
}

const feedKeeps = 8192

func newFeed() *feed { return &feed{wake: make(chan struct{})} }

func (f *feed) tell(dir string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	f.ring = append(f.ring, event{f.seq, dir})
	if len(f.ring) > feedKeeps {
		f.ring = append([]event(nil), f.ring[len(f.ring)-feedKeeps/2:]...)
	}
	close(f.wake)
	f.wake = make(chan struct{})
}

// nudge makes those who wait look again whether there is something else.
func (f *feed) nudge() {
	f.mu.Lock()
	defer f.mu.Unlock()
	close(f.wake)
	f.wake = make(chan struct{})
}

func (f *feed) now() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seq
}

// since waits until something changed after seq, until there is something else to
// say, or until the time is up.
func (f *feed) since(ctx context.Context, seq uint64, wait time.Duration, other func() bool) (now uint64, dirs []string, reset bool) {
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		f.mu.Lock()
		if seq > f.seq || len(f.ring) > 0 && f.ring[0].seq > seq+1 {
			now = f.seq
			f.mu.Unlock()
			return now, nil, true
		}
		if f.seq > seq {
			seen := map[string]bool{}
			for _, e := range f.ring {
				if e.seq > seq && !seen[e.dir] {
					seen[e.dir] = true
					dirs = append(dirs, e.dir)
				}
			}
			now = f.seq
			f.mu.Unlock()
			return now, dirs, false
		}
		wake := f.wake
		f.mu.Unlock()
		if other() {
			return seq, nil, false
		}
		select {
		case <-wake:
		case <-t.C:
			return seq, nil, false
		case <-ctx.Done():
			return seq, nil, false
		}
	}
}

// gate lets reads somebody is waiting for go before reads that are only a guess.
type gate struct {
	waiting atomic.Int32
	moved   atomic.Int64 // when one of those was last being sent, in nanoseconds
	used    atomic.Int64 // when somebody last read or sent anything, except for spare reads
}

func (g *gate) use() { g.used.Store(time.Now().UnixNano()) }

// quiet reports whether nobody uses the disk, so that there can be spare reads.
func (g *gate) quiet() bool {
	return time.Since(time.Unix(0, g.used.Load())).Abs() > Pace.Idle // the clock can have been put right
}

func (g *gate) enter(class int) func() {
	if class < wire.Spare {
		g.use()
	}
	if class > 0 {
		return func() {}
	}
	g.waiting.Add(1)
	g.moved.Store(time.Now().UnixNano())
	return func() { g.waiting.Add(-1) }
}

// step holds a less urgent read back while an urgent one is being sent, but
// never for long, so it cannot starve. An urgent one that does not move,
// because the other computer has gone to sleep, holds nobody back.
func (g *gate) step(class int) {
	if class < wire.Spare {
		g.use()
	}
	if class <= 0 {
		g.moved.Store(time.Now().UnixNano())
		return
	}
	for i := 0; i < 60 && g.waiting.Load() > 0 && time.Now().UnixNano()-g.moved.Load() < int64(500*time.Millisecond); i++ {
		time.Sleep(4 * time.Millisecond)
	}
}
