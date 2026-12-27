package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Several people work on the same box at the same time, each in a folder of
// their own, while every step on the disk is slow. The program is killed at a
// random moment, also while it starts again, over and over on the same disk.
// What was answered must be there, what was not answered must have happened as
// a whole or not at all, and everything must still count as added.

type node struct {
	dir  bool
	id   string // of the upload
	text string
}

type world map[string]node

// A text like "long p00n17 5000:p00n18" stands for a larger file: noise that
// belongs to the first name, with the text itself in front and the second name
// at 5000. So the next version differs from it in two small places, and the box
// has to take everything else from the older one.
const long, longSize, longHead = "long ", 40_000, 512

func full(text string) []byte {
	if !strings.HasPrefix(text, long) {
		return []byte(text)
	}
	f := strings.Fields(text)
	var seed uint64
	for _, c := range f[1] {
		seed = seed*131 + uint64(c)
	}
	r, b := rand.New(rand.NewPCG(seed, 1)), make([]byte, longSize)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	for _, x := range f[2:] {
		at, what, _ := strings.Cut(x, ":")
		n, _ := strconv.Atoi(at)
		copy(b[n:], what)
	}
	copy(b, append([]byte(text+"\n"), make([]byte, longHead-len(text)-1)...))
	return b
}

func short(b []byte) string {
	if text, _, _ := strings.Cut(string(b[:min(len(b), longHead)]), "\n"); strings.HasPrefix(text, long) {
		if want := full(text); !bytes.Equal(b, want) {
			at := 0
			for at < min(len(b), len(want)) && b[at] == want[at] {
				at++
			}
			return fmt.Sprintf("DAMAGED from %d of %d: %s", at, len(b), text)
		}
		return text
	}
	return string(b)
}

// differ lists the parts of b that are not the same in a.
func differ(a, b []byte) (out [][2]int) {
	for at := 0; at < len(b); at++ {
		if at < len(a) && a[at] == b[at] {
			continue
		}
		if n := len(out); n > 0 && at-out[n-1][1] < 64 {
			out[n-1][1] = at + 1
		} else {
			out = append(out, [2]int{at, at + 1})
		}
	}
	return
}

func (w world) String() string {
	var out strings.Builder
	for _, k := range slices.Sorted(maps.Keys(w)) {
		n := w[k]
		if n.dir {
			fmt.Fprintf(&out, "    %s/\n", k)
		} else {
			fmt.Fprintf(&out, "    %s: u%s %q\n", k, n.id, n.text)
		}
	}
	return out.String()
}

func same(a, b world) bool { return maps.Equal(a, b) }

type actor struct {
	n     int
	r     *rand.Rand
	home  string  // folder
	now   world   // what was answered
	next  []world // what may be there too: a change without an answer
	what  string
	count int
	kept  map[string]string // versions that must still be readable
	maybe map[string]bool   // versions that may be there or not
	up    string            // the upload without an answer
	from  []byte            // what the version it changes contains, if only the difference is sent
	full  bool              // the answer was that the disk is full
	log   []string
}

type many struct {
	t      *testing.T
	record func(a *actor) // before each change and after each answer
	b      *box
	hc     *http.Client
	stop   atomic.Bool
	failed atomic.Bool
}

func (m *many) req(a *actor, method, p string, q url.Values, body []byte, once string, wait time.Duration) (code string, b []byte, err error) {
	req, err := http.NewRequest(method, m.b.web+p+"?"+q.Encode(), bytes.NewReader(body))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Authorization", "Bearer "+m.b.key)
	req.Header.Set(wire.HeaderDevice, fmt.Sprintf("pc-%d", a.n))
	req.Header.Set(wire.HeaderName, fmt.Sprintf("P%d", a.n))
	if once != "" {
		req.Header.Set(wire.HeaderOnce, once)
	}
	c := *m.hc
	c.Timeout = wait
	resp, err := c.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	b, err = io.ReadAll(resp.Body)
	if err != nil {
		return "", nil, err
	}
	if resp.StatusCode >= 300 {
		var p wire.Problem
		json.Unmarshal(b, &p)
		if p.Code == "" {
			p.Code = resp.Status
		}
		return p.Code + " (" + p.Text + ")", b, nil
	}
	return "", b, nil
}

