package share

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/films"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// crash ends the program the hard way: nothing more is saved.
func (d *disk) crash() {
	d.s.stop()
	d.web.Close()
	d.s.shut()
}

func (d *disk) stat(p string) (e wire.Entry) {
	d.t.Helper()
	d.must("", "GET", "/v1/stat?p="+q(p), nil, &e)
	return e
}

func (d *disk) version(p, ver string) string {
	d.t.Helper()
	var b []byte
	if _, code := d.do("GET", "/v1/file?p="+q(p)+"&v="+ver, nil, &b); code != "" {
		return "refused: " + code
	}
	return string(b)
}

// The owner works on the disk at the very moment somebody else changes the
// same place through the link. Nothing of the owner's may get lost.
func TestOwnerAtTheSameMoment(t *testing.T) {
	d := newDisk(t)
	const mine = "THE OWNER'S"
	place := filepath.Join(d.dir, "Footage/new.txt")
	owner := func(after time.Duration) (done func() error) {
		c := make(chan error, 1)
		go func() {
			for t := time.Now(); time.Since(t) < after; {
			}
			c <- writeOver(place, mine)
		}()
		return func() error { return <-c }
	}
	for i := range 240 {
		id := fmt.Sprintf("%020d", i)
		wait := time.Duration(i) * 3 * time.Microsecond
		var code, what string
		var wrote func() error
		switch i % 3 {
		case 0:
			what = "a file lands"
			d.must("", "POST", "/v1/new?size=3&id="+id+"&p=/Footage/new.txt", nil, nil)
			d.must("", "PUT", "/v1/new/"+id+"?at=0", []byte("raj"), nil)
			wrote = owner(wait)
			_, code = d.do("POST", "/v1/new/"+id+"/done?size=3&have=3", nil, nil)
		case 1:
			what = "a file is moved there"
			d.upload(id, "/raj.txt", "raj", "")
			wrote = owner(wait)
			_, code = d.do("POST", "/v1/move?p=/raj.txt&to=/Footage/new.txt", nil, nil)
		case 2:
			what = "a file there is deleted"
			d.upload(id, "/Footage/new.txt", "raj", "")
			wrote = owner(wait)
			_, code = d.do("POST", "/v1/remove?p=/Footage/new.txt&v=*"+id, nil, nil)
		}
		if err := wrote(); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(place); err != nil || string(b) != mine {
			t.Fatalf("round %d, %s (%q): the owner's file reads %q %v", i, what, code, b, err)
		}
		if e := d.stat("/Footage/new.txt"); e.Added {
			t.Fatalf("round %d, %s: the owner's file counts as added", i, what)
		}
		os.Remove(place)
		os.Remove(filepath.Join(d.dir, "raj.txt"))
		d.do("DELETE", "/v1/new/"+id, nil, nil)
	}
}

// writeOver saves as many programs do: a new file takes the place of the older
// one in one step.
func writeOver(name, text string) error {
	if err := os.WriteFile(name+"~", []byte(text), 0o644); err != nil {
		return err
	}
	return os.Rename(name+"~", name)
}

// What the owner has put in place of an added file is not given up with it.
func TestOwnerReplacesAnAddedFile(t *testing.T) {
	d := newDisk(t)
	id := "aaaaaaaaaaaaaaaaaaaa"
	d.upload(id, "/a.txt", "raj", "")
	d.write("a.txt", "the owner's version")
	d.must(wire.NotYours, "DELETE", "/v1/new/"+id, nil, nil)
	d.must(wire.NotYours, "POST", "/v1/move?p=/a.txt&to=/b.txt", nil, nil)
	d.same("a.txt", "the owner's version")

	// Links the owner has made count as files too, wherever they lead.
	for i, to := range []string{"nowhere", "/etc/hostname", "Footage/notes.txt"} {
		name := fmt.Sprintf("link %d.txt", i)
		if err := os.Symlink(to, filepath.Join(d.dir, name)); errors.Is(err, os.ErrPermission) {
			break // this kind of disk has no links
		} else if err != nil {
			t.Fatal(err)
		}
		if code := d.upload(fmt.Sprintf("linklinklinklinklin%d", i), "/"+name, "raj", "&replace=1"); code != wire.NotYours {
			t.Errorf("a link to %s: %q", to, code)
		}
		d.upload(fmt.Sprintf("movemovemovemovemov%d", i), "/raj.txt", "raj", "&replace=1&base=*movemovemovemovemov0")
		d.must(wire.NotYours, "POST", "/v1/move?replace=1&p=/raj.txt&to="+q("/"+name), nil, nil)
		if got, _ := os.Readlink(filepath.Join(d.dir, name)); got != to {
			t.Errorf("the link to %s leads to %q now", to, got)
		}
	}
	d.same("Footage/notes.txt", "the owner's notes")
}

