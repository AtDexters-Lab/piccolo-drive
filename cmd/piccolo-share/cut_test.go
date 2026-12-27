package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Power cuts while several people work at the same time. This runs inside a
// small machine whose disks note every write and every flush in order
// (tools/cut.py). Each person writes down on a part of the same disk, outside the
// file system and without a flush, what was asked and what was answered. So for
// a power cut after any write it is known what had been promised by then.

type toldNode struct {
	D bool   `json:"d,omitempty"`
	I string `json:"i,omitempty"`
	T string `json:"t,omitempty"`
}

type told struct {
	Seq  uint64
	Now  map[string]toldNode
	Next []map[string]toldNode
	What string
	Up   string
	Kept map[string]string
	Log  []string
}

const toldSize = 128 << 10

func pack(w world) map[string]toldNode {
	x := map[string]toldNode{}
	for k, n := range w {
		x[k] = toldNode{n.dir, n.id, n.text}
	}
	return x
}

func unpack(x map[string]toldNode) world {
	w := world{}
	for k, n := range x {
		w[k] = node{n.D, n.I, n.T}
	}
	return w
}

func directly(n int) []byte {
	b := make([]byte, n+4096)
	return b[4096-int(uintptr(unsafe.Pointer(&b[0]))%4096):][:n]
}

func (x *told) write(f *os.File, who int) {
	x.Seq++
	j, err := json.Marshal(x)
	if err != nil || len(j) > toldSize-512 {
		panic(fmt.Sprint("too much to write down: ", len(j), err))
	}
	b := directly((len(j) + 16 + 511) / 512 * 512)
	clear(b)
	binary.LittleEndian.PutUint64(b, x.Seq)
	binary.LittleEndian.PutUint32(b[8:], uint32(len(j)))
	binary.LittleEndian.PutUint32(b[12:], crc32.ChecksumIEEE(j))
	copy(b[16:], j)
	if _, err := f.WriteAt(b, int64(who)*2*toldSize+int64(x.Seq%2)*toldSize); err != nil {
		panic(err)
	}
}

func readTold(f *os.File, at int64, who int) (x told) {
	for i := range int64(2) {
		b := make([]byte, toldSize)
		if _, err := f.ReadAt(b, at+int64(who)*2*toldSize+i*toldSize); err != nil {
			panic(err)
		}
		n := binary.LittleEndian.Uint32(b[8:])
		if n == 0 || n > toldSize-16 || crc32.ChecksumIEEE(b[16:16+n]) != binary.LittleEndian.Uint32(b[12:]) {
			continue
		}
		var y told
		if json.Unmarshal(b[16:16+n], &y) == nil && y.Seq > x.Seq {
			x = y
		}
	}
	return
}

func TestCutWork(t *testing.T) {
	disks := strings.Fields(os.Getenv("DISKS"))
	if len(disks) == 0 {
		t.Skip()
	}
	people, _ := strconv.Atoi(os.Getenv("PEOPLE"))
	seed, _ := strconv.Atoi(os.Getenv("SEED"))
	secs, _ := strconv.Atoi(os.Getenv("SECONDS_"))
	var wg sync.WaitGroup
	for k, x := range disks {
		fs, dev, _ := strings.Cut(x, ":")
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := os.OpenFile(dev, os.O_WRONLY|syscall.O_DIRECT, 0)
			if err != nil {
				panic(err)
			}
			b := &box{t: t, dir: "/m/" + fs, state: "/tmp/" + fs + ".json"}
			for i := range 5 {
				os.MkdirAll(filepath.Join(b.dir, "Footage"), 0o755)
				os.WriteFile(filepath.Join(b.dir, fmt.Sprintf("Footage/film %d.mov", i)), []byte(strings.Repeat(fmt.Sprint("the owner's film ", i), 500)), 0o644)
			}
			b.start("/share")
			d, _ := os.Open(b.dir)
			unix.Syncfs(int(d.Fd()))
			d.Close()
			m := &many{t: t, b: b, hc: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 8}}}
			said := make([]told, people)
			m.record = func(a *actor) {
				x := &said[a.n]
				x.Now, x.Next, x.What, x.Up = pack(a.now), nil, a.what, a.up
				for _, w := range a.next {
					x.Next = append(x.Next, pack(w))
				}
				for len(a.kept) > 25 {
					for id := range a.kept {
						delete(a.kept, id)
						break
					}
				}
				x.Kept, x.Log = a.kept, a.log[max(0, len(a.log)-8):]
				x.write(p, a.n)
			}
			var steps atomic.Int64
			var in sync.WaitGroup
			for i := range people {
				a := &actor{n: i, home: fmt.Sprintf("/P%d", i), now: world{}, r: rand.New(rand.NewPCG(uint64(seed), uint64(1000*k+i))), kept: map[string]string{}, maybe: map[string]bool{}}
				m.record(a)
				in.Add(1)
				go func() {
					defer in.Done()
					for !m.stop.Load() && !m.failed.Load() && m.step(a) {
						steps.Add(1)
					}
				}()
			}
			time.Sleep(time.Duration(secs) * time.Second)
			m.stop.Store(true)
			in.Wait()
			b.stop()
			fmt.Printf("WORKED %s: %d steps by %d people, failed %v\n", fs, steps.Load(), people, m.failed.Load())
		}()
	}
	wg.Wait()
}