// change asks until there is an answer, as the app does.
func (m *many) change(a *actor, p string, q url.Values) (code string, ok bool) {
	once := fmt.Sprintf("%d-%d-%d", a.n, a.count, a.r.IntN(1<<30))
	for !m.stop.Load() {
		wait := 12 * time.Second
		if a.r.IntN(12) == 0 {
			wait = time.Duration(a.r.IntN(60)) * time.Millisecond // the line breaks
		}
		if code, b, err := m.req(a, "POST", p, q, nil, once, wait); err == nil && (len(b) > 0 || p == "/v1/remove") {
			if len(b) == 0 {
				a.note("   the answer to this remove is 200 and EMPTY")
			}
			return code, true // the app reads the answer, except the one to a remove (remote.go: out == nil)
		}
		time.Sleep(3 * time.Millisecond)
	}
	return "", false
}

func with(w world, f func(w world)) world { x := maps.Clone(w); f(x); return x }

func moved(w world, from, to string) world {
	return with(w, func(x world) {
		for k := range w {
			if k == from || strings.HasPrefix(k, from+"/") {
				delete(x, k)
			}
		}
		for k := range w {
			if k == to || strings.HasPrefix(k, to+"/") {
				delete(x, k)
			}
		}
		for k, v := range w {
			if k == from || strings.HasPrefix(k, from+"/") {
				x[to+k[len(from):]] = v
			}
		}
	})
}

func (a *actor) pick(dir bool) string {
	var all []string
	for _, k := range slices.Sorted(maps.Keys(a.now)) {
		if a.now[k].dir == dir && k != a.home && !strings.HasPrefix(k, wire.Bin) {
			all = append(all, k)
		}
	}
	if len(all) == 0 {
		return ""
	}
	return all[a.r.IntN(len(all))]
}

func (a *actor) somewhere() string {
	dir := a.home
	if a.r.IntN(3) > 0 {
		if d := a.pick(true); d != "" {
			dir = d
		}
	}
	return dir
}

func (a *actor) fresh() string { a.count++; return fmt.Sprintf("%s/n%d", a.somewhere(), a.count) }

func (a *actor) newID() string { a.count++; return fmt.Sprintf("p%02dn%016d", a.n, a.count) }

func (a *actor) note(f string, x ...any) {
	a.log = append(a.log, time.Now().Format("05.000 ")+fmt.Sprintf(f, x...))
}

// upload sends a file. mid is done between the parts and the end.
func (m *many) upload(a *actor, p, id, text, base string, mid func() (string, bool)) bool {
	a.up = id
	body, parts := full(text), [][2]int{{0, len(full(text))}}
	have := len(body)
	done := url.Values{"size": {fmt.Sprint(len(body))}, "mtime": {fmt.Sprint(1700000000000 + int64(a.n)*1e9 + int64(a.count)*12_340)}}
	if a.from != nil {
		parts, have = differ(a.from, body), 0
		for _, x := range parts {
			have += x[1] - x[0]
		}
		done.Set("keep", fmt.Sprint(len(a.from)))
		done.Set("from", "u"+base)
		a.from = nil
	}
	done.Set("have", fmt.Sprint(have))
	q := url.Values{"p": {p}, "id": {id}, "size": {fmt.Sprint(len(body))}}
	if base != "" {
		q.Set("replace", "1")
		q.Set("base", "*"+base)
	}
	try := func(method, at string, q url.Values, body []byte) (string, bool) {
		for !m.stop.Load() {
			if code, _, err := m.req(a, method, at, q, body, "", 12*time.Second); err == nil {
				return code, true
			}
			time.Sleep(3 * time.Millisecond)
		}
		return "", false
	}
	if code, ok := try("POST", "/v1/new", q, nil); !ok || code != "" {
		m.bad(a, ok, "new %s at %s: %s", id, p, code)
		return false
	}
	for _, x := range parts {
		if code, ok := try("PUT", "/v1/new/"+id, url.Values{"at": {fmt.Sprint(x[0])}, "holes": {"1"}}, body[x[0]:x[1]]); !ok || code != "" {
			m.bad(a, ok, "put %s: %s", id, code)
			return false
		}
	}
	if mid != nil {
		if code, ok := mid(); !ok || code != "" {
			m.bad(a, ok, "between: %s", code)
			return false
		}
	}
	for !m.stop.Load() {
		wait := 12 * time.Second
		if a.r.IntN(6) == 0 {
			wait = time.Duration(a.r.IntN(150)) * time.Millisecond
		}
		code, _, err := m.req(a, "POST", "/v1/new/"+id+"/done", done, nil, "", wait)
		if err == nil && code == "" {
			return true
		}
		if err == nil && !strings.HasPrefix(code, wire.NotReady) {
			m.bad(a, true, "done %s: %s", id, code)
			return false
		}
		// The app asks what is there.
		var x wire.Arrived
		code, b, err := m.req(a, "GET", "/v1/new/"+id, nil, nil, "", 12*time.Second)
		if err == nil && code == "" {
			if json.Unmarshal(b, &x); x.Landed != nil {
				return true
			}
		} else if err == nil && !strings.HasPrefix(code, wire.NotReady) {
			m.bad(a, true, "asking for %s: %s", id, code)
			return false
		}
		time.Sleep(3 * time.Millisecond)
	}
	return false
}