// The owner deletes a folder while a file is on its way there.
func TestFolderIsMadeAgain(t *testing.T) {
	d := newDisk(t)
	d.must("", "POST", "/v1/mkdir?p=/Raj", nil, nil)
	d.must("", "POST", "/v1/mkdir?p=/Raj/Cards", nil, nil)
	id := "aaaaaaaaaaaaaaaaaaaa"
	d.must("", "POST", "/v1/new?size=3&id="+id+"&p=/Raj/Cards/a.mov", nil, nil)
	d.must("", "PUT", "/v1/new/"+id+"?at=0", []byte("abc"), nil)
	if err := os.RemoveAll(filepath.Join(d.dir, "Raj")); err != nil {
		t.Fatal(err)
	}
	d.must("", "POST", "/v1/new/"+id+"/done?size=3&have=3", nil, nil)
	d.same("Raj/Cards/a.mov", "abc")
	if !d.stat("/Raj").Added || !d.stat("/Raj/Cards/a.mov").Added {
		t.Fatal("it belongs to the owner now")
	}
}

// A file can take minutes to land on a slow disk. Nobody else waits for that.
func TestOthersGoOn(t *testing.T) {
	d := newDisk(t)
	id := "aaaaaaaaaaaaaaaaaaaa"
	d.must("", "POST", "/v1/new?size=10&id="+id+"&p=/Footage/big.mov", nil, nil)
	d.must("", "PUT", "/v1/new/"+id+"?at=0", []byte("0123456789"), nil)
	a := d.s.arrivals.get(id)
	a.io.Lock() // the disk is busy with it
	landed := make(chan string)
	go func() {
		_, code := d.do("POST", "/v1/new/"+id+"/done?size=10&have=10", nil, nil)
		landed <- code
	}()
	for {
		a.mu.Lock()
		on := a.landing
		a.mu.Unlock()
		if on {
			break
		}
		time.Sleep(time.Millisecond)
	}
	start := time.Now()
	if got := d.names("/Footage"); got != "Day 1|big.mov|notes.txt" {
		t.Errorf("the folder shows %s", got)
	}
	if got := d.version("/Footage/big.mov", "u"+id); got != "0123456789" {
		t.Errorf("it reads %q", got)
	}
	if code := d.upload("bbbbbbbbbbbbbbbbbbbb", "/Footage/small.txt", "small", ""); code != "" {
		t.Errorf("another file: %s", code)
	}
	d.must("", "POST", "/v1/move?p=/Footage/small.txt&to=/small.txt", nil, nil)
	d.must(wire.NotReady, "POST", "/v1/new/"+id+"/done?size=10&have=10", nil, nil)
	d.must(wire.NotReady, "PUT", "/v1/new/"+id+"?at=3", []byte("x"), nil)
	d.must("", "POST", "/v1/move?p=/Footage/big.mov&to=/moved.mov", nil, nil)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the others waited %v", took)
	}
	asked := make(chan wire.Arrived)
	go func() {
		var x wire.Arrived
		d.do("GET", "/v1/new/"+id, nil, &x)
		asked <- x
	}()
	time.Sleep(20 * time.Millisecond)
	a.io.Unlock()
	if code := <-landed; code != "" {
		t.Fatal(code)
	}
	if x := <-asked; x.Landed == nil || x.Path != "/moved.mov" {
		t.Fatalf("whoever asked hears %+v", x)
	}
	d.same("moved.mov", "0123456789")
}

