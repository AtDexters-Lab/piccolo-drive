package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// The owner works on the disk itself while several people work on the same few
// places through the link, every step on the disk is slow, and the box is
// killed over and over, also while it starts. The owner goes on while the box
// is off. Whatever he has saved must be where he put it, as he left it.
func TestOwnerKilled(t *testing.T) {
	strace, err := exec.LookPath("strace")
	if err != nil {
		t.Skip()
	}
	base := os.Getenv("WORK")
	if base == "" {
		base = t.TempDir()
	}
	program := filepath.Join(base, "piccolo-share-owner")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", program, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	first, count := uint64(1), uint64(4)
	fmt.Sscanf(os.Getenv("SEEDS"), "%d+%d", &first, &count)
	kills := 25
	fmt.Sscanf(os.Getenv("KILLS"), "%d", &kills)
	var steps, yes, owned, checks atomic.Int64
	t.Run("seed", func(t *testing.T) {
		for seed := first; seed < first+count; seed++ {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				ownerKilled(t, seed, kills, strace, program, base, &steps, &yes, &owned, &checks)
			})
		}
	})
	t.Logf("%d requests through the link, %d of them did something; the owner saved, moved or deleted %d times; %d looks at his files", steps.Load(), yes.Load(), owned.Load(), checks.Load())
}

type landlord struct {
	t    *testing.T
	r    *rand.Rand
	dir  string
	mu   sync.Mutex
	mine map[string]string // what he has where
	n    int
	log  []string
}

func (o *landlord) note(f string, a ...any) {
	o.log = append(o.log, time.Now().Format("05.000 ")+fmt.Sprintf(f, a...))
}

func place(r *rand.Rand) string {
	return []string{"", "A/", "B/", "A/C/"}[r.IntN(4)] + string(rune('a'+r.IntN(5)))
}

// step is one thing the owner does.
func (o *landlord) step() {
	o.mu.Lock()
	defer o.mu.Unlock()
	p := place(o.r)
	full := filepath.Join(o.dir, p)
	o.n++
	text := fmt.Sprintf("OWNER %d %s", o.n, strings.Repeat("x", o.r.IntN(30)))
	switch o.r.IntN(7) {
	case 0, 1, 2: // as most programs save: a new file takes the place of the older one
		os.MkdirAll(filepath.Dir(full), 0o755)
		tmp := filepath.Join(o.dir, fmt.Sprintf(".owner-%d.tmp", o.n))
		os.WriteFile(tmp, []byte(text), 0o644)
		if err := os.Rename(tmp, full); err == nil {
			o.mine[p] = text
			o.note("saves %s as %q", p, text)
		} else {
			os.Remove(tmp)
		}
	case 3: // over the older one
		f, err := os.OpenFile(full, os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return
		}
		f.WriteString(text)
		f.Close()
		o.note("writes %q into the file that is at %s", text, p)
		// Somebody may have moved that file a moment ago: then it is not at p.
		if x, err := os.ReadFile(full); err == nil && string(x) == text {
			o.mine[p] = text
		} else {
			delete(o.mine, p)
			o.note("   it is not there any more")
		}
	case 4: // delete whatever is there
		if os.Remove(full) == nil {
			delete(o.mine, p)
			o.note("deletes %s", p)
		}
	case 5: // move one of his own
		q := place(o.r)
		if x, ok := o.mine[p]; ok && p != q {
			os.MkdirAll(filepath.Join(o.dir, path.Dir(q)), 0o755)
			if err := os.Rename(full, filepath.Join(o.dir, q)); err == nil {
				delete(o.mine, p)
				o.mine[q] = x
				o.note("moves %s to %s", p, q)
			}
		}
	case 6:
		os.MkdirAll(full, 0o755) // fails if a file is there
		syscall.Rmdir(full)      // and this too
	}
}

