package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// TestKilledAnywhere lets somebody work on a disk while every change to the
// disk is held up for a moment, and kills the program somewhere on the way:
// each time a little later. Everything that was answered must be there after a
// new start, and what was not answered must be there as a whole or not at all.
func TestKilledAnywhere(t *testing.T) {
	strace, err := exec.LookPath("strace")
	if err != nil || testing.Short() {
		t.Skip("needs strace and about a minute")
	}
	program := filepath.Join(t.TempDir(), "piccolo-share")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", program, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	const changes = "renameat,renameat2,mkdirat,unlinkat,utimensat,ftruncate,write,pwrite64"
	slow := []string{"-D", "-f", "--seccomp-bpf", "-qqq", "-o", "/dev/null", "-e", "trace=" + changes,
		"-e", "inject=" + changes + ":delay_enter=10000", program}
	begin := func(t *testing.T) *box {
		b := &box{t: t, dir: t.TempDir(), state: filepath.Join(t.TempDir(), "state.json")}
		b.start(program) // so the disk is known already
		b.stop()
		b.start(strace, slow...)
		return b
	}
	b, at := begin(t), time.Now()
	for _, s := range work {
		if !b.do(s) {
			t.Fatalf("%v: no answer", s)
		}
	}
	all := time.Since(at)
	b.stop()
	rounds := 400
	if n, err := strconv.Atoi(os.Getenv("ROUNDS")); err == nil {
		rounds = n
	}
	t.Logf("everything takes %v", all)
	var during [32]atomic.Int32
	t.Run("at", func(t *testing.T) {
		for n := range rounds {
			after := all * time.Duration(n) / time.Duration(rounds)
			t.Run(after.String(), func(t *testing.T) {
				t.Parallel()
				b, done := begin(t), 0
				kill := time.AfterFunc(after, func() { b.cmd.Process.Kill() })
				for done < len(work) && b.do(work[done]) {
					done++
				}
				kill.Stop()
				b.stop()
				b.start(program)
				defer b.stop()
				during[done].Add(1)
				now, before, next := b.look(), expect(done), ""
				if done < len(work) {
					next = expect(done + 1)
				}
				if now != before && now != next {
					t.Fatalf("killed during step %d (%v).\nIt was\n%s\nor\n%s\nNow it is\n%s", done, work[min(done, len(work)-1)], before, next, now)
				}
				for now == next && done < len(work) {
					done, next = done+1, ""
				}
				for ; done < len(work); done++ {
					if !b.do(work[done]) {
						t.Fatalf("step %d (%v) does not work any more", done, work[done])
					}
				}
				if now, want := b.look(), expect(len(work)); now != want {
					t.Fatalf("in the end it is\n%s\ninstead of\n%s", now, want)
				}
			})
		}
	})
	for i := range work {
		t.Logf("killed during step %d (%s): %d times", i, work[i].what, during[i].Load())
	}
}

// step is one thing somebody does.
type step struct {
	what     string
	at, to   string
	id, text string // of an upload
	base     string // the upload it replaces
}

var work = []step{
	{what: "mkdir", at: "/Raj"},
	{what: "save", at: "/Raj/a.txt", id: "a1", text: "first a"},
	{what: "save", at: "/Raj/b.txt", id: "b1", text: "first b!"},
	{what: "save", at: "/Raj/a.txt", id: "a2", text: "second a.", base: "a1"},
	{what: "move", at: "/Raj/b.txt", to: "/Raj/c.txt", id: "b1"},
	{what: "over", at: "/Raj/c.txt", to: "/Raj/a.txt", id: "b1", base: "a2"},
	{what: "move", at: "/Raj", to: "/Mia"},
	{what: "time", at: "/Mia/a.txt", id: "b1"},
	{what: "patch", at: "/Mia/a.txt", id: "b2", text: "first B!", base: "b1"},
	{what: "save", at: "/Footage/new.txt", id: "n1", text: "new"},
	{what: "remove", at: "/Footage/new.txt", id: "n1"},
	{what: "mkdir", at: "/Mia/empty"},
	{what: "rmdir", at: "/Mia/empty"},
	{what: "save", at: "/z.txt", id: "z1", text: "the last one"},
}