// apart says how two worlds differ.
func apart(got, want world) (out []string) {
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if g, ok := got[k]; !ok {
			out = append(out, "MISSING "+k+" "+want[k].id)
		} else if g != want[k] {
			out = append(out, fmt.Sprintf("DIFFERENT %s: %v instead of %v", k, g, want[k]))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[k]; !ok {
			out = append(out, "EXTRA "+k+" "+got[k].id)
		}
	}
	return
}

func TestCutCheck(t *testing.T) {
	fs := os.Getenv("FS")
	if fs == "" {
		t.Skip()
	}
	n := os.Getenv("N")
	at, _ := strconv.ParseInt(os.Getenv("AT"), 10, 64)
	people, _ := strconv.Atoi(os.Getenv("PEOPLE"))
	p, err := os.Open(os.Getenv("TOLD"))
	if err != nil {
		t.Fatal(err)
	}
	bad := 0
	say := func(kind, f string, a ...any) {
		bad++
		fmt.Printf("BAD %s %s %s: %s\n", fs, n, kind, strings.ReplaceAll(fmt.Sprintf(f, a...), "\n", " | "))
	}
	defer func() { fmt.Printf("CHECKED %s %s bad %d\n", fs, n, bad) }()
	b := &box{t: t, dir: "/m/" + fs, state: "/tmp/check-" + fs + n + ".json"}
	defer func() {
		if b.cmd != nil && b.web == "" {
			say("START", "the program does not start")
		}
	}()
	was := lastNotes(b.dir)
	defer func() {
		if bad > 0 {
			fmt.Printf("NOTES %s %s\n%s\n", fs, n, was)
		}
	}()
	b.start("/share")
	defer b.stop()
	for i := range 5 {
		x, err := os.ReadFile(filepath.Join(b.dir, fmt.Sprintf("Footage/film %d.mov", i)))
		if err != nil || string(x) != strings.Repeat(fmt.Sprint("the owner's film ", i), 500) {
			say("OWNER", "film %d: %d bytes, %v", i, len(x), err)
		}
	}
	m := &many{t: t, b: b, hc: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 8}}}
	var all []*actor
	for i := range people {
		x := readTold(p, at, i)
		a := &actor{n: i, home: fmt.Sprintf("/P%d", i), now: unpack(x.Now), what: x.What, up: x.Up, kept: x.Kept, maybe: map[string]bool{}, log: x.Log, r: rand.New(rand.NewPCG(uint64(at), uint64(i))), count: 1_000_000}
		if x.Seq == 0 {
			fmt.Printf("SKIP %s %s: person %d has not begun\n", fs, n, i)
			return
		}
		for _, w := range x.Next {
			a.next = append(a.next, unpack(w))
		}
		if a.kept == nil {
			a.kept = map[string]string{}
		}
		all = append(all, a)
	}
	for _, a := range all {
		got, wrong := m.look(a)
		// what is there, but not as something that was added
		if len(wrong) > 0 {
			var has []string
			for _, x := range wrong {
				k := strings.TrimSuffix(x, " belongs to the owner now")
				has = append(has, fmt.Sprintf("%s has %.60q", k, got[k].text))
			}
			say("OWNERS-NOW", "person %d during %q: %v", a.n, a.what, has)
		}
		var least []string
		for i, w := range append([]world{a.now}, a.next...) {
			// Who a file belongs to is reported above, its content here.
			g := maps.Clone(got)
			for k, x := range g {
				if x.id == "" && !x.dir && w[k].text == x.text {
					g[k] = w[k]
				}
			}
			if d := apart(g, w); i == 0 || len(d) < len(least) {
				least = d
			}
		}
		if len(least) > 0 {
			where := []string{}
			for _, x := range least {
				if f := strings.Fields(x); f[0] == "MISSING" && len(f) == 3 {
					where = append(where, whereIs(b.dir, f[2]))
				}
			}
			say("WORLD", "person %d during %q: %v %v; the last steps: %s", a.n, a.what, least, where, strings.Join(a.log, "; "))
		}
		if a.up != "" {
			code, x, err := m.req(a, "GET", "/v1/new/"+a.up, nil, nil, "", 20*time.Second)
			var r wire.Arrived
			json.Unmarshal(x, &r)
			here := false
			for _, w := range got {
				here = here || w.id == a.up
			}
			switch {
			case err != nil:
				say("ASK", "%v", err)
			case code == "" && r.Landed != nil && !here:
				say("LET-GO", "person %d during %q: the app hears %q for an upload that is not there and deletes its copy", a.n, a.what, "landed")
			case strings.HasPrefix(code, wire.Gone):
				say("LET-GO", "person %d during %q: the app hears %q (there: %v) and deletes its copy", a.n, a.what, code, here)
			}
		}
		for id, text := range a.kept {
			_, x, err := m.req(a, "GET", "/v1/file", url.Values{"p": {"/nowhere"}, "v": {"u" + id}}, nil, "", 20*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if short(x) != text && !strings.Contains(a.what, id) {
				say("VERSION", "person %d during %q: %s reads %.40q", a.n, a.what, id, x)
			}
		}
		a.now, a.next, a.what, a.up, a.kept = got, nil, "", "", map[string]string{}
		if len(wrong) > 0 {
			a.now = nil
		}
	}
	if x, err := os.Stat(b.dir + "/.piccolo/moving"); err == nil {
		say("STOPOVER", "holds %d bytes", x.Size())
	}
	// and they can go on
	defer func() {
		if b.web == "" {
			return
		}
		for _, a := range all {
			for p, n := range a.now {
				if x, err := os.ReadFile(filepath.Join(b.dir, p)); !n.dir && !strings.HasPrefix(p, wire.Bin) && a.what == "" && (err != nil || short(x) != n.text) {
					say("LATER", "person %d: %s was %.40q and is %.40q after some more work (%v)", a.n, p, n.text, x, err)
				}
			}
		}
	}()
	for _, a := range all {
		for range 12 {
			if a.now != nil && !m.step(a) {
				say("GO-ON", "person %d: %s", a.n, strings.Join(a.log[max(0, len(a.log)-5):], "; "))
				break
			}
		}
	}
}