// check says which of his files are not as he left them.
func (o *landlord) check() (bad []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for p, want := range o.mine {
		x, err := os.ReadFile(filepath.Join(o.dir, p))
		if err != nil || string(x) != want {
			bad = append(bad, fmt.Sprintf("%s should be %.40q, but is %.40q (%v); it is at %s", p, want, x, err, findText(o.dir, want)))
		}
	}
	return
}

func findText(dir, text string) string {
	out := "nowhere"
	filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if x, _ := os.ReadFile(p); string(x) == text {
				out = strings.TrimPrefix(p, dir)
			}
		}
		return nil
	})
	return out
}

func ownerKilled(t *testing.T, seed uint64, kills int, strace, program, base string, steps, yes, owned, checks *atomic.Int64) {
	r := rand.New(rand.NewPCG(seed, 5))
	dir, err := os.MkdirTemp(base, fmt.Sprintf("o%d-", seed))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if !t.Failed() {
			os.RemoveAll(dir)
		}
	}()
	b := &box{t: t, dir: filepath.Join(dir, "disk"), state: filepath.Join(dir, "state.json")}
	os.MkdirAll(b.dir, 0o755)
	const changes = "renameat,renameat2,mkdirat,unlinkat,utimensat,ftruncate,write,pwrite64"
	slow := func() []string {
		us, sync := []int{300, 1500, 4000}[r.IntN(3)], []int{500, 5000, 30000}[r.IntN(3)]
		return []string{"-D", "-f", "--seccomp-bpf", "-qqq", "-o", "/dev/null", "-e", "trace=" + changes + ",syncfs",
			"-e", fmt.Sprintf("inject=%s:delay_enter=%d", changes, us), "-e", fmt.Sprintf("inject=syncfs:delay_enter=%d", sync), program}
	}
	o := &landlord{t: t, r: rand.New(rand.NewPCG(seed, 6)), dir: b.dir, mine: map[string]string{}}
	var logs sync.Mutex
	var said []string
	for round := range kills {
		b.start(strace, slow()...)
		m := &many{t: t, b: b, hc: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 8}}}
		var wg sync.WaitGroup
		for i := range 5 {
			a := &actor{n: i, r: rand.New(rand.NewPCG(seed, uint64(round*10+i+100)))}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := 0; !m.stop.Load(); k++ {
					what, code, ok := m.anything(a, fmt.Sprintf("s%dr%dp%dn%d", seed, round, i, k))
					if !ok {
						continue
					}
					steps.Add(1)
					if code == "" {
						yes.Add(1)
					}
					logs.Lock()
					said = append(said, fmt.Sprintf("%s person %d %s: %s", time.Now().Format("05.000"), i, what, code))
					said = said[max(0, len(said)-60):]
					logs.Unlock()
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !m.stop.Load() {
				o.step()
				owned.Add(1)
				time.Sleep(time.Duration(o.r.IntN(12)) * time.Millisecond)
			}
		}()
		time.Sleep(time.Duration(100+r.IntN(900)) * time.Millisecond)
		b.cmd.Process.Kill()
		m.stop.Store(true)
		b.cmd.Wait()
		wg.Wait()
		m.hc.CloseIdleConnections()
		for range r.IntN(4) { // while the box is off
			o.step()
		}
		for r.IntN(3) == 0 { // killed again while it starts
			c := exec.Command(strace, append(slow(), "-plain", "-dir", b.dir, "-state", b.state, "-listen", "127.0.0.1:0")...)
			c.Start()
			time.Sleep(time.Duration(r.IntN(120)) * time.Millisecond)
			c.Process.Kill()
			c.Wait()
			if r.IntN(2) == 0 {
				o.step()
			}
		}
		b.start(program)
		bad := o.check()
		checks.Add(1)
		b.stop()
		if len(bad) > 0 {
			t.Errorf("seed %d round %d: %s", seed, round, strings.Join(bad, "\n   "))
			t.Logf("the owner: %s", strings.Join(o.log[max(0, len(o.log)-15):], "\n   "))
			t.Logf("the others: %s", strings.Join(said, "\n   "))
			return
		}
	}
}

