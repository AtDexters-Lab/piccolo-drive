package share

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AtDexters-Lab/piccolo-drive/core/direct"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// open asks as a browser does: with an address and nothing else.
func (d *disk) open(method, path string, body []byte, head ...string) (*http.Response, string) {
	d.t.Helper()
	req, err := http.NewRequest(method, d.web.URL+path, bytes.NewReader(body))
	if err != nil {
		d.t.Fatal(err)
	}
	for i := 0; i+1 < len(head); i += 2 {
		req.Header.Set(head[i], head[i+1])
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		d.t.Fatal(err)
	}
	return resp, string(b)
}

// page is what the page knows from the beginning.
func (d *disk) page(at string) (o opening) {
	d.t.Helper()
	resp, b := d.open("GET", at, nil)
	_, data, _ := strings.Cut(b, `<script type="application/json"`)
	_, data, _ = strings.Cut(data, ">")
	data, _, _ = strings.Cut(data, "</script>")
	if err := json.Unmarshal([]byte(data), &o); err != nil || resp.StatusCode != 200 {
		d.t.Fatalf("%d %v in %.300q", resp.StatusCode, err, b)
	}
	return o
}

func TestPage(t *testing.T) {
	d := newDisk(t)
	os.RemoveAll(filepath.Join(d.dir, "System Volume Information"))
	resp, b := d.open("GET", "/d/key", nil)
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") || !strings.Contains(b, "Test disk") {
		t.Fatalf("%d %v %.200s", resp.StatusCode, resp.Header, b)
	}
	if x := resp.Header.Get("Content-Security-Policy"); !strings.HasPrefix(x, "default-src 'none'; script-src 'self';") || strings.Contains(x, "unsafe") {
		t.Errorf("programs from elsewhere could run: %s", x)
	}
	if resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("Set-Cookie") != "" || !strings.Contains(resp.Header.Get("X-Robots-Tag"), "noindex") {
		t.Errorf("%v", resp.Header)
	}
	// It begins in the only folder there is, and knows what is one step further.
	o := d.page("/d/key")
	if o.Disk != "Test disk" || o.Start != "/Footage" || len(o.Dirs) != 3 || o.Dirs[2].Path != "/Footage/Day 1" || o.Dirs[2].Entries[0].Name != "A001.mov" {
		t.Errorf("%+v", o)
	}
	if len(o.Lookup) != 0 {
		t.Error("somebody at home needs no straight way")
	}
	if o.App != "" {
		t.Error("nobody has said where our app can be had")
	}
	d.s.App = "https://example.com/app.exe"
	if o := d.page("/d/key"); o.App != d.s.App {
		t.Errorf("our app is at %q", o.App)
	}
	d.write("notes.txt", "x")
	if o := d.page("/d/key"); o.Start != "/" {
		t.Errorf("it begins in %s", o.Start)
	}
	// Whoever does not have the right key learns nothing, not even which disk it is.
	for _, p := range []string{"/", "/d/other", "/d/other/v1/dir?p=/", "/d/other/sw.js", "/d/other/f/notes.txt", "/d/", "/favicon.ico", "/a/x/sorry.html", "/a/x/page.html", "/d/key%2f..%2fother"} {
		resp, b := d.open("GET", p, nil)
		if resp.StatusCode != 404 || strings.Contains(b, "Test disk") || strings.Contains(b, "notes") || strings.Contains(b, "/d/key") {
			t.Errorf("%s: %d %.200s", p, resp.StatusCode, b)
		}
	}
	for _, p := range []string{"/page", "/sw.js", "/f/notes.txt", "/look/f12345678/t.jpg", "/card.jpg", "/v1/dir?p=/", "/v1/find?q=notes"} {
		if resp, b := d.open("GET", p, nil); resp.StatusCode != 401 || strings.Contains(b, "Test disk") {
			t.Errorf("%s without the key: %d %.100s", p, resp.StatusCode, b)
		}
	}
	// The same key opens what is below it.
	if resp, b := d.open("GET", "/d/key/v1/dir?p=/", nil); resp.StatusCode != 200 || !strings.Contains(b, "notes.txt") {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
	// Its parts are kept for good, in this version only.
	_, at := assets()
	for file, kind := range map[string]string{"page.js": "text/javascript", "direct.js": "text/javascript", "pieces.js": "text/javascript", "load.js": "text/javascript", "page.css": "text/css", "icon.svg": "image/svg+xml", "outfit.woff2": "font/woff2"} {
		resp, _ := d.open("GET", at+"/"+file, nil, "Accept-Encoding", "gzip")
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), kind) || !strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
			t.Errorf("%s: %d %v", file, resp.StatusCode, resp.Header)
		}
	}
	if resp, _ := d.open("GET", "/a/older/page.js", nil); resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("a page from before an update gets %d %v", resp.StatusCode, resp.Header)
	}
	// The browser lets the worker help this link and no other.
	resp, b = d.open("GET", "/d/key/sw.js", nil)
	if resp.StatusCode != 200 || resp.Header.Get("Service-Worker-Allowed") != "/d/key" || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/javascript") || !strings.Contains(b, "fetch") {
		t.Errorf("%d %v", resp.StatusCode, resp.Header)
	}
}

