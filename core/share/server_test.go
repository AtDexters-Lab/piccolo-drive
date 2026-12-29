package share

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/films"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

func init() { partsWait = 150 * time.Millisecond }

type disk struct {
	t   *testing.T
	dir string
	s   *Server
	web *httptest.Server
}

func newDisk(t *testing.T) *disk {
	d := &disk{t: t, dir: t.TempDir()}
	d.write("Footage/Day 1/A001.mov", "the owner's film")
	d.write("Footage/notes.txt", "the owner's notes")
	d.write("System Volume Information/secret", "x")
	d.start()
	t.Cleanup(func() { d.web.Close(); d.s.Close() })
	return d
}

func (d *disk) write(name, text string) {
	d.t.Helper()
	full := filepath.Join(d.dir, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
		d.t.Fatal(err)
	}
}

func (d *disk) start() {
	s, err := Open(d.dir, "Test disk", "key")
	if err != nil {
		d.t.Fatal(err)
	}
	d.s, d.web = s, httptest.NewServer(s.Handler())
}

func (d *disk) restart() {
	d.web.Close()
	if err := d.s.Close(); err != nil {
		d.t.Fatal(err)
	}
	d.start()
}

// do sends a request and returns the status, the problem code and the body.
func (d *disk) do(method, path string, body []byte, out any, head ...string) (int, string) {
	d.t.Helper()
	req, err := http.NewRequest(method, d.web.URL+path, bytes.NewReader(body))
	if err != nil {
		d.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer key")
	req.Header.Set(wire.HeaderName, "Raj")
	req.Header.Set(wire.HeaderDevice, "raj-pc")
	for i := 0; i+1 < len(head); i += 2 {
		req.Header.Set(head[i], head[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "cut off"
	}
	if resp.StatusCode >= 300 {
		var p wire.Problem
		json.Unmarshal(b, &p)
		return resp.StatusCode, p.Code
	}
	switch x := out.(type) {
	case nil:
	case *[]byte:
		*x = b
	default:
		if err := json.Unmarshal(b, out); err != nil {
			d.t.Fatalf("%s %s: %v in %q", method, path, err, b)
		}
	}
	return resp.StatusCode, ""
}

func (d *disk) must(want, method, path string, body []byte, out any, head ...string) {
	d.t.Helper()
	if _, code := d.do(method, path, body, out, head...); code != want {
		d.t.Fatalf("%s %s: got %q, want %q", method, path, code, want)
	}
}

func q(p string) string { return url.QueryEscape(p) }

func (d *disk) upload(id, p, text, extra string) string {
	d.t.Helper()
	if _, code := d.do("POST", "/v1/new?id="+id+"&p="+q(p)+"&size="+strconv.Itoa(len(text))+extra, nil, nil); code != "" {
		return code
	}
	d.must("", "PUT", "/v1/new/"+id+"?at=0", []byte(text), nil)
	_, code := d.do("POST", fmt.Sprintf("/v1/new/%s/done?p=%s&size=%d&have=%d&mtime=1700000000000", id, q(p), len(text), len(text)), nil, nil)
	return code
}

func (d *disk) names(p string) string {
	d.t.Helper()
	var l []wire.Listing
	d.must("", "GET", "/v1/dir?p="+q(p), nil, &l)
	var out []string
	for _, e := range l[0].Entries {
		out = append(out, e.Name)
	}
	return strings.Join(out, "|")
}

func (d *disk) same(name, want string) {
	d.t.Helper()
	got, err := os.ReadFile(filepath.Join(d.dir, name))
	if err != nil || string(got) != want {
		d.t.Fatalf("%s is now %.40q (%v), want %.40q", name, got, err, want)
	}
}

func TestOwnersFilesStay(t *testing.T) {
	d := newDisk(t)
	owner := func() {
		t.Helper()
		d.same("Footage/Day 1/A001.mov", "the owner's film")
		d.same("Footage/notes.txt", "the owner's notes")
	}
	yours := wire.NotYours
	d.must(yours, "POST", "/v1/remove?p="+q("/Footage/notes.txt"), nil, nil)
	d.must(yours, "POST", "/v1/remove?dir=1&p="+q("/Footage/Day 1"), nil, nil)
	d.must(yours, "POST", "/v1/remove?dir=1&p="+q("/"), nil, nil)
	d.must(yours, "POST", "/v1/move?p="+q("/Footage/notes.txt")+"&to="+q("/Footage/mine.txt"), nil, nil)
	d.must(yours, "POST", "/v1/move?p="+q("/Footage")+"&to="+q("/Footage 2"), nil, nil)
	d.must(yours, "POST", "/v1/move?p="+q("/Footage/notes.txt")+"&to="+q("/$RECYCLE.BIN/S-1/notes.txt"), nil, nil)
	for _, extra := range []string{"", "&replace=1"} {
		if code := d.upload("aaaaaaaaaaaaaaaaaaaa", "/Footage/notes.txt", "overwritten", extra); code != yours {
			t.Fatalf("writing over the owner's file: %q", code)
		}
	}
	owner()

	// Adding works, and what was added can be changed and removed again.
	if code := d.upload("bbbbbbbbbbbbbbbbbbbb", "/Footage/Day 1/cut.aep", "one", ""); code != "" {
		t.Fatal(code)
	}
	d.same("Footage/Day 1/cut.aep", "one")
	d.must(wire.Exists, "POST", "/v1/new?id=cccccccccccccccccccc&p="+q("/Footage/Day 1/cut.aep"), nil, nil, wire.HeaderDevice, "mia-pc")
	if code := d.upload("dddddddddddddddddddd", "/Footage/Day 1/cut.aep", "three", "&replace=1&base=*bbbbbbbbbbbbbbbbbbbb"); code != "" {
		t.Fatal(code)
	}
	d.same("Footage/Day 1/cut.aep", "three")
	d.must(yours, "POST", "/v1/move?replace=1&p="+q("/Footage/Day 1/cut.aep")+"&to="+q("/Footage/notes.txt"), nil, nil)
	d.must("", "POST", "/v1/move?p="+q("/Footage/Day 1/cut.aep")+"&to="+q("/Footage/cut.aep"), nil, nil)
	d.same("Footage/cut.aep", "three")

	// An added folder that got one of the owner's files stays.
	d.must("", "POST", "/v1/mkdir?p="+q("/Raj"), nil, nil)
	d.must(wire.Exists, "POST", "/v1/mkdir?p="+q("/Raj"), nil, nil)
	d.must("", "POST", "/v1/move?p="+q("/Footage/cut.aep")+"&to="+q("/Raj/cut.aep"), nil, nil)
	d.must("", "POST", "/v1/move?p="+q("/Raj")+"&to="+q("/Raj's work"), nil, nil)
	d.same("Raj's work/cut.aep", "three")
	d.write("Raj's work/from the owner.txt", "hello")
	d.must(yours, "POST", "/v1/move?p="+q("/Raj's work")+"&to="+q("/Raj"), nil, nil)
	d.must(yours, "POST", "/v1/remove?p="+q("/Raj's work/from the owner.txt"), nil, nil)
	d.must(wire.NotEmpty, "POST", "/v1/remove?dir=1&p="+q("/Raj's work"), nil, nil)

	// Once the owner has changed an added file on the disk, it is the owner's.
	d.write("Raj's work/cut.aep", "the owner worked on it")
	d.must(yours, "POST", "/v1/remove?p="+q("/Raj's work/cut.aep"), nil, nil)

	// All of this holds after a restart too.
	if code := d.upload("eeeeeeeeeeeeeeeeeeee", "/later.txt", "later", ""); code != "" {
		t.Fatal(code)
	}
	d.restart()
	d.must(yours, "POST", "/v1/remove?p="+q("/Footage/notes.txt"), nil, nil)
	d.must("", "POST", "/v1/remove?v=*eeeeeeeeeeeeeeeeeeee&p="+q("/later.txt"), nil, nil)
	owner()
}

func TestStaysOnTheDisk(t *testing.T) {
	d := newDisk(t)
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "private.txt"), []byte("private"), 0o644)
	os.Symlink(other, filepath.Join(d.dir, "way out"))
	os.Symlink(filepath.Join(other, "private.txt"), filepath.Join(d.dir, "Footage/file out"))
	if got := d.names("/"); got != "Footage" {
		t.Fatalf("the disk shows %q", got)
	}
	if got := d.names("/Footage"); got != "Day 1|notes.txt" {
		t.Fatalf("the folder shows %q", got)
	}
	for _, p := range []string{"/way out/private.txt", "/Footage/file out", "/../private.txt", "/Footage/../../private.txt",
		"/.piccolo/disk-id", "/.PICCOLO/lock", "/.piccolo. /disk-id", "/Footage/../.piccolo/disk-id", "/System Volume Information/secret"} {
		var b []byte
		if status, _ := d.do("GET", "/v1/file?p="+q(p), nil, &b); status < 400 {
			t.Errorf("%s could be read: %q", p, b)
		}
		if code := d.upload("ffffffffffffffffffff", p+".x", "x", ""); code == "" && !strings.Contains(p, "file out") && !strings.Contains(p, "..") {
			t.Errorf("%s could be written", p)
		}
	}
	if left, _ := os.ReadDir(other); len(left) != 1 {
		t.Errorf("something was written outside the disk: %v", left)
	}
	d.must(wire.Bad, "GET", "/v1/file?p=Footage", nil, nil)
	req, _ := http.NewRequest("GET", d.web.URL+"/v1/dir?p=/", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a wrong key: %v %v", resp, err)
	}
}

func noise(seed uint64, n int) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewPCG(seed, 1))
	for i := 0; i+8 <= n; i += 8 {
		x := r.Uint64()
		for j := range 8 {
			b[i+j] = byte(x >> (8 * j))
		}
	}
	return b
}