func name(id string) string { return id + strings.Repeat("0", 18) }

// expect describes the disk after the first n steps.
func expect(n int) string {
	at := map[string]string{"/Footage": "owner", "/Footage/notes.txt": "owner f the owner's notes"}
	kept := map[string]string{}
	file := func(s step) string { return "added u" + name(s.id) + " " + s.text }
	for _, s := range work[:n] {
		if s.id != "" && s.text != "" {
			kept[s.id] = s.text
		}
		switch s.what {
		case "mkdir":
			at[s.at] = "added"
		case "save", "patch":
			at[s.at] = file(s)
		case "remove", "rmdir":
			delete(at, s.at)
		case "move", "over":
			for k, v := range maps.Clone(at) {
				if k == s.at || strings.HasPrefix(k, s.at+"/") {
					delete(at, k)
					at[s.to+k[len(s.at):]] = v
				}
			}
		}
	}
	return describe(at, kept)
}

func describe(at, kept map[string]string) string {
	var out strings.Builder
	for _, k := range slices.Sorted(maps.Keys(at)) {
		fmt.Fprintf(&out, "  %s: %s\n", k, at[k])
	}
	for _, k := range slices.Sorted(maps.Keys(kept)) {
		fmt.Fprintf(&out, "  version %s: %s\n", k, kept[k])
	}
	return out.String()
}

type box struct {
	t          *testing.T
	dir, state string
	cmd        *exec.Cmd
	web, key   string
}

var link = regexp.MustCompile(`^http://.*:([0-9]+)/d/([a-z0-9]+)`)

func (b *box) start(name string, args ...string) {
	b.t.Helper()
	os.MkdirAll(filepath.Join(b.dir, "Footage"), 0o755)
	if _, err := os.Stat(filepath.Join(b.dir, "Footage/notes.txt")); err != nil {
		os.WriteFile(filepath.Join(b.dir, "Footage/notes.txt"), []byte("the owner's notes"), 0o644)
	}
	b.cmd = exec.Command(name, append(slices.Clone(args), "-plain", "-dir", b.dir, "-state", b.state, "-listen", "127.0.0.1:0")...)
	out, err := b.cmd.StdoutPipe()
	if err != nil {
		b.t.Fatal(err)
	}
	var errs bytes.Buffer
	b.cmd.Stderr = &errs
	b.cmd.WaitDelay = 5 * time.Second
	if err := b.cmd.Start(); err != nil {
		b.t.Fatal(err)
	}
	b.web = ""
	if in := bufio.NewScanner(out); in.Scan() {
		if m := link.FindStringSubmatch(in.Text()); m != nil {
			b.web, b.key = "http://127.0.0.1:"+m[1], m[2]
		}
	}
	if b.web == "" {
		b.cmd.Wait()
		b.t.Fatalf("it does not start: %s", errs.String())
	}
}

func (b *box) stop() {
	b.cmd.Process.Signal(os.Interrupt)
	b.cmd.Wait()
}

func (b *box) ask(method, path string, q url.Values, body []byte, out any) (code string, err error) {
	req, err := http.NewRequest(method, b.web+path+"?"+q.Encode(), bytes.NewReader(body))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+b.key)
	req.Header.Set(wire.HeaderDevice, "raj-pc")
	req.Header.Set(wire.HeaderName, "Raj")
	resp, err := (&http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	x, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 300 {
		var p wire.Problem
		json.Unmarshal(x, &p)
		return p.Code, nil
	}
	if p, ok := out.(*[]byte); ok {
		*p = x
	} else if out != nil {
		return "", json.Unmarshal(x, out)
	}
	return "", nil
}