// The power goes between two steps of a change. What is there afterwards must
// be the older state or the newer one, and still be known as added.
func TestHalfDone(t *testing.T) {
	const x, y = "xxxxxxxxxxxxxxxxxxxx", "yyyyyyyyyyyyyyyyyyyy"
	prepare := func() (d *disk, noteOf func(p string) *note) {
		d = newDisk(t)
		d.must("", "POST", "/v1/mkdir?p=/Raj", nil, nil)
		d.upload(x, "/Raj/x.txt", "x", "")
		d.upload(y, "/Raj/y.txt", "yy", "")
		return d, func(p string) *note { n, _ := d.s.notes.about(p); return &n }
	}
	begin := func(d *disk, c change) {
		t.Helper()
		if _, err := d.s.notes.begin(c); err != nil {
			t.Fatal(err)
		}
	}
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	again := func(d *disk) { d.crash(); d.start() }
	aside := func(d *disk, p string) string {
		t.Helper()
		fi, err := os.Stat(filepath.Join(d.dir, p))
		ok(err)
		to, err := d.s.asideFor(p, fi)
		ok(err)
		return to
	}
	check := func(d *disk, p, text, id string) {
		t.Helper()
		d.same(p, text)
		if e := d.stat("/" + p); !e.Added || wire.UploadOf(e.Ver) != id {
			t.Fatalf("%s is %+v", p, e)
		}
	}
	gone := func(d *disk, p string) {
		t.Helper()
		d.must(wire.NotFound, "GET", "/v1/stat?p=/"+p, nil, nil)
	}

	// A move onto another file.
	for step := range 4 {
		d, noteOf := prepare()
		c := change{From: "Raj/x.txt", To: "Raj/y.txt", Aside: aside(d, "Raj/y.txt")}
		begin(d, c)
		if step > 0 {
			ok(d.s.take(c.To, c.Aside, noteOf(c.To)))
		}
		if step == 2 {
			ok(renameFree(d.s.root, c.From, stopover(c.From)))
		}
		if step > 2 {
			ok(d.s.put(c.From, c.To, noteOf(c.From)))
		}
		again(d)
		if step < 3 {
			check(d, "Raj/x.txt", "x", x)
			check(d, "Raj/y.txt", "yy", y)
			continue
		}
		gone(d, "Raj/x.txt")
		check(d, "Raj/y.txt", "x", x)
		if got := d.version("/Raj/y.txt", "u"+y); got != "yy" {
			t.Fatalf("the older version reads %q", got)
		}
	}

	// A folder is moved.
	for step := range 2 {
		d, noteOf := prepare()
		c := change{From: "Raj", To: "Mia"}
		begin(d, c)
		at := "Raj"
		if step > 0 {
			ok(d.s.put(c.From, c.To, noteOf(c.From)))
			at = "Mia"
		}
		again(d)
		check(d, at+"/x.txt", "x", x)
		check(d, at+"/y.txt", "yy", y)
	}

	// The owner saves a file under the older name, before the box is back.
	d, _ := prepare()
	begin(d, change{From: "Raj/x.txt", To: "Raj/z.txt"})
	ok(renameFree(d.s.root, "Raj/x.txt", stopover("Raj/x.txt")))
	d.write("Raj/x.txt", "the owner's")
	again(d)
	d.same("Raj/x.txt", "the owner's")
	if got := d.version("/Raj/x.txt", "u"+x); got != "x" {
		t.Fatalf("the added one reads %q", got)
	}
	d.must("", "POST", "/v1/move?p=/Raj/y.txt&to=/Raj/z.txt", nil, nil)

	// The same with a small copy of a film.
	d, _ = prepare()
	d.must("", "POST", "/v1/mkdir?p=/Raj/Proxy", nil, nil)
	copy := small(films.ID{Size: 1, MTime: 1}, "")
	const z = "zzzzzzzzzzzzzzzzzzzz"
	d.upload(z, "/Raj/Proxy/z.mov", copy, "")
	begin(d, change{From: "Raj/Proxy/z.mov", To: "Raj/Proxy/a.mov"})
	ok(renameFree(d.s.root, "Raj/Proxy/z.mov", stopover("Raj/Proxy/z.mov")))
	d.write("Raj/Proxy/z.mov", "the owner's")
	again(d)
	if got := d.version("/Raj/Proxy/z.mov", "u"+z); got != copy {
		t.Fatalf("the added one reads %q", got)
	}

	// A file is deleted. Before the last step the owner has put another one there.
	for step := range 3 {
		d, _ := prepare()
		c := change{To: "Raj/x.txt"}
		c.Aside = aside(d, c.To)
		begin(d, c)
		if step == 2 {
			d.write("Raj/x.txt", "the owner's")
		}
		if step > 0 {
			ok(renameFree(d.s.root, c.To, c.Aside))
		}
		again(d)
		switch step {
		case 0:
			check(d, "Raj/x.txt", "x", x)
		case 1:
			gone(d, "Raj/x.txt")
		case 2:
			d.same("Raj/x.txt", "the owner's")
			if d.stat("/Raj/x.txt").Added {
				t.Fatal("the owner's file counts as added")
			}
		}
	}

	// A folder is made, and a file gets another time.
	var noteOf func(string) *note
	d, noteOf = prepare()
	begin(d, change{To: "New", Note: &note{By: "Raj", Dir: true}})
	begin(d, change{To: "Never", Note: &note{By: "Raj", Dir: true}})
	ok(os.Mkdir(filepath.Join(d.dir, "New"), 0o755))
	when := time.UnixMilli(1600000000000)
	n := noteOf("Raj/x.txt")
	n.MT = when.UnixNano()
	begin(d, change{To: "Raj/x.txt", Note: n})
	n = noteOf("Raj/y.txt")
	n.MT = when.UnixNano()
	begin(d, change{To: "Raj/y.txt", Note: n})
	ok(os.Chtimes(filepath.Join(d.dir, "Raj/x.txt"), when, when))
	again(d)
	if !d.stat("/New").Added {
		t.Fatal("the new folder is the owner's")
	}
	gone(d, "Never")
	check(d, "Raj/x.txt", "x", x)
	check(d, "Raj/y.txt", "yy", y)
	d.crash()
	d.start() // and nothing of that comes back
	check(d, "Raj/x.txt", "x", x)
	if nos, _ := d.s.notes.open(); len(nos) != 0 {
		t.Fatalf("still under way: %v", nos)
	}
}