func (m *many) bad(a *actor, answered bool, f string, x ...any) {
	if answered && strings.Contains(fmt.Sprintf(f, x...), ": "+wire.Full+" (") && os.Getenv("FILL") != "" {
		a.note("   the disk is full") // so nothing has happened
		a.full, a.next, a.up = true, nil, ""
		return
	}
	if answered && !m.stop.Load() {
		a.note("UNEXPECTED "+f, x...)
		m.failed.Store(true)
		m.t.Errorf("person %d: %s", a.n, fmt.Sprintf(f, x...))
	}
}

// step does one random thing. It returns false when the box is gone.
func (m *many) step(a *actor) bool {
	record := func() {
		if m.record != nil {
			m.record(a)
		}
	}
	set := func(what string, next ...world) { a.what, a.next = what, next; a.note("%s", what); record() }
	end := func(ok bool, w world) bool {
		if !ok {
			a.note("   no answer")
			return false
		}
		a.note("   answered")
		a.now, a.next, a.what, a.up = w, nil, "", ""
		record()
		return true
	}
	file, dir := a.pick(false), a.pick(true)
	if m.record != nil && len(a.now) > 14+a.r.IntN(12) {
		return m.tidy(a, set, end)
	}
	switch k := a.r.IntN(100); {
	case k < 10 || a.now[a.home].dir == false:
		p := a.home
		if a.now[a.home].dir {
			p = a.fresh()
		}
		w := with(a.now, func(x world) { x[p] = node{dir: true} })
		set("mkdir "+p, w)
		code, ok := m.change(a, "/v1/mkdir", url.Values{"p": {p}})
		if ok && code != "" {
			m.bad(a, true, "mkdir %s: %s", p, code)
			return false
		}
		return end(ok, w)
	case k < 35 || file == "": // a new file
		p, id := a.fresh(), a.newID()
		text := fmt.Sprintf("%s %d", id, a.r.IntN(1000))
		if a.r.IntN(3) == 0 {
			text = long + id
		}
		w := with(a.now, func(x world) { x[p] = node{id: id, text: text} })
		set("save "+p+" "+id, w)
		a.maybe[id] = true
		ok := m.upload(a, p, id, text, "", nil)
		if ok {
			a.kept[id] = text
		}
		return end(ok, w)
	case k < 47: // a newer version
		id, base := a.newID(), a.now[file].id
		text := fmt.Sprintf("%s over %s", id, base)
		if was := a.now[file].text; strings.HasPrefix(was, long) && len(was) < 400 && a.r.IntN(5) > 0 {
			text = fmt.Sprintf("%s %d:%s", was, longHead+a.r.IntN(longSize-longHead-len(id)), id)
			a.from = full(was)
		}
		w := with(a.now, func(x world) { x[file] = node{id: id, text: text} })
		set("replace "+file+" "+base+" by "+id, w)
		ok := m.upload(a, file, id, text, base, nil)
		if ok {
			a.kept[id] = text
		}
		return end(ok, w)
	case k < 62: // a move of a file
		to := a.fresh()
		w := moved(a.now, file, to)
		set("move "+file+" to "+to, w)
		q := url.Values{"p": {file}, "to": {to}, "v": {"*" + a.now[file].id}}
		if a.r.IntN(2) == 0 {
			q.Set("only", "1")
			q.Set("quiet", "1")
		}
		code, ok := m.change(a, "/v1/move", q)
		if ok && code != "" {
			m.bad(a, true, "move %s to %s: %s", file, to, code)
			return false
		}
		return end(ok, w)
	case k < 72: // a move over another file
		to := a.pick(false)
		if to == file {
			return true
		}
		w := moved(a.now, file, to)
		set("move "+file+" over "+to, w)
		code, ok := m.change(a, "/v1/move", url.Values{"p": {file}, "to": {to}, "v": {"*" + a.now[file].id}, "over": {"*" + a.now[to].id}, "replace": {"1"}})
		if ok && code != "" {
			m.bad(a, true, "move %s over %s: %s", file, to, code)
			return false
		}
		return end(ok, w)
	case k < 80 && dir != "": // a move of a folder, with a file on its way into it
		var to string
		for to = a.fresh(); strings.HasPrefix(to, dir+"/"); to = a.fresh() {
		}
		w := moved(a.now, dir, to)
		q := url.Values{"p": {dir}, "to": {to}}
		if a.r.IntN(2) == 0 {
			set("move folder "+dir+" to "+to, w)
			code, ok := m.change(a, "/v1/move", q)
			if ok && code != "" {
				m.bad(a, true, "move %s to %s: %s", dir, to, code)
				return false
			}
			return end(ok, w)
		}
		id, name := a.newID(), fmt.Sprintf("/in%d", a.count)
		text := "inside " + id
		w2 := with(w, func(x world) { x[to+name] = node{id: id, text: text} })
		set("move folder "+dir+" to "+to+" while "+id+" arrives in it", w, w2)
		ok := m.upload(a, dir+name, id, text, "", func() (string, bool) { return m.change(a, "/v1/move", q) })
		if ok {
			a.kept[id] = text
		}
		return end(ok, w2)
	case k < 88: // delete
		w := with(a.now, func(x world) { delete(x, file) })
		set("remove "+file+" "+a.now[file].id, w)
		var code string
		var ok bool
		if a.r.IntN(3) == 0 {
			for !m.stop.Load() {
				var err error
				if code, _, err = m.req(a, "DELETE", "/v1/new/"+a.now[file].id, nil, nil, "", 12*time.Second); err == nil {
					ok = true
					break
				}
			}
		} else {
			code, ok = m.change(a, "/v1/remove", url.Values{"p": {file}, "v": {"*" + a.now[file].id}})
		}
		if ok && code != "" {
			m.bad(a, true, "remove %s: %s", file, code)
			return false
		}
		return end(ok, w)
	case k < 95: // into the bin, and perhaps out again
		what := file
		if dir != "" && a.r.IntN(3) == 0 {
			what = dir
		}
		a.count++
		to := fmt.Sprintf("%s/S-1/$R%d", wire.Bin, a.count)
		w := moved(a.now, what, to)
		set("bin "+what+" as "+to, w)
		q := url.Values{"p": {what}, "to": {to}}
		if !a.now[what].dir {
			q.Set("v", "*"+a.now[what].id)
		}
		code, ok := m.change(a, "/v1/move", q)
		if ok && code != "" {
			m.bad(a, true, "bin %s: %s", what, code)
			return false
		}
		if !end(ok, w) {
			return false
		}
		if a.r.IntN(3) > 0 {
			back := a.fresh()
			w := moved(a.now, to, back)
			set("take "+to+" out as "+back, w)
			q := url.Values{"p": {to}, "to": {back}}
			if !a.now[to].dir {
				q.Set("v", "*"+a.now[to].id)
			}
			code, ok := m.change(a, "/v1/move", q)
			if ok && code != "" {
				m.bad(a, true, "out of the bin %s: %s", to, code)
				return false
			}
			return end(ok, w)
		}
		return true
	default:
		set("time "+file, a.now)
		code, ok := m.change(a, "/v1/time", url.Values{"p": {file}, "v": {"*" + a.now[file].id}, "mtime": {fmt.Sprint(1500000000000 + a.r.Int64N(1e11))}})
		if ok && code != "" {
			m.bad(a, true, "time %s: %s", file, code)
			return false
		}
		return end(ok, a.now)
	}
}

