package link

import (
	"fmt"
	"math/rand/v2"
	"path"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Files come and go while windows are being told, through programs here, for
// which Windows itself tells them, and through others. In the end a window
// that only knows what it was told shows exactly what is there.
func TestNews(t *testing.T) {
	for seed := range uint64(200) {
		var mu sync.Mutex
		there := map[string]wire.Entry{} // by name without capitals
		shows := map[string]string{}
		now := func(p string) (e wire.Entry, ok, known bool) {
			mu.Lock()
			defer mu.Unlock()
			e, ok = there[fold(path.Base(p))]
			return e, ok, true
		}
		window := func(name string, came bool) {
			if came {
				shows[fold(name)] = name
			} else {
				delete(shows, fold(name))
			}
		}
		var tell teller
		slow := rand.New(rand.NewPCG(seed, 99))
		tell.watch(now, func(all []News) {
			time.Sleep(time.Duration(slow.IntN(60)) * time.Microsecond)
			mu.Lock()
			defer mu.Unlock()
			for _, n := range all {
				window(path.Base(n.Path), n.What != Went)
			}
		})
		var wg sync.WaitGroup
		for who := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := rand.New(rand.NewPCG(seed, uint64(who)))
				for range 60 {
					name := string("abc"[r.IntN(3)])
					if r.IntN(4) == 0 {
						name = strings.ToUpper(name)
					}
					e := wire.Entry{Name: name, Dir: r.IntN(5) == 0}
					here := who == 0 // a program on this computer
					mu.Lock()
					was, before := there[fold(name)]
					comes := r.IntN(2) == 0
					if comes {
						there[fold(name)] = e
					} else {
						delete(there, fold(name))
					}
					if here {
						window(name, comes)
					}
					mu.Unlock()
					time.Sleep(time.Duration(r.IntN(40)) * time.Microsecond)
					switch {
					case here:
					case before && comes:
						tell.look("/", []wire.Entry{was}, []wire.Entry{e})
					case before:
						tell.look("/", []wire.Entry{was}, nil)
					case comes:
						tell.look("/", nil, []wire.Entry{e})
					}
				}
			}()
		}
		wg.Wait()
		right := func() bool {
			mu.Lock()
			defer mu.Unlock()
			for k, e := range there {
				if shows[k] != e.Name {
					return false
				}
			}
			return len(shows) == len(there)
		}
		for wait := time.Now(); !right(); time.Sleep(time.Millisecond) {
			if time.Since(wait) > 2*time.Second {
				t.Fatalf("history %d: the window shows %v, and there are %v", seed, shows, there)
			}
		}
	}
}

// A program saves the way many do: it moves the older file away and the new one
// in, and does the same again right when the box has got all of the first one.
// From then on the place is not free any more.
func TestTakenInTheMeantime(t *testing.T) {
	b := newBox(t, 400, time.Millisecond)
	raj := b.disk("raj", t.TempDir())
	names(t, raj, "/")
	ctx, rounds := bg(t), atomic.Int64{}
	go func() {
		for ctx.Err() == nil {
			raj.T.StillVacate("/doc.aep")
			rounds.Add(1)
		}
	}()
	for i := range 10_000 {
		raj.T.Vacate("/doc.aep")
		raj.T.Put("/", wire.Entry{Name: "doc.aep", Ver: fmt.Sprint("f", i), Added: true})
		for n := rounds.Load(); rounds.Load() < n+2; {
			runtime.Gosched()
		}
		if _, there := raj.T.Known("/doc.aep"); !there {
			t.Fatalf("after %d times the file that has just arrived is gone from its folder", i+1)
		}
	}
}
