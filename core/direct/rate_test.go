package direct

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/internal/slowline"
)

// busy says, when it is asked at the end, whether this computer had too much else
// to do meanwhile. Then even a short sleep takes long.
func busy(ctx context.Context) func() bool {
	var all, late atomic.Int64
	go func() {
		for ctx.Err() == nil {
			at := time.Now()
			time.Sleep(time.Millisecond)
			if all.Add(1); time.Since(at) > 4*time.Millisecond {
				late.Add(1)
			}
		}
	}()
	return func() bool { return late.Load()*20 > all.Load() }
}

// TestRate measures both directions with real sockets, in a network that only
// this test has, see slowline.Air.
func TestRate(t *testing.T) {
	if !slowline.Own(t) {
		return
	}
	for _, l := range []struct {
		mbit  float64
		delay time.Duration
		lose  int64
		least float64 // Mbit/s
	}{{100, 15 * time.Millisecond, 0, 55}, {30, 25 * time.Millisecond, 0, 18}, {30, 25 * time.Millisecond, 200, 5}} {
		t.Run(fmt.Sprintf("%v Mbit,%v,1 in %d lost", l.mbit, 2*l.delay, l.lose), func(t *testing.T) {
			t.Parallel()
			air, err := slowline.NewAir(l.mbit, l.delay)
			if err != nil {
				t.Fatal(err)
			}
			defer air.Close()
			h, err := New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "PUT" {
					io.Copy(io.Discard, r.Body)
					return
				}
				w.Write(make([]byte, 1<<20))
			}), func() []string { return []string{air.Lookup()} })
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			go h.Run(ctx)
			time.Sleep(100 * time.Millisecond)
			s, err := reach(ctx, system{}, h.Lookup(), through(h), &vain{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			air.Lose.Store(l.lose)
			measure := func(way string) float64 {
				var n atomic.Int64
				var all sync.WaitGroup
				began := time.Now()
				for range 4 {
					all.Go(func() {
						for time.Since(began) < 4*time.Second {
							var b io.Reader
							if way == "PUT" {
								b = bytes.NewReader(make([]byte, 1<<20))
							}
							r, _ := http.NewRequest(way, "https://box/x", b)
							a, err := s.RoundTrip(r)
							if err != nil {
								t.Error(err)
								return
							}
							io.Copy(io.Discard, a.Body)
							a.Body.Close()
							n.Add(1 << 20)
						}
					})
				}
				all.Wait()
				return float64(n.Load()*8) / 1e6 / time.Since(began).Seconds()
			}
			for _, way := range []string{"GET", "PUT"} {
				busy, slow := busy(ctx), true
				// Now and then a packet is lost and then its copy too. That is
				// one pause of a second or two, and not a slow line.
				for try := 0; try < 3 && slow; try++ {
					rate := measure(way)
					t.Logf("%s: %.0f of %v Mbit/s", way, rate, l.mbit)
					slow = rate < l.least
				}
				if slow && !raced {
					if busy() {
						t.Logf("%s is slow, and so is this computer right now", way)
					} else {
						t.Errorf("%s is slow", way)
					}
				}
			}
		})
	}
}