// Parts come in any order, over several connections, some twice, while two
// others read the file from the start and from the end.
func TestReadWhileArriving(t *testing.T) {
	d := newDisk(t)
	const part = 300_000
	film := noise(7, 40*part+1234)
	id := "gggggggggggggggggggg"
	d.must("", "POST", fmt.Sprintf("/v1/new?id=%s&p=%s&size=%d", id, q("/Footage/new.mov"), len(film)), nil, nil)
	d.must(wire.NotReady, "GET", "/v1/file?v=u"+id+"&p="+q("/Footage/new.mov"), nil, nil, "Range", "bytes=0-9", wire.HeaderClass, "1")

	var wg sync.WaitGroup
	read := func(from, to int) {
		defer wg.Done()
		var got []byte
		if status, code := d.do("GET", "/v1/file?v=u"+id+"&p="+q("/Footage/new.mov"), nil, &got, "Range", fmt.Sprintf("bytes=%d-%d", from, to-1)); code != "" || status != 206 {
			t.Errorf("reading %d-%d: %d %s", from, to, status, code)
		} else if !bytes.Equal(got, film[from:to]) {
			t.Errorf("reading %d-%d gave something else", from, to)
		}
	}
	wg.Add(3)
	go read(0, len(film))
	go read(len(film)-5000, len(film))
	go read(17*part+5, 21*part+77)
	time.Sleep(50 * time.Millisecond)

	order := rand.New(rand.NewPCG(1, 2)).Perm(41)
	order = append(order, order[:5]...)
	parts := make(chan int)
	var senders sync.WaitGroup
	for range 4 {
		senders.Add(1)
		go func() {
			defer senders.Done()
			for k := range parts {
				d.do("PUT", fmt.Sprintf("/v1/new/%s?at=%d", id, k*part), film[k*part:min(len(film), (k+1)*part)], nil)
			}
		}()
	}
	for i, k := range order {
		if i == 20 {
			var e wire.Entry
			d.must("", "GET", "/v1/stat?p="+q("/Footage/new.mov"), nil, &e)
			if !e.Arriving || e.Size != int64(len(film)) || e.By != "Raj" {
				t.Errorf("halfway it looks like %+v", e)
			}
			if d.names("/Footage") != "Day 1|new.mov|notes.txt" {
				t.Errorf("halfway the folder shows %s", d.names("/Footage"))
			}
		}
		parts <- k
	}
	close(parts)
	senders.Wait()
	wg.Wait()
	d.must(wire.NotReady, "POST", fmt.Sprintf("/v1/new/%s/done?size=%d&have=5", id, len(film)), nil, nil)
	var e wire.Entry
	done := fmt.Sprintf("/v1/new/%s/done?p=%s&size=%d&have=%d&mtime=1700000000000", id, q("/Footage/new.mov"), len(film), len(film))
	d.must("", "POST", done, nil, &e)
	if wire.UploadOf(e.Ver) != id || e.Arriving || e.MTime != 1700000000000 {
		t.Fatalf("at the end it looks like %+v", e)
	}
	d.must("", "POST", done, nil, &e) // our answer may have been lost
	d.same("Footage/new.mov", string(film))
	wg.Add(1)
	read(3*part+1, 9*part)
	left, _ := os.ReadDir(filepath.Join(d.dir, arrivingDir))
	if len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

// The sending computer hears with every part what somebody waits for in all of
// its files, so it can send that first. The others' files are not its business.
func TestSaysWhatSomebodyWaitsFor(t *testing.T) {
	d := newDisk(t)
	mia := []string{wire.HeaderDevice, "mia-pc"}
	ids := []string{NewID(20), NewID(20), NewID(20)}
	for i, id := range ids {
		var who []string
		if i == 2 {
			who = mia
		}
		d.must("", "POST", fmt.Sprintf("/v1/new?id=%s&p=/%d.mov&size=%d", id, i, 9*wantBlock), nil, nil, who...)
	}
	var u wire.Upload
	d.must("", "PUT", "/v1/new/"+ids[0]+"?at=0", noise(1, wantBlock), &u)
	if u.Waits == nil || len(u.Waits) > 0 {
		t.Fatalf("nobody waits, but the box says %v", u.Waits)
	}
	read := make(chan string, 2)
	for i := 1; i < 3; i++ {
		go func() {
			var b []byte
			_, code := d.do("GET", fmt.Sprintf("/v1/file?p=/%d.mov&v=u%s", i, ids[i]), nil, &b, "Range", fmt.Sprintf("bytes=%d-%d", 5*wantBlock+7, 5*wantBlock+16))
			read <- fmt.Sprint(i, code, len(b))
		}()
	}
	for at, end := 1, time.Now().Add(10*time.Second); len(u.Waits) == 0 || at < 4; at++ {
		if time.Now().After(end) {
			t.Fatalf("the box never says that somebody waits: %+v", u)
		}
		time.Sleep(20 * time.Millisecond)
		u = wire.Upload{}
		d.must("", "PUT", fmt.Sprintf("/v1/new/%s?at=%d", ids[0], at%9*wantBlock), noise(1, wantBlock), &u)
	}
	want := wire.Wait{ID: ids[1], Want: [][2]int64{{5 * wantBlock, 6 * wantBlock}}}
	if len(u.Want) > 0 || fmt.Sprint(u.Waits) != fmt.Sprint([]wire.Wait{want}) {
		t.Fatalf("the box says %+v, want only %+v", u, want)
	}
	d.must("", "PUT", fmt.Sprintf("/v1/new/%s?at=%d&holes=1", ids[1], 5*wantBlock), noise(2, wantBlock), nil)
	d.must("", "PUT", fmt.Sprintf("/v1/new/%s?at=%d&holes=1", ids[2], 5*wantBlock), noise(3, wantBlock), nil, mia...)
	for range 2 {
		if x := <-read; x != "110" && x != "210" {
			t.Fatalf("reading: %s", x)
		}
	}
	d.must("", "PUT", fmt.Sprintf("/v1/new/%s?at=0", ids[0]), noise(1, wantBlock), &u)
	if len(u.Waits) > 0 || d.s.arrivals.waits.Load() != 0 {
		t.Fatalf("nobody waits any more, but the box says %v", u.Waits)
	}
}

func TestResumeAfterPowerCut(t *testing.T) {
	d := newDisk(t)
	film := noise(9, 5<<20)
	id := "hhhhhhhhhhhhhhhhhhhh"
	d.must("", "POST", fmt.Sprintf("/v1/new?id=%s&p=/a.mov&size=%d", id, len(film)), nil, nil)
	put := func(from, to int) {
		t.Helper()
		d.must("", "PUT", fmt.Sprintf("/v1/new/%s?at=%d", id, from), film[from:to], nil)
	}
	put(0, 1<<20)
	put(4<<20, 5<<20)
	d.restart()
	var have wire.Arrived
	d.must("", "GET", "/v1/new/"+id, nil, &have)
	if fmt.Sprint(have.Parts) != "[[0 1048576] [4194304 5242880]]" || have.Path != "/a.mov" {
		t.Fatalf("after the restart it has %v", have)
	}
	var tail []byte
	d.must("", "GET", "/v1/file?p=/a.mov&v=u"+id, nil, &tail, "Range", "bytes=5000000-")
	if !bytes.Equal(tail, film[5000000:]) {
		t.Fatal("the end reads differently")
	}
	put(1<<20, 4<<20)
	d.must("", "POST", fmt.Sprintf("/v1/new/%s/done?p=/a.mov&size=%d&have=%d", id, len(film), len(film)), nil, nil)
	d.same("a.mov", string(film))
}

// A program changed the middle of an added file and made it longer.
func TestChangeInPlace(t *testing.T) {
	d := newDisk(t)
	old := noise(3, 900_000)
	if code := d.upload("iiiiiiiiiiiiiiiiiiii", "/p.prproj", string(old), ""); code != "" {
		t.Fatal(code)
	}
	id := "jjjjjjjjjjjjjjjjjjjj"
	d.must(wire.Changed, "POST", "/v1/new?id="+id+"&p=/p.prproj&replace=1&base=uold", nil, nil, wire.HeaderDevice, "mia-pc")
	d.must("", "POST", "/v1/new?id="+id+"&p=/p.prproj&replace=1&base=*iiiiiiiiiiiiiiiiiiii", nil, nil)
	d.must("", "PUT", "/v1/new/"+id+"?at=500000", []byte("CHANGED"), nil)
	d.must("", "PUT", "/v1/new/"+id+"?at=950000", []byte("END"), nil)
	d.must("", "POST", "/v1/new/"+id+"/done?p=/p.prproj&size=950003&have=10&keep=800000&from=uiiiiiiiiiiiiiiiiiiii", nil, nil)
	want := make([]byte, 950_003)
	copy(want, old[:800_000])
	copy(want[500_000:], "CHANGED")
	copy(want[950_000:], "END")
	d.same("p.prproj", string(want))

	// Two people changed the same version. The second one is told, and both
	// versions can still be read.
	var b []byte
	d.must("", "GET", "/v1/file?p=/p.prproj&v=uiiiiiiiiiiiiiiiiiiii", nil, &b)
	if !bytes.Equal(b, old) {
		t.Fatal("the older version is not there any more")
	}
	d.must(wire.Changed, "POST", "/v1/new?id=llllllllllllllllllll&p=/p.prproj&replace=1&base=*iiiiiiiiiiiiiiiiiiii", nil, nil, wire.HeaderDevice, "mia-pc")
	if code := d.upload("mmmmmmmmmmmmmmmmmmmm", "/p.prproj", "mine", "&replace=1&base=*jjjjjjjjjjjjjjjjjjjj"); code != "" {
		t.Fatalf("the first one got %q", code)
	}
	d.must(wire.Changed, "POST", "/v1/new?id=nnnnnnnnnnnnnnnnnnnn&p=/p.prproj&replace=1&base=*jjjjjjjjjjjjjjjjjjjj", nil, nil, wire.HeaderDevice, "mia-pc")
	d.same("p.prproj", "mine")

	// The answer to "done" got lost, and then the file was deleted.
	d.must("", "DELETE", "/v1/new/mmmmmmmmmmmmmmmmmmmm", nil, nil)
	d.must(wire.NotFound, "GET", "/v1/stat?p=/p.prproj", nil, nil)
}

// A box with a 32-bit system opens files over 2 GB only when it is asked to.
// GOARCH=386 go test shows that on any PC.
func TestLargeFiles(t *testing.T) {
	d := newDisk(t)
	const far = int64(5 << 30)
	f, err := os.Create(filepath.Join(d.dir, "Footage/film.mov"))
	if err == nil {
		_, err = f.WriteAt([]byte("the end"), far)
		f.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	last := func(p, want string) {
		t.Helper()
		var b []byte
		d.must("", "GET", "/v1/file?p="+q(p), nil, &b, "Range", fmt.Sprintf("bytes=%d-%d", far, far+6))
		if string(b) != want {
			t.Fatalf("%s ends with %q", p, b)
		}
	}
	last("/Footage/film.mov", "the end")
	new := "/v1/new/" + strings.Repeat("l", 20)
	d.must("", "POST", fmt.Sprintf("/v1/new?id=%s&p=/mine.mov&size=%d", new[8:], far+7), nil, nil)
	d.must("", "PUT", fmt.Sprintf("%s?at=%d&holes=1", new, far), []byte("my end."), nil)
	last("/mine.mov", "my end.") // while it is arriving
	d.must("", "PUT", new+"?at=0&holes=1", []byte("start"), nil)
	d.must("", "POST", fmt.Sprintf("%s/done?p=/mine.mov&size=%d&have=12&mtime=1700000000000", new, far+7), nil, nil)
	last("/mine.mov", "my end.")
	d.must("", "POST", "/v1/time?p=/mine.mov&mtime=1600000000000&v=*"+new[8:], nil, nil)
	d.restart()
	last("/mine.mov", "my end.")
}

func TestRecycleBinAndMoves(t *testing.T) {
	d := newDisk(t)
	d.must("", "POST", "/v1/mkdir?p="+q("/$RECYCLE.BIN/S-1-5"), nil, nil)
	if code := d.upload("kkkkkkkkkkkkkkkkkkkk", "/draft.txt", "draft", ""); code != "" {
		t.Fatal(code)
	}
	d.must(wire.Newer, "POST", "/v1/move?p=/draft.txt&to="+q("/$RECYCLE.BIN/S-1-5/$R1.txt"), nil, nil)
	d.must("", "POST", "/v1/move?v=*kkkkkkkkkkkkkkkkkkkk&p=/draft.txt&to="+q("/$RECYCLE.BIN/S-1-5/$R1.txt"), nil, nil)
	if got := d.names("/$recycle.bin/S-1-5"); got != "$R1.txt" {
		t.Fatalf("the bin holds %q", got)
	}
	d.must(wire.NotFound, "GET", "/v1/dir?p="+q("/$RECYCLE.BIN"), nil, nil, wire.HeaderDevice, "another-pc")
	var b []byte
	d.must("", "GET", "/v1/file?p=/draft.txt&v=ukkkkkkkkkkkkkkkkkkkk", nil, &b) // still open somewhere
	if string(b) != "draft" {
		t.Fatalf("after moving it reads %q", b)
	}
	d.must("", "POST", "/v1/move?p="+q("/$RECYCLE.BIN/S-1-5/$R1.txt")+"&to=/draft.txt", nil, nil)
	d.same("draft.txt", "draft")
	d.must("", "POST", "/v1/remove?v=*kkkkkkkkkkkkkkkkkkkk&p=/draft.txt", nil, nil) // it is still an added file
}

func TestChanges(t *testing.T) {
	d := newDisk(t)
	var h wire.Hello
	d.must("", "GET", "/v1/hello", nil, &h)
	if h.Disk != "Test disk" || h.Size == 0 || h.DiskID == "" {
		t.Fatalf("hello %+v", h)
	}
	got := make(chan wire.Changes, 1)
	go func() {
		var c wire.Changes
		d.do("GET", fmt.Sprintf("/v1/changes?epoch=%s&since=%d", h.Epoch, h.Seq), nil, &c)
		got <- c
	}()
	time.Sleep(30 * time.Millisecond)
	d.must("", "POST", "/v1/mkdir?p="+q("/Footage/Raj"), nil, nil)
	select {
	case c := <-got:
		if fmt.Sprint(c.Dirs) != "[/Footage]" || c.Reset || c.Seq != h.Seq+1 {
			t.Fatalf("changes %+v", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nobody told us")
	}
	d.restart()
	var c wire.Changes
	d.must("", "GET", fmt.Sprintf("/v1/changes?epoch=%s&since=%d", h.Epoch, h.Seq), nil, &c)
	if !c.Reset || c.Epoch == h.Epoch {
		t.Fatalf("after a restart %+v", c)
	}
}

// Whoever reads a file keeps reading it when it becomes complete, and never
// gets anything wrong when it is given up instead.
func TestReadThroughTheEnd(t *testing.T) {
	d := newDisk(t)
	text := noise(9, 400_000)
	for round := range 60 {
		id := fmt.Sprintf("endendendendendend%02d", round)
		p := fmt.Sprintf("/Footage/end %d.mov", round)
		d.must("", "POST", fmt.Sprintf("/v1/new?id=%s&p=%s&size=%d", id, q(p), len(text)), nil, nil)
		d.must("", "PUT", "/v1/new/"+id+"?holes=1&at=200000", text[200_000:], nil)
		give := round%2 == 1
		if !give {
			d.must("", "PUT", "/v1/new/"+id+"?at=0", text[:200_000], nil)
		}
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for k := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					from := 200_000 + (k*50_000+i*7919)%190_000
					var got []byte
					_, code := d.do("GET", "/v1/file?v=u"+id+"&p="+q(p), nil, &got, "Range", fmt.Sprintf("bytes=%d-%d", from, from+9999))
					if code == "" && !bytes.Equal(got, text[from:from+10_000]) {
						t.Errorf("round %d: wrong bytes at %d", round, from)
						return
					}
					if code != "" && !give {
						t.Errorf("round %d: reading at %d: %s", round, from, code)
						return
					}
				}
			}()
		}
		time.Sleep(3 * time.Millisecond)
		if give {
			d.must("", "DELETE", "/v1/new/"+id, nil, nil)
		} else {
			d.must("", "POST", fmt.Sprintf("/v1/new/%s/done?p=%s&size=%d&have=%d", id, q(p), len(text), len(text)), nil, nil)
		}
		time.Sleep(3 * time.Millisecond)
		close(stop)
		wg.Wait()
		if t.Failed() {
			return
		}
	}
}

// A first try to complete a file came to nothing, and since then the file was
// cut and made longer again. What was cut off must not come back.
func TestOldContentStaysAway(t *testing.T) {
	d := newDisk(t)
	old := strings.Repeat("o", 1000)
	if code := d.upload("oldoldoldoldoldoldol", "/cut.aep", old, ""); code != "" {
		t.Fatal(code)
	}
	id := "newnewnewnewnewnewne"
	d.must("", "POST", "/v1/new?id="+id+"&p=/cut.aep&size=1000&replace=1&base=*oldoldoldoldoldoldol", nil, nil)
	d.must("", "PUT", "/v1/new/"+id+"?holes=1&at=0", []byte("NEW"), nil)
	a := d.s.arrivals.get(id)
	a.io.Lock()
	err := d.s.arrivals.assemble(a, 1000, 1000, "uoldoldoldoldoldoldol")
	a.io.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	d.restart()
	d.must("", "POST", "/v1/new/"+id+"/done?p=/cut.aep&size=1000&have=3&keep=400&from=uoldoldoldoldoldoldol", nil, nil)
	d.same("cut.aep", "NEW"+strings.Repeat("o", 397)+strings.Repeat("\x00", 600))
}

// What somebody else added can be deleted or replaced by whoever has seen it,
// also while it is still arriving. Then its computer hears that it is over.
func TestOnlyWhatWasSeen(t *testing.T) {
	d := newDisk(t)
	mia := []string{wire.HeaderDevice, "mia-pc", wire.HeaderName, "Mia"}
	start := func(id, p, extra, want string, head ...string) {
		t.Helper()
		d.must(want, "POST", "/v1/new?id="+id+"&p="+q(p)+"&size=10"+extra, nil, nil, head...)
	}
	send := func(id, want string, head ...string) (u wire.Upload) {
		t.Helper()
		d.must(want, "PUT", "/v1/new/"+id+"?holes=1&at=0", []byte("0123456789"), &u, head...)
		return u
	}
	done := func(id, p, want string, head ...string) (l wire.Landed) {
		t.Helper()
		d.must(want, "POST", "/v1/new/"+id+"/done?size=10&have=10&p="+q(p), nil, &l, head...)
		return l
	}
	post := func(want, what string, head ...string) {
		t.Helper()
		d.must(want, "POST", "/v1/"+what, nil, nil, head...)
	}
	// Raj deletes what is arriving from Mia, but only the version he saw.
	start("miamiamiamiamiamiaa1", "/clip.mov", "", "", mia...)
	post(wire.Changed, "remove?p=/clip.mov")
	post(wire.Changed, "remove?p=/clip.mov&v=usomethingelse")
	post("", "remove?p=/clip.mov&v=*miamiamiamiamiamiaa1")
	send("miamiamiamiamiamiaa1", wire.Gone, mia...)
	d.must(wire.Gone, "GET", "/v1/new/miamiamiamiamiamiaa1", nil, nil, mia...)
	done("miamiamiamiamiamiaa1", "/clip.mov", wire.Gone, mia...)
	d.restart() // her computer may be switched off for days
	start("miamiamiamiamiamiaa1", "/clip.mov", "", wire.Gone, mia...)
	if got := d.names("/"); got != "Footage" {
		t.Fatalf("there is %s", got)
	}

	// He renames it and puts it into his bin and back. She hears where it is.
	start("miamiamiamiamiamiaa2", "/clip.mov", "", "", mia...)
	post("", "move?p=/clip.mov&to="+q("/Footage/good clip.mov"))
	if u := send("miamiamiamiamiamiaa2", "", mia...); u.Path != "/Footage/good clip.mov" || u.Away {
		t.Fatalf("it is at %+v", u.Place)
	}
	bin := q("/$RECYCLE.BIN/S-1/$R1.mov")
	post(wire.Newer, "move?v=uother&p="+q("/Footage/good clip.mov")+"&to="+bin)
	post("", "move?v=*miamiamiamiamiamiaa2&p="+q("/Footage/good clip.mov")+"&to="+bin)
	if u := send("miamiamiamiamiamiaa2", "", mia...); u.Path != "" || !u.Away {
		t.Fatalf("it is at %+v", u.Place)
	}
	var a wire.Arrived
	d.must("", "GET", "/v1/new/miamiamiamiamiamiaa2", nil, &a, mia...)
	if !a.Away || fmt.Sprint(a.Parts) != "[[0 10]]" {
		t.Fatalf("it is %+v", a)
	}
	post("", "move?p="+bin+"&to=/back.mov")
	if l := done("miamiamiamiamiamiaa2", "/clip.mov", "", mia...); l.Path != "/back.mov" || l.Name != "back.mov" {
		t.Fatalf("it landed as %+v", l)
	}
	d.same("back.mov", "0123456789")
	if l := done("miamiamiamiamiamiaa2", "/clip.mov", "", mia...); wire.UploadOf(l.Ver) != "miamiamiamiamiamiaa2" { // sending it twice changes nothing
		t.Fatalf("it is version %s", l.Ver)
	}
	post("", "move?p=/back.mov&to=/again.mov")                      // our answer got lost, and it was renamed
	post(wire.Changed, "remove?v=uwhatshesaw&p=/again.mov", mia...) // it is hers, but he put it there
	if l := done("miamiamiamiamiamiaa2", "/clip.mov", "", mia...); l.Path != "/again.mov" {
		t.Fatalf("it landed as %+v", l)
	}
	a = wire.Arrived{}
	if d.must("", "GET", "/v1/new/miamiamiamiamiamiaa2", nil, &a, mia...); a.Landed == nil || a.Path != "/again.mov" {
		t.Fatalf("it is %+v", a)
	}

	// Both change the same version. The first one gets the name.
	start("rajrajrajrajrajrajr1", "/again.mov", "&replace=1&base=*miamiamiamiamiamiaa2", "")
	start("miamiamiamiamiamiaa3", "/again.mov", "&replace=1&base=*miamiamiamiamiamiaa2", "", mia...)
	send("miamiamiamiamiamiaa3", "", mia...)
	done("miamiamiamiamiamiaa3", "/again.mov", "", mia...)
	send("rajrajrajrajrajrajr1", "")
	done("rajrajrajrajrajrajr1", "/again.mov", wire.Changed)
	d.must("", "DELETE", "/v1/new/rajrajrajrajrajrajr1", nil, nil)

	// His computer has lost a file in a power cut. What is complete stays.
	start("rajrajrajrajrajrajr8", "/lost.mov", "", "")
	send("rajrajrajrajrajrajr8", "")
	done("rajrajrajrajrajrajr8", "/lost.mov", "")
	d.must("", "DELETE", "/v1/new/rajrajrajrajrajrajr8?unfinished=1", nil, nil)
	d.same("lost.mov", "0123456789")
	start("rajrajrajrajrajrajr9", "/lost.mov", "&replace=1&base=*rajrajrajrajrajrajr8", "")
	send("rajrajrajrajrajrajr9", "")
	d.must("", "DELETE", "/v1/new/rajrajrajrajrajrajr9?unfinished=1", nil, nil)
	done("rajrajrajrajrajrajr9", "/lost.mov", wire.Gone)
	d.same("lost.mov", "0123456789")
	if e := d.stat("/lost.mov"); e.Arriving || e.Size != 10 {
		t.Fatalf("it is %+v", e)
	}

	// He changes a file of hers that is still arriving. His is the newer one.
	start("miamiamiamiamiamiaa4", "/cut.aep", "", "", mia...)
	start("rajrajrajrajrajrajr2", "/cut.aep", "&replace=1", wire.Changed)
	start("rajrajrajrajrajrajr2", "/cut.aep", "", wire.Exists)
	start("rajrajrajrajrajrajr2", "/cut.aep", "&replace=1&base=*miamiamiamiamiamiaa4", "")
	d.must("", "PUT", "/v1/new/rajrajrajrajrajrajr2?holes=1&at=0", []byte("RAJ"), nil)
	d.must(wire.NotReady, "POST", "/v1/new/rajrajrajrajrajrajr2/done?size=10&have=3&keep=10&from=umiamiamiamiamiamiaa4&p=/cut.aep", nil, nil)
	send("miamiamiamiamiamiaa4", "", mia...)
	done("miamiamiamiamiamiaa4", "/cut.aep", "", mia...)
	d.must("", "POST", "/v1/new/rajrajrajrajrajrajr2/done?size=10&have=3&keep=10&from=umiamiamiamiamiamiaa4&p=/cut.aep", nil, nil)
	d.same("cut.aep", "RAJ3456789")
	// If he wrote all of it, hers need not arrive any more.
	start("miamiamiamiamiamiaa5", "/new.aep", "", "", mia...)
	start("rajrajrajrajrajrajr3", "/new.aep", "&replace=1&base=*miamiamiamiamiamiaa5", "")
	send("rajrajrajrajrajrajr3", "")
	done("rajrajrajrajrajrajr3", "/new.aep", "")
	send("miamiamiamiamiamiaa5", wire.Gone, mia...)

	// A file that somebody's program is still writing stays where it is.
	start("miamiamiamiamiamiaa6", "/render.mov", "&size=-1", "", mia...)
	d.must("", "POST", "/v1/new?size=-1&id=miamiamiamiamiamiaa7&p="+q("/render 2.mov"), nil, nil, mia...)
	post(wire.Busy, "remove?v=*miamiamiamiamiamiaa7&p="+q("/render 2.mov"))
	post(wire.Busy, "move?to=/x.mov&p="+q("/render 2.mov"))
	post("", "move?to=/x.mov&p="+q("/render 2.mov"), mia...)

	// Somebody's change needs the version that is being deleted.
	if code := d.upload("rajrajrajrajrajrajr4", "/plan.txt", "0123456789", ""); code != "" {
		t.Fatal(code)
	}
	start("miamiamiamiamiamiaa8", "/plan.txt", "&replace=1&base=*rajrajrajrajrajrajr4", "", mia...)
	d.must("", "PUT", "/v1/new/miamiamiamiamiamiaa8?holes=1&at=0", []byte("MIA"), nil, mia...)
	post("", "remove?v=*rajrajrajrajrajrajr4&p=/plan.txt")
	d.must("", "POST", "/v1/new/miamiamiamiamiamiaa8/done?size=10&have=3&keep=10&from=urajrajrajrajrajrajr4&p=/plan.txt", nil, nil, mia...)
	d.same("plan.txt", "MIA3456789")
	// She has not seen what he put there now, so she cannot replace it.
	post(wire.Changed, "move?replace=1&p=/plan.txt&to=/new.aep", mia...)
	post(wire.Changed, "move?replace=1&over=uother&p=/plan.txt&to=/new.aep", mia...)
	post("", "move?replace=1&over=*rajrajrajrajrajrajr3&p=/plan.txt&to=/new.aep", mia...)
	d.same("new.aep", "MIA3456789")

	// She has a file on its way, and he moves it over another one and that one
	// away again. What she saves later must not replace what she has not seen.
	put := func(id, p, text, extra, want string, head ...string) {
		t.Helper()
		start(id, p, extra, want, head...)
		if want == "" {
			d.must("", "PUT", "/v1/new/"+id+"?holes=1&at=0", []byte(text), nil, head...)
			done(id, p, "", head...)
		}
	}
	put("miamiamiamiamiamiab1", "/d.txt", "mia's save", "", "", mia...)
	put("rajrajrajrajrajrajb1", "/e.txt", "older one!", "", "")
	post("", "move?replace=1&v=*miamiamiamiamiamiab1&over=*rajrajrajrajrajrajb1&p=/d.txt&to=/e.txt")
	put("miamiamiamiamiamiab2", "/e.txt", "", "&replace=1&base=*rajrajrajrajrajrajb1", wire.Changed, mia...)
	put("miamiamiamiamiamiab2", "/e.txt", "seen by me", "&replace=1&base=*miamiamiamiamiamiab1", "", mia...) // its own one, in any version
	d.same("e.txt", "seen by me")

	// He puts his own version into the bin while hers has just arrived.
	put("miamiamiamiamiamiab3", "/f.txt", "mia's save", "", "", mia...)
	start("rajrajrajrajrajrajb3", "/f.txt", "&replace=1&base=*miamiamiamiamiamiab3", "")
	put("miamiamiamiamiamiab4", "/f.txt", "her newer!", "&replace=1&base=*miamiamiamiamiamiab3", "", mia...)
	f1 := q("/$RECYCLE.BIN/S-1/$R2.txt")
	post("", "move?v=*miamiamiamiamiamiab3,*rajrajrajrajrajrajb3&p=/f.txt&to="+f1) // only his own one
	d.same("f.txt", "her newer!")
	if u := send("rajrajrajrajrajrajb3", ""); u.Path != "/$RECYCLE.BIN/S-1/$R2.txt" {
		t.Fatalf("it is at %+v", u.Place)
	}
	done("rajrajrajrajrajrajb3", "/f.txt", "")
	d.same("f.txt", "her newer!")
	post(wire.Newer, "move?v=*miamiamiamiamiamiab3&p=/f.txt&to="+q("/$RECYCLE.BIN/S-1/$R3.txt"))
	post(wire.Changed, "remove?v=*miamiamiamiamiamiab3&p=/f.txt")
	d.same("f.txt", "her newer!")
	post("", "move?v=*miamiamiamiamiamiab3&p=/f.txt&to=/g.txt") // another name loses nothing
	d.same("g.txt", "her newer!")

	// He deletes a file while she is replacing it. Hers comes to that place.
	start("miamiamiamiamiamiab5", "/g.txt", "&replace=1&base=*miamiamiamiamiamiab4", "", mia...)
	post("", "move?v=*miamiamiamiamiamiab4&p=/g.txt&to="+q("/$RECYCLE.BIN/S-1/$R4.txt"))
	if u := send("miamiamiamiamiamiab5", "", mia...); u.Path != "/g.txt" {
		t.Fatalf("it is at %+v", u.Place)
	}
	done("miamiamiamiamiamiab5", "/g.txt", "", mia...)
	d.same("g.txt", "0123456789")
}

// A part that comes again is only a new version if it is different.
func TestChangedWhileArriving(t *testing.T) {
	d := newDisk(t)
	id := "changechangechangech"
	text := []byte(strings.Repeat("0123456789", 20_000))
	put := func(at int, b []byte, want string) {
		t.Helper()
		var u wire.Upload
		d.must("", "PUT", fmt.Sprintf("/v1/new/%s?holes=1&at=%d", id, at), b, &u)
		if u.Ver != want {
			t.Fatalf("after writing at %d it is version %s, want %s", at, u.Ver, want)
		}
	}
	read := func(ver string) (string, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", d.web.URL+"/v1/file?p=/a.mov&v="+ver, nil)
		req.Header.Set("Authorization", "Bearer key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b), strings.Trim(resp.Header.Get("ETag"), `"`)
	}
	d.must("", "POST", fmt.Sprintf("/v1/new?id=%s&p=/a.mov&size=%d", id, len(text)), nil, nil)
	first := d.s.arrivals.get(id).ver()
	put(100_000, text[100_000:], first)
	put(150_000, text[150_000:], first) // in the side file
	put(0, text[:100_000], first)
	put(50_000, text[50_000:], first)
	d.s.arrivals.get(id).io.Lock()
	if err := d.s.arrivals.checkpoint(d.s.arrivals.get(id)); err != nil { // as after every 64 MB
		t.Fatal(err)
	}
	d.s.arrivals.get(id).io.Unlock()
	put(0, text, first)
	copy(text, "HEAD")
	var u wire.Upload
	d.must("", "PUT", "/v1/new/"+id+"?at=0", text[:10], &u)
	if u.Ver == first {
		t.Fatal("other content under the same name")
	}
	if got, now := read(first); got != string(text) || now != u.Ver {
		t.Fatalf("asked for the older one it gives %.10q as %s, want %s", got, now, u.Ver)
	}
	d.restart() // it may have lost something after a power cut
	var a wire.Arrived
	d.must("", "GET", "/v1/new/"+id, nil, &a)
	if fmt.Sprint(a.Parts) != "[[0 200000]]" {
		t.Fatalf("after the restart it has %v", a.Parts)
	}
	if got, now := read(u.Ver); got != string(text) || now == u.Ver {
		t.Fatalf("after the restart it gives %.10q as %s", got, now)
	}
	var l wire.Landed
	d.must("", "POST", fmt.Sprintf("/v1/new/%s/done?p=/a.mov&size=%d&have=%d", id, len(text), len(text)), nil, &l)
	if got, now := read(u.Ver); got != string(text) || now != l.Ver || wire.UploadOf(now) != id {
		t.Fatalf("in the end it gives %.10q as %s, want %s", got, now, l.Ver)
	}
	// The version is kept when another one takes its place, under any of its names.
	if code := d.upload("aaaaaaaaaaaaaaaaaaaa", "/a.mov", "other", "&replace=1&base="+l.Ver); code != "" {
		t.Fatal(code)
	}
	if got, _ := read(first); got != string(text) {
		t.Fatalf("the older version reads %.10q", got)
	}
}

// Raj changes a few bytes of a file on a train. Meanwhile Mia deletes it.
func TestDeletedUnderAChange(t *testing.T) {
	d := newDisk(t)
	if code := d.upload("aaaaaaaaaaaaaaaaaaaa", "/plan.txt", "0123456789", ""); code != "" {
		t.Fatal(code)
	}
	d.must("", "POST", "/v1/remove?v=*aaaaaaaaaaaaaaaaaaaa&p=/plan.txt", nil, nil)
	d.must(wire.NotFound, "GET", "/v1/stat?p=/plan.txt", nil, nil)
	d.s.purgeNow()
	d.restart()
	d.must("", "POST", "/v1/new?id=bbbbbbbbbbbbbbbbbbbb&p=/plan.txt&size=10&replace=1&base=*aaaaaaaaaaaaaaaaaaaa", nil, nil)
	d.must("", "PUT", "/v1/new/bbbbbbbbbbbbbbbbbbbb?holes=1&at=2", []byte("RAJ"), nil)
	d.must("", "POST", "/v1/new/bbbbbbbbbbbbbbbbbbbb/done?size=10&have=3&keep=10&from=uaaaaaaaaaaaaaaaaaaaa&p=/plan.txt", nil, nil)
	d.same("plan.txt", "01RAJ56789")

	// What is kept for too long goes.
	old := filepath.Join(d.dir, olderDir, time.Now().Add(-keepOlder-48*time.Hour).UTC().Format(time.DateOnly))
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(old, "ucccccccccccccccccccc"), []byte("very old"), 0o644)
	d.s.purgeNow()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("it is still there: %v", err)
	}
}

// When the older versions take too much room, what our app can make again goes first, and
// not the work of a colleague from the day before.
func TestOlderGoes(t *testing.T) {
	was := mostOlder
	t.Cleanup(func() { mostOlder = was })
	mostOlder = 5
	d := newDisk(t)
	d.mkdir("/W")
	d.mkdir("/W/Proxy")
	older := func(day string) string { return filepath.Join(d.dir, olderDir, day) }
	kept := func() string {
		var all []string
		for _, day := range d.s.olderDays() {
			names, _ := os.ReadDir(older(day))
			for _, x := range names {
				b, _ := os.ReadFile(filepath.Join(older(day), x.Name()))
				if strings.Contains(string(b), "udta") {
					b = []byte("ours")
				}
				all = append(all, string(b))
			}
		}
		slices.Sort(all)
		return strings.Join(all, ",")
	}
	d.add("/W/cut.prproj", "Mia's work")
	d.replace("/W/cut.prproj", "Mia's")
	now := time.Now()
	if err := os.Rename(older(now.UTC().Format(time.DateOnly)), older(now.Add(-24*time.Hour).UTC().Format(time.DateOnly))); err != nil {
		t.Fatal(err)
	}
	var last string
	for i := range 3 {
		d.add("/W/Proxy/A.mov", small(films.ID{Size: int64(i), MTime: then}, ""))
		last = d.stat("/W/Proxy/A.mov").Ver
		d.remove("/W/Proxy/A.mov")
	}
	d.add("/W/Proxy/B.mov", "their own")
	d.remove("/W/Proxy/B.mov")
	if d.s.purgeNow(); kept() != "Mia's work,ours,ours,ours,their own" {
		t.Errorf("there is room for all of them, but kept are %s", kept())
	}
	d.must("", "GET", "/v1/file?p=/W/Proxy/A.mov&v="+last, nil, nil) // whoever has it open can go on
	mostOlder = 2
	if d.s.purgeNow(); kept() != "Mia's work,their own" {
		t.Errorf("there is room for two, and kept are %s", kept())
	}
	d.add("/W/Proxy/A.mov", small(films.ID{Size: 9, MTime: then}, ""))
	d.remove("/W/Proxy/A.mov")
	at := older(now.UTC().Format(time.DateOnly)) + aside
	if err := os.Rename(at, older(now.Add(-keepOlder-48*time.Hour).UTC().Format(time.DateOnly))+aside); err != nil {
		t.Fatal(err)
	}
	mostOlder = 5
	if d.s.purgeNow(); kept() != "Mia's work,their own" {
		t.Errorf("a month later there are still %s", kept())
	}
}

// The owner works on the disk without us. Whoever has the folder open hears of
// it, and nobody hears twice of what came through us.
func TestOwnerChangesTheDisk(t *testing.T) {
	d := newDisk(t)
	d.write("Footage/a.mov", "a")
	hear := func(since uint64) wire.Changes {
		t.Helper()
		var c wire.Changes
		d.must("", "GET", fmt.Sprintf("/v1/changes?epoch=%s&since=%d", d.s.epoch, since), nil, &c)
		return c
	}
	d.names("/Footage")
	now := d.s.feed.now()
	d.s.lookAround()
	if n := d.s.feed.now(); n != now {
		t.Fatalf("told %d changes although nothing happened", n-now)
	}
	time.Sleep(20 * time.Millisecond)
	d.write("Footage/b.mov", "b")
	d.s.lookAround()
	if c := hear(now); len(c.Dirs) != 1 || c.Dirs[0] != "/Footage" {
		t.Fatalf("the others hear %+v", c)
	}
	if got := d.names("/Footage"); got != "Day 1|a.mov|b.mov|notes.txt" {
		t.Fatalf("they see %q", got)
	}
	d.upload("ownerownerownerowner", "/Footage/c.mov", "c", "")
	time.Sleep(20 * time.Millisecond)
	now = d.s.feed.now()
	d.s.lookAround()
	if n := d.s.feed.now(); n != now {
		t.Fatal("told twice of a change that came through us")
	}
	if err := os.RemoveAll(filepath.Join(d.dir, "Footage")); err != nil {
		t.Fatal(err)
	}
	d.s.lookAround()
	if c := hear(now); len(c.Dirs) != 1 {
		t.Fatalf("the folder has gone, and the others hear %+v", c)
	}
	d.s.lookAround()
	if n := d.s.feed.now(); n != now+1 {
		t.Fatal("told twice that the folder has gone")
	}
}