// Somebody new sees one file first, and the preview of the link speaks of it.
func TestFirst(t *testing.T) {
	d := newDisk(t)
	if o := d.page("/d/key"); o.First != "" {
		t.Errorf("nobody has chosen %q", o.First)
	}
	d.write("Footage/Hello & welcome.mp4", "x")
	d.s.First = "Footage/Hello & welcome.mp4"
	_, b := d.open("GET", "/d/key", nil)
	if o := d.page("/d/key"); o.First != "/"+d.s.First || !strings.Contains(b, `og:title" content="Hello &amp; welcome"`) {
		t.Errorf("%q, %.900s", o.First, b)
	}
	d.s.First = "Footage/gone.mp4"
	_, b = d.open("GET", "/d/key", nil)
	if o := d.page("/d/key"); o.First != "" || !strings.Contains(b, `og:title" content="Test disk"`) {
		t.Errorf("it is not there: %q, %.900s", o.First, b)
	}
}

func TestShown(t *testing.T) {
	d := newDisk(t)
	d.write("a page.html", "<script>alert(1)</script>")
	d.write("a picture.svg", "<svg onload='alert(1)'/>")
	d.write("photo.JPG", "\xff\xd8\xff photo")
	d.write("a#b?c 100%.txt", "a strange name")
	at := "/d/key/f/"
	for p, want := range map[string][3]string{
		"Footage/Day%201/A001.mov":        {"video/mp4", "", "the owner's film"},
		"Footage/notes.txt":               {"text/plain; charset=utf-8", "", "the owner's notes"},
		"Footage/notes.txt?save=1":        {"application/octet-stream", "attachment", "the owner's notes"},
		"photo.JPG":                       {"image/jpeg", "", "\xff\xd8\xff photo"},
		"a%20page.html":                   {"application/octet-stream", "attachment", "<script>alert(1)</script>"},
		"a%20picture.svg":                 {"application/octet-stream", "attachment", "<svg onload='alert(1)'/>"},
		"a%23b%3Fc%20100%25.txt":          {"text/plain; charset=utf-8", "", "a strange name"},
		"Footage/Day%201/A001.mov?save=1": {"application/octet-stream", "attachment", "the owner's film"},
	} {
		resp, b := d.open("GET", at+p, nil)
		h := resp.Header
		if resp.StatusCode != 200 || b != want[2] || h.Get("Content-Type") != want[0] || h.Get("Content-Disposition") != want[1] || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %d %q %v", p, resp.StatusCode, b, h)
		}
	}
	if resp, b := d.open("GET", at+"Footage/notes.txt", nil, "Range", "bytes=4-8"); resp.StatusCode != 206 || b != "owner" || resp.Header.Get("Content-Range") != "bytes 4-8/17" {
		t.Errorf("%d %q %v", resp.StatusCode, b, resp.Header)
	}
	for _, p := range []string{"nothing.txt", "Footage", ".piccolo/keys.json", ".piccolo%2Fdisk-id", "..%2F..%2Fetc%2Fpasswd", "Footage/%2e%2e/%2e%2e/etc/passwd"} {
		if resp, b := d.open("GET", at+p, nil); resp.StatusCode < 300 || strings.Contains(b, "root:") {
			t.Errorf("%s: %d %.80q", p, resp.StatusCode, b)
		}
	}
	// One version never changes, so the browser may keep it.
	var l []wire.Listing
	d.must("", "GET", "/v1/dir?p=/Footage", nil, &l)
	for _, e := range l[0].Entries {
		if e.Dir {
			continue
		}
		if resp, _ := d.open("GET", at+"Footage/"+e.Name+"?v="+e.Ver, nil); resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Cache-Control"), "max-age") {
			t.Errorf("%d %v", resp.StatusCode, resp.Header)
		}
	}
	d.write("Footage/notes.txt", "newer notes of the owner")
	for _, e := range l[0].Entries {
		if e.Dir {
			continue
		}
		if resp, b := d.open("GET", at+"Footage/"+e.Name+"?v="+e.Ver, nil); resp.StatusCode < 300 {
			t.Errorf("an older version is the newer one: %d %q", resp.StatusCode, b)
		}
	}
}