// The notes survive a line that was cut off, a new file that was not complete,
// and a name longer than any buffer.
func TestDamagedNotes(t *testing.T) {
	d := newDisk(t)
	d.upload("aaaaaaaaaaaaaaaaaaaa", "/a.txt", "a", "")
	log := func(gen int) string { return filepath.Join(d.dir, fmt.Sprintf(notesFile, gen)) }
	gen := d.s.notes.gen
	add := func(name, text string) {
		f, err := os.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(text)
		f.Close()
	}
	d.crash()
	add(log(gen), "\x00\x00\x00\xff{\"set\":\"b.t")
	add(log(gen+1), `{"set":"z.txt","note":{"by":"x"}}`+"\n")
	d.start()
	d.upload("bbbbbbbbbbbbbbbbbbbb", "/b.txt", "b", "")
	d.must("", "POST", "/v1/mkdir?p=/long", nil, nil, wire.HeaderName, strings.Repeat("%3C", 100_000))
	d.upload("cccccccccccccccccccc", "/c.txt", "c", "")
	d.crash()
	gen = d.s.notes.gen
	add(log(gen), "{")
	d.start()
	for _, p := range []string{"/a.txt", "/b.txt", "/c.txt", "/long"} {
		if e := d.stat(p); !e.Added {
			t.Errorf("%s belongs to the owner now", p)
		}
	}
	if by := d.stat("/long").By; len(by) != 100 {
		t.Errorf("a name of %d letters", len(by))
	}

	// The file does not grow for ever.
	n := d.s.notes
	for i := range foldAfter/2 + 100 {
		if i < 100 {
			n.over(fmt.Sprintf("%020d", i))
		}
		no, err := n.begin(change{To: "x"})
		if err != nil {
			t.Fatal(err)
		}
		n.end(no, false, nil)
	}
	d.must("", "POST", "/v1/mkdir?p=/folded", nil, nil)
	if n.lines > 500 || n.gen == gen {
		t.Errorf("%d lines in file %d", n.lines, n.gen)
	}
	if left, _ := filepath.Glob(filepath.Join(d.dir, own, "added*")); len(left) != 1 {
		t.Errorf("there is %v", left)
	}
	d.crash()
	d.start()
	if !d.stat("/a.txt").Added || !d.stat("/folded").Added || !d.s.notes.isOver(fmt.Sprintf("%020d", 7)) {
		t.Error("something is missing in the new file")
	}
}