// tidy deletes something, for good if it is in the bin.
func (m *many) tidy(a *actor, set func(string, ...world), end func(bool, world) bool) bool {
	inside := func(d string) (n int) {
		for k := range a.now {
			if strings.HasPrefix(k, d+"/") {
				n++
			}
		}
		return
	}
	var all []string
	for _, k := range slices.Sorted(maps.Keys(a.now)) {
		if k != a.home && inside(k) == 0 {
			all = append(all, k)
		}
	}
	p := all[a.r.IntN(len(all))]
	n := a.now[p]
	w := with(a.now, func(x world) { delete(x, p) })
	q := url.Values{"p": {p}}
	if n.dir {
		q.Set("dir", "1")
	} else {
		q.Set("v", "*"+n.id)
		if strings.HasPrefix(p, wire.Bin) {
			delete(a.kept, n.id) // for good
		}
	}
	set("tidy "+p+" "+n.id, w)
	code, ok := m.change(a, "/v1/remove", q)
	if ok && code != "" {
		m.bad(a, true, "tidy %s: %s", p, code)
		return false
	}
	return end(ok, w)
}

// look reads what is there.
func (m *many) look(a *actor) (world, []string) {
	w := world{}
	var wrong []string
	var walk func(p string)
	walk = func(p string) {
		code, b, err := m.req(a, "GET", "/v1/dir", url.Values{"p": {p}}, nil, "", 20*time.Second)
		if err != nil {
			m.t.Fatalf("listing %s: %v", p, err)
		}
		if code != "" {
			return
		}
		var l []wire.Listing
		json.Unmarshal(b, &l)
		for _, e := range l[0].Entries {
			if e.Arriving {
				continue
			}
			full := path.Join(p, e.Name)
			if !e.Added {
				wrong = append(wrong, full+" belongs to the owner now")
			}
			if e.Dir {
				if full != wire.Bin && full != wire.Bin+"/S-1" {
					w[full] = node{dir: true}
				}
				walk(full)
				continue
			}
			_, text, err := m.req(a, "GET", "/v1/file", url.Values{"p": {full}}, nil, "", 20*time.Second)
			if err != nil {
				m.t.Fatalf("reading %s: %v", full, err)
			}
			w[full] = node{id: wire.UploadOf(e.Ver), text: short(text)}
		}
	}
	code, _, _ := m.req(a, "GET", "/v1/stat", url.Values{"p": {a.home}}, nil, "", 20*time.Second)
	if code == "" {
		w[a.home] = node{dir: true}
		walk(a.home)
	}
	walk(wire.Bin)
	return w, wrong
}