// do carries out one step as the app does. It returns false when the box did
// not answer.
func (b *box) do(s step) bool {
	b.t.Helper()
	ok := func(method, path string, q url.Values, body []byte, also ...string) bool {
		b.t.Helper()
		code, err := b.ask(method, path, q, body, nil)
		if code != "" && !slices.Contains(also, code) {
			b.t.Errorf("%v: %s %s: %s", s, method, path, code)
		}
		return err == nil
	}
	v := url.Values{"p": {s.at}, "to": {s.to}}
	if s.id != "" {
		v.Set("v", wire.Mine(name(s.id)))
	}
	switch s.what {
	case "mkdir":
		return ok("POST", "/v1/mkdir", v, nil)
	case "move":
		return ok("POST", "/v1/move", v, nil)
	case "over":
		v.Set("replace", "1")
		v.Set("over", wire.Mine(name(s.base)))
		return ok("POST", "/v1/move", v, nil)
	case "time":
		v.Set("mtime", "1600000000000")
		return ok("POST", "/v1/time", v, nil)
	case "remove":
		return ok("POST", "/v1/remove", v, nil)
	case "rmdir":
		v.Set("dir", "1")
		return ok("POST", "/v1/remove", v, nil)
	}
	v = url.Values{"p": {s.at}, "id": {name(s.id)}, "size": {fmt.Sprint(len(s.text))}}
	if s.base != "" {
		v.Set("replace", "1")
		v.Set("base", wire.Mine(name(s.base)))
	}
	text, at, have := s.text, 0, len(s.text)
	done := url.Values{"size": {fmt.Sprint(len(s.text))}, "mtime": {"1700000000000"}}
	if s.what == "patch" { // only one letter was changed
		at, have = 6, 1
		text = s.text[at : at+1]
		done.Set("keep", "100")
		done.Set("from", "u"+name(s.base))
	}
	done.Set("have", fmt.Sprint(have))
	return ok("POST", "/v1/new", v, nil) && ok("PUT", "/v1/new/"+name(s.id), url.Values{"at": {fmt.Sprint(at)}, "holes": {"1"}}, []byte(text)) &&
		ok("POST", "/v1/new/"+name(s.id)+"/done", done, nil)
}

// look describes the disk as others see it, and checks that it is the same
// when one looks at it directly.
func (b *box) look() string {
	b.t.Helper()
	at := map[string]string{}
	var walk func(p string)
	walk = func(p string) {
		var l []wire.Listing
		if code, err := b.ask("GET", "/v1/dir", url.Values{"p": {p}}, nil, &l); err != nil || code != "" {
			b.t.Fatalf("listing %s: %s %v", p, code, err)
		}
		for _, e := range l[0].Entries {
			if e.Arriving {
				continue // it goes on later
			}
			full := strings.TrimSuffix(p, "/") + "/" + e.Name
			who := "owner"
			if e.Added {
				who = "added"
			}
			if e.Dir {
				at[full] = who
				walk(full)
				continue
			}
			text, _ := os.ReadFile(filepath.Join(b.dir, full))
			ver := "f"
			if e.Added {
				ver = "u" + wire.UploadOf(e.Ver)
			}
			at[full] = who + " " + ver + " " + string(text)
		}
	}
	walk("/")
	kept := map[string]string{}
	for _, s := range work {
		if s.text == "" {
			continue
		}
		var a wire.Arrived
		if code, err := b.ask("GET", "/v1/new/"+name(s.id), nil, nil, &a); err != nil {
			b.t.Fatal(err)
		} else if code == "" && a.Landed == nil {
			continue
		}
		var text []byte
		if code, err := b.ask("GET", "/v1/file", url.Values{"p": {"/nowhere"}, "v": {"u" + name(s.id)}}, nil, &text); err != nil {
			b.t.Fatal(err)
		} else if code == "" {
			kept[s.id] = string(text)
		}
	}
	return describe(at, kept)
}
