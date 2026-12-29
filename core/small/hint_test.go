package small

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/films"
)

// editor is an editing program.
type editor struct {
	t    *testing.T
	h    *Hint
	id   int
	said []string
}

const gb = 1 << 30

func (e *editor) open(p string) *Use { return e.h.Open(e.id, p, gb) }

// play reads the pictures from the middle of a file for d, each of which takes so long.
func (e *editor) play(l *Use, d, each time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
		began := time.Now()
		time.Sleep(each)
		l.Read(began, gb/2)
	}
	synctest.Wait()
}

// look reads what a file is, as programs do when they add or open it.
func (e *editor) look(files ...string) {
	for _, p := range files {
		l := e.open(p)
		for _, off := range []int64{0, 532, 64 << 10, gb - 1<<20, gb - 100} {
			began := time.Now()
			time.Sleep(400 * time.Millisecond)
			l.Read(began, off)
		}
		l.Close()
		time.Sleep(40 * time.Millisecond)
	}
	synctest.Wait()
}

func (e *editor) heard(want ...string) {
	e.t.Helper()
	if !slices.Equal(e.said, want) {
		e.t.Fatalf("said %q, want %q", e.said, want)
	}
	e.said = nil
}

const slow, fast = 400 * time.Millisecond, 5 * time.Millisecond

func TestHint(t *testing.T) {
	const a, small, b, other = "/Disk/Day 1/A.mov", "/Disk/Day 1/Proxy/A.mov", "/Disk/Day 2/B.MXF", "/Disk/Day 2/proxy/b.mp4"
	for name, f := range map[string]func(e *editor){
		"waits": func(e *editor) {
			e.look(a, small)
			l := e.open(a)
			e.play(l, 4*time.Second, slow)
			e.heard()
			e.play(l, 2*time.Second, slow)
			e.heard(a)
			e.play(l, time.Hour, slow)
			e.heard() // once is enough
			l.Close()
			time.Sleep(time.Second)
			e.look(b, other)
			e.play(e.open(b), time.Hour, slow)
			e.heard() // in the next project, too
			e.id++    // the program was started again
			e.look(b, other)
			e.play(e.open(b), time.Minute, slow)
			e.heard(b)
		},
		"uses them": func(e *editor) {
			e.look(a, small)
			x := e.open(small)
			e.play(x, time.Second, slow)
			l := e.open(a)
			x.Close()
			e.play(l, time.Hour, slow) // it makes the finished film
			l.Close()
			time.Sleep(40 * time.Millisecond)
			l = e.open(a)
			e.play(l, time.Hour, slow)
			e.heard()
			l.Close()
			time.Sleep(240 * time.Millisecond)
			e.look(a, small) // a new project
			l = e.open(a)
			e.play(l, time.Minute, slow)
			e.heard(a)
			x = e.open(small) // now it is set to use them
			e.play(x, time.Second, slow)
			x.Close()
			l.Close()
			time.Sleep(time.Second)
			e.look(b, other) // and another project
			e.play(e.open(b), time.Minute, slow)
			e.heard(b)
		},
		"somebody only looks at a film": func(e *editor) {
			l := e.open(a)
			e.play(l, time.Hour, slow)
			e.look(b, other) // adds another one
			e.play(l, time.Hour, slow)
			e.heard()
		},
		"and adds it while it plays": func(e *editor) {
			l := e.open(a)
			e.play(l, time.Minute, slow)
			e.open(small).Close()
			e.play(l, time.Hour, slow)
			time.Sleep(time.Second)
			e.play(l, time.Hour, slow)
			e.play(e.open(a), time.Hour, fast)
			e.heard()
			time.Sleep(3 * time.Second)
			l = e.open(a) // now the project shows it
			e.play(l, 4*time.Second, slow)
			e.heard()
			e.play(l, 2*time.Second, slow)
			e.heard(a)
		},
		"looks at one of the last project": func(e *editor) {
			e.look(a, small)
			time.Sleep(240 * time.Millisecond)
			e.play(e.open(a), time.Hour, slow)
			e.heard()
		},
		"fast line": func(e *editor) {
			e.look(a, small)
			e.play(e.open(a), time.Hour, fast)
			e.heard()
		},
		"now and then": func(e *editor) {
			e.look(a, small)
			l := e.open(a)
			for range 100 {
				e.play(l, 2*time.Second, slow)
				time.Sleep(9 * time.Second)
			}
			e.heard()
		},
		"many films are added": func(e *editor) {
			for range 200 {
				e.look(a, small, b, other)
			}
			e.heard()
		},
		"reads a lot at the same time": func(e *editor) {
			e.look(a, small)
			l := e.open(a)
			for range 8 {
				began := time.Now()
				time.Sleep(4 * time.Second)
				for range 20 {
					l.Read(began, gb/2)
				}
				time.Sleep(7 * time.Second)
			}
			synctest.Wait()
			e.heard()
		},
		"one that takes very long": func(e *editor) {
			e.look(a, small)
			e.play(e.open(a), time.Second, 20*time.Second)
			e.heard(a)
		},
		"two programs": func(e *editor) {
			e.play(e.open(small), time.Second, slow)
			e.id++
			e.play(e.open(a), time.Minute, slow)
			e.heard()
			e.look(small)
			e.play(e.open(a), time.Minute, slow)
			e.heard(a)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := &editor{t: t, id: 1}
				e.h = NewHint(func(film string) { e.said = append(e.said, film) })
				f(e)
			})
		})
	}
	h := NewHint(nil)
	for _, p := range []string{"/Disk/a.txt", "/Disk/Proxy/a.txt", "/Disk/Proxies/A.mov", "/Disk/.A.mov"} {
		if h.Open(1, p, gb) != nil {
			t.Errorf("%s is neither a film nor a small copy", p)
		}
	}
	for p, small := range map[string]bool{"/Disk/A.BRAW": false, "/Disk/proxy/A.MP4": true} {
		if l := h.Open(1, p, gb); l == nil || l.small != small || films.Stem(l.film) != "/Disk/A" {
			t.Errorf("%s: %+v", p, l)
		}
	}
}