func TestManyKilled(t *testing.T) {
	strace, err := exec.LookPath("strace")
	if err != nil {
		t.Skip()
	}
	base := os.Getenv("WORK")
	if base == "" {
		base = t.TempDir()
	}
	program := filepath.Join(base, "piccolo-share")
	args := []string{"build", "-buildvcs=false", "-o", program}
	if os.Getenv("RACE") != "" {
		args = append(args, "-race")
	}
	if out, err := exec.Command("go", append(args, ".")...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	gentle := os.Getenv("STOP") != ""
	var slowest atomic.Int64
	first, count := uint64(1), uint64(4)
	fmt.Sscanf(os.Getenv("SEEDS"), "%d+%d", &first, &count)
	kills := 25
	if n, err := strconv.Atoi(os.Getenv("KILLS")); err == nil {
		kills = n
	}
	people := 6
	if n, err := strconv.Atoi(os.Getenv("PEOPLE")); err == nil {
		people = n
	}
	var total, unanswered, fulls atomic.Int64
	t.Run("seed", func(t *testing.T) {
		for seed := first; seed < first+count; seed++ {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				r := rand.New(rand.NewPCG(seed, 7))
				const changes = "renameat,renameat2,mkdirat,unlinkat,utimensat,ftruncate,write,pwrite64"
				slow := func() []string {
					us := []int{500, 2000, 5000, 10000}[r.IntN(4)]
					sync := []int{1000, 20000, 60000}[r.IntN(3)]
					return []string{"-D", "-f", "--seccomp-bpf", "-qqq", "-o", "/dev/null", "-e", "trace=" + changes + ",syncfs",
						"-e", fmt.Sprintf("inject=%s:delay_enter=%d", changes, us), "-e", fmt.Sprintf("inject=syncfs:delay_enter=%d", sync), program}
				}
				dir, err := os.MkdirTemp(base, fmt.Sprintf("s%d-", seed))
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
				var all []*actor
				for i := range people {
					home := fmt.Sprintf("/P%d", i)
					all = append(all, &actor{n: i, home: home, now: world{}, r: rand.New(rand.NewPCG(seed, uint64(100+i))), kept: map[string]string{}, maybe: map[string]bool{}})
				}
				for round := range kills {
					m := &many{t: t, b: b, hc: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 8}}}
					b.start(strace, slow()...)
					var wg sync.WaitGroup
					for _, a := range all {
						wg.Add(1)
						go func() {
							defer wg.Done()
							for !m.stop.Load() && !m.failed.Load() {
								if m.step(a) {
									total.Add(1)
								} else if a.full {
									a.full = false
									fulls.Add(1)
								} else {
									break
								}
							}
						}()
					}
					if os.Getenv("FILL") != "" { // the owner fills the disk, and makes room again
						fill := filepath.Join(dir, "fill")
						for range 1 + r.IntN(3) {
							time.Sleep(time.Duration(50+r.IntN(300)) * time.Millisecond)
							f, _ := os.Create(fill)
							for b := make([]byte, 1<<20); ; {
								if _, err := f.Write(b); err != nil {
									break
								}
							}
							if n, _ := f.Seek(0, io.SeekCurrent); r.IntN(2) == 0 {
								f.Truncate(n - int64(r.IntN(5))*4096)
							}
							f.Close()
							time.Sleep(time.Duration(50+r.IntN(400)) * time.Millisecond)
							if r.IntN(3) > 0 {
								os.Remove(fill)
							}
						}
					}
					time.Sleep(time.Duration(100+r.IntN(1500)) * time.Millisecond)
					if gentle {
						at := time.Now()
						b.cmd.Process.Signal(os.Interrupt)
						b.cmd.Wait() // whatever is answered until it has ended must be right
						slowest.Store(max(slowest.Load(), int64(time.Since(at))))
					} else {
						b.cmd.Process.Kill()
					}
					m.stop.Store(true)
					b.cmd.Wait()
					wg.Wait()
					m.hc.CloseIdleConnections()
					if m.failed.Load() {
						for _, a := range all {
							t.Logf("person %d:\n%s", a.n, strings.Join(a.log[max(0, len(a.log)-12):], "\n"))
						}
						return
					}
					// killed again while it starts
					for r.IntN(3) == 0 {
						c := exec.Command(strace, append(slow(), "-plain", "-dir", b.dir, "-state", b.state, "-listen", "127.0.0.1:0")...)
						c.Start()
						time.Sleep(time.Duration(r.IntN(120)) * time.Millisecond)
						c.Process.Kill()
						c.Wait()
					}
					if r.IntN(2) == 0 { // or the box starts while it is still full
						os.Remove(filepath.Join(dir, "fill"))
					}
					m.stop.Store(false)
					b.start(program)
					for _, a := range all {
						got, wrong := m.look(a)
						if len(wrong) > 0 {
							t.Errorf("round %d, person %d: %v", round, a.n, wrong)
						}
						ok := same(got, a.now)
						if a.next != nil {
							unanswered.Add(1)
						}
						for _, w := range a.next {
							ok = ok || same(got, w)
						}
						if !ok {
							t.Errorf("round %d, person %d, during %q:\n  it was\n%s", round, a.n, a.what, a.now)
							for _, w := range a.next {
								t.Logf("  or\n%s", w)
							}
							t.Logf("  now it is\n%s", got)
							t.Logf("  the last steps:\n%s", strings.Join(a.log[max(0, len(a.log)-14):], "\n"))
							t.Logf("  the others were at: %v", func() (out []string) {
								for _, x := range all {
									out = append(out, x.what)
								}
								return
							}())
						}
						a.now, a.next, a.what = got, nil, ""
						for _, n := range got {
							if n.id != "" {
								a.kept[n.id] = n.text
							}
						}
						if os.Getenv("FILL") != "" {
							clear(a.kept) // on a full disk the older versions make room, on purpose
						}
						// every version that was complete can still be read
						for id, text := range a.kept {
							_, x, err := m.req(a, "GET", "/v1/file", url.Values{"p": {"/nowhere"}, "v": {"u" + id}}, nil, "", 20*time.Second)
							if err != nil {
								t.Fatal(err)
							}
							if short(x) != text {
								t.Errorf("round %d, person %d: version %s reads %.60q instead of %q", round, a.n, id, x, text)
								delete(a.kept, id)
							}
						}
						// what is through the link is what is on the disk
						for p, n := range got {
							if n.dir || strings.HasPrefix(p, wire.Bin) {
								continue
							}
							if x, err := os.ReadFile(filepath.Join(b.dir, p)); err != nil || short(x) != n.text {
								t.Errorf("round %d: %s on the disk reads %q %v", round, p, x, err)
							}
						}
					}
					if left, err := os.Stat(filepath.Join(b.dir, ".piccolo/moving")); err == nil {
						t.Errorf("round %d: the stopover holds %d bytes", round, left.Size())
					}
					b.stop()
					if t.Failed() {
						return
					}
				}
			})
		}
	})
	t.Logf("%d steps, %d kills without an answer to somebody, %d refused because the disk was full, the slowest end took %v", total.Load(), unanswered.Load(), fulls.Load(), time.Duration(slowest.Load()))
}
