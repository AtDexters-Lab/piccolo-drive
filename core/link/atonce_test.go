package link

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Several programs of both people work at the same moment. Files that begin
// with k are changed in place by programs that keep them open, and renamed,
// but nobody deletes or replaces one. So every change must be there in the end.
// Files that begin with s are saved by renaming, over what is there, and
// deleted now and then. Whatever is on the disk must be what somebody made.
func TestAtOnce(t *testing.T) {
	first, count := uint64(1), uint64(2)
	fmt.Sscanf(os.Getenv("SEEDS"), "%d+%d", &first, &count) // more of them now and then, also while the computer is busy
	for seed := first; seed < first+count; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			atOnce(t, seed)
		})
	}
}

func atOnce(t *testing.T, seed uint64) {
	b := newBox(t, 3000, time.Millisecond)
	who := []string{"raj", "mia"}
	ds := []*Disk{b.disk("raj", t.TempDir()), b.disk("mia", t.TempDir())}
	var mu sync.Mutex
	var log []string
	began := time.Now()
	note := func(f string, a ...any) {
		x := fmt.Sprintf("%7.3f ", time.Since(began).Seconds()) + fmt.Sprintf(f, a...)
		mu.Lock()
		log = append(log, x)
		mu.Unlock()
		b.mu.Lock()
		b.log = append(b.log, "    "+x)
		b.mu.Unlock()
	}
	defer func() {
		if t.Failed() {
			b.mu.Lock()
			t.Log("BOX\n" + strings.Join(b.log, "\n"))
			b.mu.Unlock()
		}
	}()
	must, made := map[uint64]string{}, map[uint64][]uint64{}
	tag := uint64(0)
	next := func() uint64 { mu.Lock(); defer mu.Unlock(); tag++; return seed<<32 + tag }
	for i, d := range ds {
		d.O.Watch(func(e Event) { note("%s is told %v %s %s", who[i], e.Kind, e.Path, e.To) })
	}
	for i := range 14 {
		x := next()
		p := fmt.Sprintf("/k%d", i)
		save(t, ds[i%2], p, paper(x, 200+1000*i))
		must[x] = "the beginning of " + p
	}
	sent(t, ds...)
	until(t, "both see them", func() bool {
		return len(names(t, ds[0], "/")) == len(names(t, ds[1], "/")) && strings.Count(names(t, ds[0], "/"), "|") == 13
	})
	stop := time.Now().Add(12 * time.Second)
	var wg sync.WaitGroup
	var ends []func()
	list := func(d *Disk, kind string) (all []string) {
		ctx, end := context.WithTimeout(context.Background(), 10*time.Second)
		defer end()
		es, _ := d.ReadDir(ctx, "/")
		for _, e := range es {
			if strings.HasPrefix(e.Name, kind) && !strings.HasSuffix(e.Name, ".tmp") && !e.Dir {
				all = append(all, "/"+e.Name)
			}
		}
		return
	}
	program := func(n uint64, f func(r *rand.Rand)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed, n))
			for time.Now().Before(stop) {
				f(r)
				time.Sleep(time.Duration(r.IntN(40)) * time.Millisecond)
			}
		}()
	}
	for i, d := range ds {
		n := uint64(10 * i)
		// One that keeps files open and changes them.
		var open []*Handle
		program(n+1, func(r *rand.Rand) {
			ctx, end := context.WithTimeout(context.Background(), 10*time.Second)
			defer end()
			if len(open) == 0 || len(open) < 4 && r.IntN(3) == 0 {
				all := list(d, "k")
				if len(all) == 0 {
					return
				}
				p := all[r.IntN(len(all))]
				h, err := d.Open(ctx, p, true, wire.Waiting)
				note("%s opens %s: %v", who[i], p, err)
				if err == nil {
					if _, err := h.ReadAt(ctx, make([]byte, paperHead), 0); err != nil {
						note("%s cannot read it: %v", who[i], err)
						h.Close()
						return
					}
					open = append(open, h)
				}
				return
			}
			k := r.IntN(len(open))
			h := open[k]
			is, err := h.Info(ctx)
			if err != nil {
				t.Errorf("%s: a file that nobody deletes is gone: %v", who[i], err)
				open = slices.Delete(open, k, k+1)
				return
			}
			c := make([]byte, is.Size)
			if _, err = h.ReadAt(ctx, c, 0); err == nil {
				has, ok := tagsOf(c)
				if !ok {
					t.Errorf("%.3f %s has %d bytes open that nobody wrote, at %s", time.Since(began).Seconds(), who[i], len(c), is.Path)
				} else if len(has) <= mostEdits {
					x := next()
					if err = noted(ctx, h, has, x); err == nil {
						mu.Lock()
						must[x], made[x] = fmt.Sprintf("%.3f a program of %s changed %s (%x)", time.Since(began).Seconds(), who[i], is.Path, uint32(x)), has
						mu.Unlock()
						if r.IntN(3) == 0 {
							h.Sync()
						}
					}
					note("%s writes %x to %s: %v", who[i], uint32(x), is.Path, err)
				}
			}
			if err != nil || r.IntN(4) == 0 {
				h.Close()
				note("%s closes %s", who[i], is.Path)
				open = slices.Delete(open, k, k+1)
			}
		})
		ends = append(ends, func() {
			for _, h := range open {
				h.Close()
			}
		})
		// One that gives files other names.
		program(n+2, func(r *rand.Rand) {
			ctx, end := context.WithTimeout(context.Background(), 10*time.Second)
			defer end()
			all := list(d, "k")
			if len(all) == 0 {
				return
			}
			p, q := all[r.IntN(len(all))], fmt.Sprintf("/k%d", r.IntN(30))
			if p != q {
				err := d.Rename(ctx, p, q, false, []int{wire.Waiting, wire.Background}[r.IntN(2)])
				note("%s renames %s to %s: %v", who[i], p, q, err)
			}
		})
		// Two that save by renaming, to the same few names.
		for j := range 2 {
			program(n+3+uint64(j), func(r *rand.Rand) {
				ctx, end := context.WithTimeout(context.Background(), 10*time.Second)
				defer end()
				p, x := fmt.Sprintf("/s%d", r.IntN(3)), next()
				tmp := fmt.Sprintf("%s.%s%d.tmp", p, who[i], j)
				tryRead(ctx, d, p)
				if err := trySave(ctx, d, tmp, paper(x, r.IntN(200_000))); err != nil {
					note("%s cannot write %s: %v", who[i], tmp, err)
					return
				}
				err := d.Rename(ctx, tmp, p, true, wire.Waiting)
				note("%s saves %x as %s: %v", who[i], uint32(x), p, err)
			})
		}
		// One that deletes, and one that changes the saved ones in place.
		program(n+6, func(r *rand.Rand) {
			ctx, end := context.WithTimeout(context.Background(), 10*time.Second)
			defer end()
			time.Sleep(200 * time.Millisecond)
			if all := list(d, "s"); len(all) > 0 {
				p := all[r.IntN(len(all))]
				note("%s deletes %s: %v", who[i], p, d.Remove(ctx, p, []int{wire.Waiting, wire.Background}[r.IntN(2)]))
			}
		})
		program(n+7, func(r *rand.Rand) {
			ctx, end := context.WithTimeout(context.Background(), 10*time.Second)
			defer end()
			p := fmt.Sprintf("/s%d", r.IntN(3))
			h, err := d.Open(ctx, p, true, wire.Waiting)
			if err != nil {
				return
			}
			defer h.Close()
			if is, err := h.Info(ctx); err == nil {
				c := make([]byte, is.Size)
				if _, err := h.ReadAt(ctx, c, 0); err != nil {
					return
				}
				has, ok := tagsOf(c)
				if !ok {
					t.Errorf("%.3f %s has %d bytes open that nobody wrote, at %s", time.Since(began).Seconds(), who[i], len(c), is.Path)
				} else if len(has) <= mostEdits {
					x := next()
					err := noted(ctx, h, has, x)
					note("%s changes %s with %x: %v", who[i], is.Path, uint32(x), err)
				}
			}
		})
	}
	ended := make(chan struct{})
	go func() { wg.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(time.Until(stop) + 25*time.Second):
		t.Fatalf("they hang:\n%s", waiting())
	}
	for _, f := range ends {
		f()
	}
	sent(t, ds...)
	time.Sleep(300 * time.Millisecond)
	sent(t, ds...)
	there := map[uint64]string{}
	es, _ := os.ReadDir(b.dir)
	for _, e := range es {
		if e.IsDir() {
			continue
		}
		c, _ := os.ReadFile(filepath.Join(b.dir, e.Name()))
		tags, ok := tagsOf(c)
		if !ok {
			t.Errorf("%s has %d bytes nobody wrote", e.Name(), len(c))
		}
		for k, y := range tags {
			there[y] = e.Name()
			if had := made[y]; had != nil && !slices.Equal(had, tags[:k]) {
				t.Errorf("MIXED UP: %x is in %s after %x, and was made to %x", uint32(y), e.Name(), tags[:k], had)
			}
		}
	}
	n := 0
	for x, what := range must {
		if there[x] == "" {
			t.Errorf("LOST: %s", what)
		} else {
			n++
		}
	}
	t.Logf("%d of %d changes are there; %d files; %d lines", n, len(must), len(es), len(log))
}