// lastNotes shows how the notes ended when the power went, and what was there.
func lastNotes(dir string) string {
	var out strings.Builder
	all, _ := filepath.Glob(dir + "/.piccolo/*")
	for _, f := range all {
		x, err := os.ReadFile(f)
		if err != nil || !strings.Contains(f, "added-") {
			fmt.Fprintf(&out, "  %s", strings.TrimPrefix(f, dir))
			if strings.HasSuffix(f, "arriving") || strings.HasSuffix(f, "moving") {
				in, _ := os.ReadDir(f)
				for _, e := range in {
					y, _ := os.ReadFile(f + "/" + e.Name())
					if strings.HasSuffix(e.Name(), ".data") {
						fmt.Fprintf(&out, " %s=%.50q", e.Name(), y)
					}
				}
			}
			fmt.Fprintln(&out)
			continue
		}
		lines := strings.Split(string(x), "\n")
		fmt.Fprintf(&out, "  %s: %d lines\n", strings.TrimPrefix(f, dir), len(lines))
		for _, l := range lines[max(0, len(lines)-14):] {
			fmt.Fprintf(&out, "    %.400q\n", l)
		}
	}
	return out.String()
}

// whereIs looks for an upload's content anywhere on the disk.
func whereIs(dir, id string) string {
	out := "nowhere"
	filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if x, _ := os.ReadFile(p); strings.Contains(string(x[:min(len(x), longHead)]), id) {
				out = strings.TrimPrefix(p, dir)
			}
		}
		return nil
	})
	return id + " is at " + out
}