func TestLooks(t *testing.T) {
	d := newDisk(t)
	var l []sight
	d.must("", "GET", "/v1/dir?looks=1&p="+q("/Footage/Day 1"), nil, &l)
	ver := l[0].Entries[0].Ver
	if l[0].Entries[0].Look != nil {
		t.Fatalf("%s", l[0].Entries[0].Look)
	}
	d.write(".piccolo/looks/"+ver+"/look.json", `{"kind":"video","has":["t","v"],"len":3.5}`)
	d.write(".piccolo/looks/"+ver+"/t.jpg", "\xff\xd8\xff small")
	d.write(".piccolo/looks/"+ver+"/v.mp4", "a small copy of the film")
	d.must("", "GET", "/v1/dir?looks=1&p="+q("/Footage/Day 1"), nil, &l)
	if x := l[0].Entries[0]; !strings.Contains(string(x.Look), `"len":3.5`) {
		t.Fatalf("%+v", x)
	}
	at := "/d/key/look/" + ver + "/"
	if resp, b := d.open("GET", at+"t.jpg", nil); resp.StatusCode != 200 || b != "\xff\xd8\xff small" || resp.Header.Get("Content-Type") != "image/jpeg" || resp.Header.Get("Content-Disposition") != "" {
		t.Errorf("%d %q %v", resp.StatusCode, b, resp.Header)
	}
	if resp, b := d.open("GET", at+"v.mp4", nil, "Range", "bytes=2-6"); resp.StatusCode != 206 || b != "small" || resp.Header.Get("Content-Type") != "video/mp4" {
		t.Errorf("%d %q %v", resp.StatusCode, b, resp.Header)
	}
	if resp, _ := d.open("GET", at+"v.mp4?save="+q("A001 (small copy).mp4"), nil); resp.Header.Get("Content-Disposition") != `attachment; filename="A001 (small copy).mp4"` {
		t.Errorf("%v", resp.Header)
	}
	if resp, _ := d.open("GET", at+"v.mp4?save="+q("../प्रिया\r\nX: y\".mp4"), nil); !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment; filename*=utf-8''%E0%A4%AA") || resp.Header.Get("X") != "" {
		t.Errorf("%v", resp.Header)
	}
	for _, p := range []string{at + "look.json", at + "s.jpg", at + "..%2F..%2Fkeys.json", "/d/key/look/..%2F..%2Fdisk-id/t.jpg", "/d/key/look/none12345/t.jpg"} {
		if resp, b := d.open("GET", p, nil); resp.StatusCode < 300 || strings.HasPrefix(resp.Header.Get("Location"), "/d/key") {
			t.Errorf("%s: %d %.80q", p, resp.StatusCode, b)
		}
	}

	// Whoever adds a film sends its picture first, and the others see that.
	d.must("", "POST", "/v1/new?id=cccccccccccccccccccc&p="+q("/new.mov")+"&size=3000000", nil, nil)
	pic := []byte("\xff\xd8\xff a picture")
	put := "/v1/new/cccccccccccccccccccc/look/t.jpg?kind=video&w=1920&h=1080&ms=61500"
	d.must(wire.NotYours, "PUT", put, pic, nil, wire.HeaderDevice, "mia-pc")
	d.must(wire.Bad, "PUT", put, []byte("<html>"), nil)
	d.must(wire.Bad, "PUT", put, append(pic, make([]byte, 300<<10)...), nil)
	d.must(wire.Bad, "PUT", strings.Replace(put, "t.jpg", "v.mp4", 1), pic, nil)
	d.must("", "PUT", put, pic, nil)
	d.must("", "PUT", strings.Replace(put, "t.jpg", "s.jpg", 1)+"&cols=4&rows=2&n=8", pic, nil)
	d.must("", "PUT", "/v1/new/cccccccccccccccccccc?at=0", make([]byte, 1500000), nil)
	d.must("", "GET", "/v1/dir?looks=1&p=/", nil, &l)
	var x seen
	for _, e := range l[0].Entries {
		if e.Name == "new.mov" {
			x = e
		}
	}
	var f lookFacts
	json.Unmarshal(x.Look, &f)
	if f.Kind != "video" || f.Len != 61.5 || f.W != 1920 || strings.Join(f.Has, "") != "ts" || f.Strip == nil || f.Strip.N != 8 || !x.Arriving || x.Part != .5 {
		t.Fatalf("%+v %+v", x, f)
	}
	if resp, b := d.open("GET", "/d/key/look/ucccccccccccccccccccc/t.jpg", nil); resp.StatusCode != 200 || b != string(pic) {
		t.Errorf("%d %q", resp.StatusCode, b)
	}
	d.must("", "DELETE", "/v1/new/cccccccccccccccccccc", nil, nil)
	d.s.sweepLooks()
	if resp, _ := d.open("GET", "/d/key/look/ucccccccccccccccccccc/t.jpg", nil); resp.StatusCode != 404 {
		t.Error("the picture of a film that never came is still there")
	}
	if resp, _ := d.open("GET", at+"t.jpg", nil); resp.StatusCode != 200 {
		t.Error("a prepared picture is gone")
	}
}