// anything asks for something at a random place, as somebody whose computer
// has just listed that folder.
func (m *many) anything(a *actor, tag string) (what, code string, ok bool) {
	p, to := "/"+place(a.r), "/"+place(a.r)
	see := func(p string) (ver string, dir, there bool) {
		code, b, err := m.req(a, "GET", "/v1/stat", url.Values{"p": {p}}, nil, "", 8*time.Second)
		if err != nil || code != "" {
			return
		}
		var e wire.Entry
		json.Unmarshal(b, &e)
		return e.Ver, e.Dir, true
	}
	ver, isDir, there := see(p)
	over, _, taken := see(to)
	once := fmt.Sprintf("%s-%d", tag, a.r.IntN(1<<30))
	ask := func(path string, q url.Values) (string, bool) {
		for !m.stop.Load() {
			if code, _, err := m.req(a, "POST", path, q, nil, once, 12*time.Second); err == nil {
				return code, true
			}
			time.Sleep(2 * time.Millisecond)
		}
		return "", false
	}
	switch k := a.r.IntN(20); {
	case k < 1:
		d := "/" + []string{"A", "B", "A/C"}[a.r.IntN(3)]
		code, ok = ask("/v1/mkdir", url.Values{"p": {d}})
		return "mkdir " + d, code, ok
	case k < 3: // a folder
		d, e := "/"+[]string{"A", "B", "A/C"}[a.r.IntN(3)], "/"+[]string{"A", "B", "A/C", "D"}[a.r.IntN(4)]
		if a.r.IntN(3) == 0 {
			code, ok = ask("/v1/remove", url.Values{"p": {d}, "dir": {"1"}})
			return "remove folder " + d, code, ok
		}
		code, ok = ask("/v1/move", url.Values{"p": {d}, "to": {e}})
		return "move folder " + d + " to " + e, code, ok
	case k < 9 || !there: // save
		id := fmt.Sprintf("%s%s", strings.ReplaceAll(tag, "-", "x"), strings.Repeat("0", 20))[:20]
		q := url.Values{"p": {p}, "id": {id}, "size": {"9"}}
		if there {
			q.Set("replace", "1")
			q.Set("base", ver)
		}
		for _, x := range []struct {
			m, p string
			q    url.Values
			b    string
		}{{"POST", "/v1/new", q, ""}, {"PUT", "/v1/new/" + id, url.Values{"at": {"0"}}, "from raj."}, {"POST", "/v1/new/" + id + "/done", url.Values{"size": {"9"}, "have": {"9"}, "mtime": {"1700000000000"}}, ""}} {
			var err error
			if code, _, err = m.req(a, x.m, x.p, x.q, []byte(x.b), "", 12*time.Second); err != nil {
				return "", "", false
			} else if code != "" {
				break
			}
		}
		return "save " + p + " " + id + " over " + ver, code, true
	case k < 15 && !isDir: // move
		q := url.Values{"p": {p}, "to": {to}, "v": {ver}}
		if taken {
			q.Set("replace", "1")
			q.Set("over", over)
		}
		code, ok = ask("/v1/move", q)
		return fmt.Sprintf("move %s %s to %s over %s", p, ver, to, over), code, ok
	case k < 17 && !isDir:
		to := fmt.Sprintf("%s/S-1/$R%s", wire.Bin, tag)
		code, ok = ask("/v1/move", url.Values{"p": {p}, "to": {to}, "v": {ver}})
		return "bin " + p + " " + ver, code, ok
	case k < 19 && !isDir:
		code, ok = ask("/v1/remove", url.Values{"p": {p}, "v": {ver}})
		return "remove " + p + " " + ver, code, ok
	case !isDir:
		code, ok = ask("/v1/time", url.Values{"p": {p}, "v": {ver}, "mtime": {"1500000000000"}})
		return "time " + p, code, ok
	}
	return "", "", false
}

var _ = slices.Sorted[string]