// Requests our app never makes must not hold up or fill up the box.
func TestStrangeRequests(t *testing.T) {
	d := newDisk(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ask := func(method, path string, body io.Reader, head ...string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, d.web.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer key")
		for i := 0; i+1 < len(head); i += 2 {
			req.Header.Set(head[i], head[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		n, _ := io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, fmt.Sprintf("%d of %s", n, resp.Header.Get("Content-Length"))
	}
	want := func(status int, method, path string, body io.Reader, head ...string) {
		t.Helper()
		if got, _ := ask(method, path, body, head...); got != status {
			t.Errorf("%s %.60s: %d, want %d", method, path, got, status)
		}
	}
	me := []string{wire.HeaderDevice, "raj-pc"}
	if _, n := ask("HEAD", "/v1/file?p=/Footage/notes.txt", nil); n != "0 of 17" {
		t.Errorf("HEAD gives %s", n)
	}
	want(200, "GET", "/v1/file?p=/Footage/notes.txt", nil, wire.HeaderOnce, "x")
	if len(d.s.answers.by) != 0 {
		t.Error("a file is kept in memory")
	}
	want(400, "POST", "/v1/mkdir?p=/x", nil)
	want(400, "POST", "/v1/mkdir?p=/x", strings.NewReader("content"), me...)
	want(400, "POST", "/v1/mkdir?p="+q("/\xff"), nil, me...)
	want(400, "DELETE", "/v1/new/"+strings.Repeat("z", 10_000), nil, me...)
	want(400, "GET", "/v1/new/short", nil, me...)
	want(404, "GET", "/v1/dir?p=/Footage/notes.txt/x", nil)
	want(404, "GET", "/v1/file?p=/Footage/notes.txt/x", nil)
	if err := exec.Command("mkfifo", filepath.Join(d.dir, "Footage/pipe")).Run(); err == nil { // some disks have none
		want(400, "GET", "/v1/file?p=/Footage/pipe", nil)
	}
	if got := d.names("/Footage"); got != "Day 1|notes.txt" {
		t.Errorf("the folder shows %s", got)
	}

	// A file that gets shorter at the last moment.
	id := "aaaaaaaaaaaaaaaaaaaa"
	d.must("", "POST", "/v1/new?size=1000&id="+id+"&p=/Footage/x.txt", nil, nil)
	d.must("", "PUT", "/v1/new/"+id+"?at=0", bytes.Repeat([]byte("x"), 1000), nil)
	d.write("Footage/x.txt", "the owner's")
	d.must(wire.NotYours, "POST", "/v1/new/"+id+"/done?size=500&have=500", nil, nil)
	if got := d.version("/Footage/x.txt", "u"+id); got != strings.Repeat("x", 500) {
		t.Errorf("it reads %q", got)
	}
	d.do("GET", "/v1/file?p=/Footage/x.txt&v=u"+id, nil, nil, "Range", "bytes=600-700")
	os.Remove(filepath.Join(d.dir, "Footage/x.txt"))
	d.must("", "POST", "/v1/new/"+id+"/done?size=1000&have=500", nil, nil)
	d.same("Footage/x.txt", strings.Repeat("x", 500)+strings.Repeat("\x00", 500))
}

// What was on its way when the program was killed and cannot go on takes no
// room, and nobody else may use the disk at the same time.
func TestStartingAgain(t *testing.T) {
	d := newDisk(t)
	if s, err := Open(d.dir, "Test disk", "key"); err == nil {
		s.Close()
		t.Fatal("two programs share the same disk")
	}
	d.must("", "POST", "/v1/new?size=9&id=aaaaaaaaaaaaaaaaaaaa&p=/a.mov", nil, nil)
	d.must("", "PUT", "/v1/new/aaaaaaaaaaaaaaaaaaaa?at=0", []byte("abc"), nil)
	d.crash()
	d.start()
	if left, _ := os.ReadDir(filepath.Join(d.dir, arrivingDir)); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
	d.must(wire.NotFound, "GET", "/v1/new/aaaaaaaaaaaaaaaaaaaa", nil, nil) // so it comes again
	d.must("", "POST", "/v1/new?size=9&id=aaaaaaaaaaaaaaaaaaaa&p=/a.mov", nil, nil)
}

// Somebody copies a folder with thousands of small files.
func TestManySmallFiles(t *testing.T) {
	d := newDisk(t)
	const n = 1500
	id := func(i int) string { return fmt.Sprintf("%020d", i) }
	all := make(chan int)
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range all {
				if i < n {
					d.do("POST", fmt.Sprintf("/v1/new?size=4&id=%s&p=/%04d.txt", id(i), i), nil, nil)
				} else if i < 2*n {
					d.do("PUT", "/v1/new/"+id(i-n)+"?at=0", []byte("text"), nil)
				} else if _, code := d.do("POST", "/v1/new/"+id(i-2*n)+"/done?size=4&have=4", nil, nil); code != "" {
					t.Errorf("file %d: %s", i-2*n, code)
				}
			}
		}()
	}
	for i := range 2 * n {
		all <- i
	}
	if open, _ := os.ReadDir("/proc/self/fd"); len(open) > 300 {
		t.Errorf("%d files are open", len(open))
	}
	start := time.Now()
	for i := range n {
		all <- 2*n + i
	}
	close(all)
	wg.Wait()
	t.Logf("%d files landed in %v", n, time.Since(start))
	if got := strings.Count(d.names("/"), ".txt"); got != n {
		t.Errorf("there are %d", got)
	}
	if len(d.s.arrivals.dirs) != 0 || len(d.s.arrivals.all) != 0 {
		t.Errorf("%d are still on their way", len(d.s.arrivals.all))
	}
}

// People without the key cannot keep the others out.
func TestStrangers(t *testing.T) {
	d := newDisk(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error)
	go func() { ended <- d.s.Serve(ctx, l, nil) }()
	at := l.Addr().String()
	hello := func(key string) (int, error) {
		req, _ := http.NewRequest("GET", "http://"+at+"/v1/hello", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		return resp.StatusCode, nil
	}

	// Somebody is reading, and stays.
	guest, err := net.Dial("tcp", at)
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	say := func(c net.Conn, text string) string {
		c.SetDeadline(time.Now().Add(5 * time.Second))
		io.WriteString(c, text)
		b := make([]byte, 400)
		n, _ := c.Read(b)
		return string(b[:n])
	}
	const get = "GET /v1/hello HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer key\r\n\r\n"
	if got := say(guest, get); !strings.HasPrefix(got, "HTTP/1.1 200") {
		t.Fatalf("hello: %q", got)
	}
	var lot []net.Conn
	for range 500 {
		c, err := net.Dial("tcp", at)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		io.WriteString(c, "POST /v1/mkdir HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n")
		lot = append(lot, c)
	}
	if code, err := hello("key"); code != 200 {
		t.Fatalf("with 500 strangers at the door: %d %v", code, err)
	}
	if code, err := hello("other"); code != 401 {
		t.Fatalf("a wrong key: %d %v", code, err)
	}
	if got := say(guest, get); !strings.HasPrefix(got, "HTTP/1.1 200") {
		t.Fatalf("whoever was there before: %q", got)
	}
	lot[0].SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := lot[0].Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the first stranger is still there: %v", err)
	}
	cancel()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("it does not end")
	}
}

// Many disks find a file whatever its capitals are, and change nothing when
// only those change.
func TestCapitals(t *testing.T) {
	d := newDisk(t)
	d.must("", "POST", "/v1/mkdir?p=/raj", nil, nil)
	d.upload("aaaaaaaaaaaaaaaaaaaa", "/raj/case.txt", "x", "")
	d.must("", "POST", "/v1/move?p=/raj/case.txt&to=/raj/Case.TXT", nil, nil)
	if got := d.names("/raj"); got != "Case.TXT" {
		t.Errorf("the file is %s", got)
	}
	d.must("", "POST", "/v1/move?p=/raj&to=/Raj", nil, nil)
	if got := d.names("/"); got != "Footage|Raj" {
		t.Errorf("there is %s", got)
	}
	if e := d.stat("/Raj/Case.TXT"); !e.Added || !d.stat("/Raj").Added {
		t.Errorf("it is %+v", e)
	}
	d.must(wire.NotYours, "POST", "/v1/move?p=/Footage&to=/footage", nil, nil)
	d.must("", "POST", "/v1/remove?v=*aaaaaaaaaaaaaaaaaaaa&p=/Raj/Case.TXT", nil, nil)
	d.must("", "POST", "/v1/remove?dir=1&p=/Raj", nil, nil)
}

// The disk is full when a change has just happened, so nobody can write that
// down. The next change must not come before that line.
func TestNotesOnAFullDisk(t *testing.T) {
	d := newDisk(t)
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Skip(err)
	}
	defer full.Close()
	for _, text := range []string{"a", "b"} {
		if code := d.upload(strings.Repeat(text, 20), "/"+text+".txt", text, ""); code != "" {
			t.Fatal(code)
		}
	}
	n := d.s.notes
	begin := func(c change) int64 {
		no, err := n.begin(c)
		if err != nil {
			t.Fatal(err)
		}
		return no
	}
	no := begin(change{From: "a.txt", To: "c.txt"})
	log := n.log.Swap(full)
	n.end(no, true, nil)
	if _, err := n.begin(change{From: "b.txt", To: "d.txt"}); err == nil {
		t.Fatal("a change began, and it is not written down")
	}
	n.end(begin(change{To: "b.txt"}), true, nil) // makes room
	n.log.Store(log)
	n.end(begin(change{From: "c.txt", To: "e.txt"}), true, nil)
	n.over("cccccccccccccccccccc")

	// The disk took a part of these lines, and then all of them once more.
	b, _ := os.ReadFile(log.Name())
	if _, err := log.Write(append([]byte("{\"so\n"), b...)); err != nil {
		t.Fatal(err)
	}
	again, err := openNotes(d.s.root, d.s.top, d.s.held[0])
	if err != nil {
		t.Fatal(err)
	}
	defer again.close()
	for _, x := range []*notes{n, again} {
		if got := slices.Sorted(maps.Keys(x.m)); fmt.Sprint(got) != "[e.txt]" || x.m["e.txt"].Ver != n.m["e.txt"].Ver || len(x.soon) > 0 || !x.isOver("cccccccccccccccccccc") {
			t.Errorf("the notes are about %v, and %d changes are open", got, len(x.soon))
		}
	}
}