func TestFind(t *testing.T) {
	d := newDisk(t)
	d.write("Drawings/cut A001.psd", "x")
	var l []sight
	d.must("", "GET", "/v1/find?q=a001", nil, &l)
	if len(l) != 2 || l[0].Path != "/Drawings" || l[1].Path != "/Footage/Day 1" || l[1].Entries[0].Name != "A001.mov" {
		t.Errorf("%+v", l)
	}
	d.must("", "GET", "/v1/find?q=day", nil, &l)
	if len(l) != 1 || !l[0].Entries[0].Dir {
		t.Errorf("%+v", l)
	}
	d.must("", "GET", "/v1/find?q=secret", nil, &l)
	if len(l) != 0 {
		t.Errorf("%+v", l)
	}
	d.must(wire.Bad, "GET", "/v1/find?q=%20", nil, nil)
}

func TestCrowd(t *testing.T) {
	d := newDisk(t)
	var h wire.Hello
	d.must("", "GET", "/v1/hello", nil, &h)
	ask := func(name, device, more string) (c wire.Changes) {
		t.Helper()
		d.must("", "GET", "/v1/changes?epoch="+h.Epoch+"&since=0"+more, nil, &c, wire.HeaderName, name, wire.HeaderDevice, device)
		return c
	}
	if c := ask("Raj", "raj-pc", "&crowd=0"); len(c.People) != 0 {
		t.Errorf("%+v", c)
	}
	c := ask("Mia%20K", "mia-phone", "&crowd=0")
	if len(c.People) != 1 || c.People[0] != "Raj" {
		t.Errorf("%+v", c)
	}
	if c = ask("Raj", "raj-pc", "&crowd=1"); len(c.People) != 1 || c.People[0] != "Mia K" {
		t.Errorf("%+v", c)
	}
	// Our app does not ask, and gets the answer it knows.
	d.must("", "POST", "/v1/mkdir?p=/New", nil, nil)
	if c = ask("Raj", "raj-pc", ""); c.People != nil || c.Crowd != 0 {
		t.Errorf("%+v", c)
	}
}

type byRelay struct{ net.Listener }

func (byRelay) Addr() net.Addr { return &net.UnixAddr{Net: "unix"} }

func TestStraight(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	d := newDisk(t)
	offer := "/d/key/v1/direct/aaaaaaaaaaaaaaaaaaaaaaaa"
	who := []string{wire.HeaderDevice, "mia-phone"}
	if resp, _ := d.open("PUT", offer, []byte("v=0"), who...); resp.StatusCode != 404 {
		t.Errorf("without the direct line: %d", resp.StatusCode)
	}
	h, err := direct.New(d.s.Straight(), func() []string { return []string{"127.0.0.1:9"} })
	if err != nil {
		t.Fatal(err)
	}
	d.s.Direct = h
	for path, body := range map[string]string{offer: "v=0", "/d/key/v1/direct/short": "v=0", offer + "b": strings.Repeat("a=candidate\r\n", 6000)} {
		if resp, b := d.open("PUT", path, []byte(body), who...); resp.StatusCode != 400 {
			t.Errorf("%s: %d %s", path, resp.StatusCode, b)
		}
	}
	if resp, _ := d.open("PUT", offer, []byte("v=0")); resp.StatusCode != 400 {
		t.Errorf("nobody asks: %d", resp.StatusCode)
	}
	if resp, _ := d.open("PUT", "/d/other/v1/direct/aaaaaaaaaaaaaaaaaaaaaaaa", []byte("v=0"), who...); resp.StatusCode != 404 {
		t.Errorf("without the key: %d", resp.StatusCode)
	}
	// Only somebody the relay brings is told how to find a straight way.
	if o := d.page("/d/key"); len(o.Lookup) != 0 {
		t.Errorf("%v", o.Lookup)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { d.s.Serve(ctx, byRelay{l}, nil); close(done) }()
	d.web.URL = "http://" + l.Addr().String()
	if o := d.page("/d/key"); len(o.Lookup) != 1 || o.Lookup[0] != "127.0.0.1:9" {
		t.Errorf("%v", o.Lookup)
	}
	// Those who have come straight have shown the key before.
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/f/Footage/notes.txt", nil)
	r.Header.Set("Authorization", "Bearer something else")
	if d.s.Straight().ServeHTTP(w, r); w.Code != 200 || w.Body.String() != "the owner's notes" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	stop()
	<-done
}
