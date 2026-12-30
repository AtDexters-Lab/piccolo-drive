package share

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// everything is all that is on the disk, with our own notes.
func (d *disk) everything() string {
	var b strings.Builder
	filepath.WalkDir(d.dir, func(p string, e fs.DirEntry, err error) error {
		if fi, err := os.Stat(p); err == nil {
			fmt.Fprintf(&b, "%s %d %v\n", p, fi.Size(), fi.ModTime())
		}
		return err
	})
	return b.String()
}

// With such a link nothing can be changed, and it does not say who else is here.
func TestReadOnly(t *testing.T) {
	d := newDisk(t)
	mia := []string{wire.HeaderName, "Mia", wire.HeaderDevice, "mia-pc"}
	ver := d.upload("mia0000000000001", "/Footage/hers.mov", "a film of hers", "")
	d.must("", "POST", "/v1/mkdir?p=/Footage/Hers", nil, nil, mia...)
	d.must("", "POST", "/v1/new?id=mia0000000000002&p=/Footage/half.mov&size=100", nil, nil, mia...)
	d.s.ReadOnly = true
	was := d.everything()
	for _, x := range []string{
		"POST /v1/mkdir?p=/New", "POST /v1/mkdir?p=/$RECYCLE.BIN",
		"POST /v1/move?from=/Footage/hers.mov&to=/x.mov", "POST /v1/move?from=/Footage/Hers&to=/x",
		"POST /v1/remove?p=/Footage/hers.mov&v=" + ver, "POST /v1/remove?p=/Footage/hers.mov&newer=1&v=" + ver, "POST /v1/remove?p=/Footage/Hers&dir=1",
		"POST /v1/time?p=/Footage/hers.mov&mtime=1000&v=" + ver,
		"POST /v1/new?id=mia0000000000003&p=/new.mov&size=3", "PUT /v1/new/mia0000000000002?at=0&n=1&size=100", "POST /v1/new/mia0000000000002/done?size=100&n=1",
		"DELETE /v1/new/mia0000000000002", "PUT /v1/new/mia0000000000001/look/t.jpg", "GET /v1/new/mia0000000000001",
		"POST /v1/film?room=100000000", "POST /v1/film?none=5-5&why=clear",
	} {
		method, at, _ := strings.Cut(x, " ")
		var b []byte
		if method == "PUT" {
			b = []byte("abc")
		}
		if code, why := d.do(method, at, b, nil, mia...); code != http.StatusForbidden || why != wire.NotYours {
			t.Errorf("%s: %d %s", x, code, why)
		}
	}
	if is := d.everything(); is != was {
		t.Errorf("something has changed:\n%s\n%s", was, is)
	}
	var h wire.Hello
	d.must("", "GET", "/v1/hello", nil, &h, mia...)
	if !h.ReadOnly || h.Pairs || h.Free != 0 || h.Size == 0 {
		t.Errorf("%+v", h)
	}
	for _, name := range []string{"Mia", "Raj"} {
		var c wire.Changes
		d.must("", "GET", "/v1/changes?since=0&crowd=0&epoch=other", nil, &c, wire.HeaderName, name, wire.HeaderDevice, name)
		if c.People != nil || c.Crowd != 0 || c.Free != 0 {
			t.Errorf("%+v", c)
		}
	}
	_, page := d.open("GET", "/d/key", nil)
	var list, stat, half []byte
	d.must("", "GET", "/v1/dir?p=/Footage&looks=1", nil, &list)
	d.must("", "GET", "/v1/stat?p=/Footage/hers.mov", nil, &stat)
	d.must("", "GET", "/v1/stat?p=/Footage/half.mov", nil, &half)
	_, page, _ = strings.Cut(page, `<script type="application/json"`)
	for i, b := range []string{page, string(list), string(stat), string(half)} {
		if strings.Contains(b, "Mia") || strings.Contains(b, `"w":true`) || !strings.Contains(b, ".mov") {
			t.Errorf("%d: %s", i, b)
		}
	}
	if o := d.page("/d/key"); !o.ReadOnly || o.Whole != 0 {
		t.Errorf("%+v", o)
	}
	// Everything can be opened and downloaded.
	if resp, b := d.open("GET", "/d/key/f/Footage/hers.mov?save=1&v="+ver, nil); resp.StatusCode != 200 || b != "a film of hers" {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
	want, _ := d.open("GET", "/d/key/nothing", nil)
	if resp, b := d.open("GET", "/d/key/open", nil); resp.StatusCode != want.StatusCode || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("nobody has made it public, and a website hears %d %.80s", resp.StatusCode, b)
	}
}

func (d *disk) public() *Public {
	p := NewPublic()
	d.s.ReadOnly, d.s.Public = true, p
	return p
}

// lets says whether somebody new gets in, and what a website hears.
func (d *disk) lets() string {
	d.t.Helper()
	resp, b := d.open("GET", "/d/key/open", nil)
	var o struct {
		Open bool
		Why  string
	}
	if err := json.Unmarshal([]byte(b), &o); err != nil || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		d.t.Fatalf("%v %v %s", err, resp.Header, b)
	}
	resp, b = d.open("GET", "/d/key", nil)
	if in := resp.StatusCode == 200 && strings.Contains(b, "Test disk"); in != o.Open || o.Open != (o.Why == "") || !in && (resp.StatusCode != 503 || !strings.Contains(b, "Please try again") || strings.Contains(b, "{{")) {
		d.t.Fatalf("%+v, and the page is %d %.300s", o, resp.StatusCode, b)
	}
	return o.Why
}

// The owner tries the link before others see it.
func TestPublicClosed(t *testing.T) {
	d := newDisk(t)
	d.public()
	file := filepath.Join(d.dir, own, "closed")
	d.write(own+"/closed", "")
	_, b := d.open("GET", "/d/key/open", nil)
	resp, page := d.open("GET", "/d/key", nil)
	if strings.TrimSpace(b) != `{"open":false,"why":"closed"}` || resp.StatusCode != 200 || !strings.Contains(page, "Test disk") {
		t.Errorf("a website hears %s, and the page is %d %.200s", b, resp.StatusCode, page)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if why := d.lets(); why != "" {
		t.Errorf("it is open again, and it is %s", why)
	}
}

func TestPublicFull(t *testing.T) {
	d := newDisk(t)
	p := d.public()
	d.write("film.mov", strings.Repeat("x", 2<<20))
	d.write("photo.jpg", strings.Repeat("x", 1000))
	p.speed = 1e9
	get := func(file string, i int) {
		t.Helper()
		if resp, b := d.open("GET", "/d/key/f/"+file, nil, wire.HeaderDevice, fmt.Sprint("visitor ", i)); resp.StatusCode != 200 || len(b) < 1000 {
			t.Errorf("%d %d", resp.StatusCode, len(b))
		}
	}
	for i := range p.most {
		if why := d.lets(); why != "" {
			t.Fatalf("%d are here, and it is %s", i, why)
		}
		get("film.mov", i)
		get("photo.jpg", 100+i) // that is no load
	}
	if why := d.lets(); why != whyFull {
		t.Errorf("%q", why)
	}
	get("film.mov", 0) // whoever is inside goes on
	later := func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, v := range p.all {
			v.last = v.last.Add(-still)
		}
	}
	later()
	if why := d.lets(); why != "" {
		t.Errorf("they have all gone, and it is %s", why)
	}
	// Our app waits for news all day.
	for range 3 {
		for i := range p.most {
			get("photo.jpg", i)
		}
		if why := d.lets(); why != "" {
			t.Errorf("nobody does anything, and it is %s", why)
		}
		later()
	}
	d.lets()
	if n := len(p.all); n > 2 {
		t.Errorf("%d are remembered", n)
	}
}

func TestPublicBehind(t *testing.T) {
	d := newDisk(t)
	p := d.public()
	p.every, p.rest = 40*time.Millisecond, 200*time.Millisecond
	file := filepath.Join(t.TempDir(), "cpu.stat")
	var used int64
	uses := func(us int64) {
		used += us
		os.WriteFile(file+".new", fmt.Appendf(nil, "usage_usec %d\nuser_usec 5\n", used), 0o644)
		os.Rename(file+".new", file)
	}
	if p.Behind(t.Context(), file) == nil {
		t.Error("there is no such file")
	}
	uses(3e9) // an int on the TV box cannot hold that
	if err := p.Behind(t.Context(), file); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if why := d.lets(); why != "" {
		t.Errorf("nobody works there yet, and it is %s", why)
	}
	uses(500) // as it does by itself now and then
	time.Sleep(100 * time.Millisecond)
	if why := d.lets(); why != "" {
		t.Errorf("that is no work, and it is %s", why)
	}
	uses(20_000) // as when it signs something for our server
	time.Sleep(100 * time.Millisecond)
	if why := d.lets(); why != "" {
		t.Errorf("nobody works there, and it is %s", why)
	}
	for end := time.Now().Add(3 * time.Second); d.lets() != whyBusy; time.Sleep(45 * time.Millisecond) {
		if uses(20_000); time.Now().After(end) {
			t.Fatal("it is at work all the time, and people still come in")
		}
	}
	d.write("film.mov", strings.Repeat("x", 200_000))
	p.slow = 1e6
	t0 := time.Now()
	uses(20_000)
	if resp, b := d.open("GET", "/d/key/f/film.mov", nil); resp.StatusCode != 200 || len(b) != 200_000 || time.Since(t0) < 120*time.Millisecond {
		t.Errorf("%d %d after %v", resp.StatusCode, len(b), time.Since(t0))
	}
	time.Sleep(300 * time.Millisecond)
	if why := d.lets(); why != "" {
		t.Errorf("they are done, and it is %s", why)
	}
	os.Remove(file) // the program was stopped
	time.Sleep(100 * time.Millisecond)
	if why := d.lets(); why != "" {
		t.Errorf("%s", why)
	}
}

// Everybody gets the same share, and all together no more than there is.
func TestPublicShares(t *testing.T) {
	p := NewPublic()
	p.speed = 20e6
	ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer cancel()
	var got [3]atomic.Int64
	var all sync.WaitGroup
	for i, streams := range []int{30, 1, 1} {
		v, _ := p.enter(person{device: fmt.Sprint(i)}, httptest.NewRequest("GET", "/", nil))
		for range streams {
			all.Go(func() {
				for p.wait(ctx, v, onePiece) == nil {
					got[i].Add(onePiece)
					if i == 2 {
						time.Sleep(20 * time.Millisecond) // a film needs only so much
					}
				}
			})
		}
	}
	all.Wait()
	a, b, c := got[0].Load(), got[1].Load(), got[2].Load()
	if sum := float64(a + b + c); sum > .65*p.speed || sum < .4*p.speed {
		t.Errorf("%.1f MB in 0.6 s", sum/1e6)
	}
	if float64(b) < .8*float64(a) || c < 15*onePiece {
		t.Errorf("30 at a time got %d, one %d, and the film %d", a, b, c)
	}
	if len(p.queue) != 0 {
		t.Errorf("%d still wait", len(p.queue))
	}
}

// What goes through our relays costs money. When what a day has is used up, it goes
// on slowly, and one visitor cannot use it up alone.
func TestPublicRelayed(t *testing.T) {
	b, now := bucket{most: 86400, day: 86400}, time.Now() // one byte a second
	for _, x := range []struct {
		after time.Duration
		n     int
		wait  time.Duration
		left  float64
	}{{0, 86000, 0, 400}, {0, 500, 100 * time.Second, -100}, {time.Minute, 0, 40 * time.Second, -40}, {time.Hour, 60, 0, 3500}, {48 * time.Hour, 400, 0, 86000}} {
		now = now.Add(x.after)
		if d := b.take(x.n, 0, now); (d-x.wait).Abs() > time.Millisecond || math.Abs(b.left(now)-x.left) > .01 {
			t.Errorf("%+v: %v, %.2f left", x, d, b.left(now))
		}
	}
	b = bucket{most: 86400, day: 86400, gone: 86400, at: now}
	if d := b.take(100, 60, now); (d - 40*time.Second).Abs() > time.Millisecond {
		t.Errorf("60 of 100 may be missing, and it takes %v", d)
	}

	p := NewPublic()
	if p.each.day*float64(p.most) > p.relayed.day {
		t.Error("a few who copy all day long take it from everybody else")
	}
	p.speed, p.relayed, p.each = 1e12, bucket{most: 2*aFilm + 10*onePiece, day: 1}, bucket{most: 4 * onePiece, day: 1}
	visit := func(name string) *taker {
		v, _ := p.enter(person{device: name}, httptest.NewRequest("GET", "/", nil))
		return v
	}
	gets := func(v *taker, relay bool) (n int) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		for n < 50 && (!relay || p.pay(ctx, v, onePiece, true) == nil) && p.wait(ctx, v, onePiece) == nil {
			n++
		}
		return n
	}
	a, c := visit("a"), visit("b")
	if n := gets(a, true); n != 4 {
		t.Errorf("the first one got %d", n)
	}
	if n := gets(a, false); n != 50 {
		t.Errorf("only %d came straight", n)
	}
	if why := p.why(); why != "" {
		t.Errorf("one visitor has used it all: %s", why)
	}
	if n := gets(c, true); n != 4 {
		t.Errorf("the second one got %d", n)
	}
	if n := gets(visit("c"), true); n != 4 || p.why() != whyFull {
		t.Errorf("the third one got %d, and then it is %q", n, p.why())
	}
	if n := gets(visit("d"), true); n != 4 {
		t.Errorf("whoever is inside goes on: %d", n) // there is still a film's worth
	}
	p.mu.Lock()
	p.relayed.gone = p.relayed.most
	p.mu.Unlock()
	if n := gets(visit("e"), true); n != 0 {
		t.Errorf("there was nothing left, and somebody got %d", n)
	}
	if n := gets(visit("f"), false); n != 50 {
		t.Errorf("only %d came straight", n)
	}
}

// Whoever comes through a relay when that is used up hears so at once. Only content waits.
func TestPublicByRelay(t *testing.T) {
	d := newDisk(t)
	p := d.public()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { d.s.Serve(ctx, byRelay{l}, nil); close(done) }()
	straight := d.web.URL
	gets := func(at, path string) (code int, took time.Duration) {
		t.Helper()
		now := time.Now()
		ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		r, _ := http.NewRequestWithContext(ctx, "GET", at+path, nil)
		r.Header.Set(wire.HeaderDevice, "asha-pc")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			return 0, time.Since(now)
		}
		defer resp.Body.Close()
		if _, err := io.ReadAll(resp.Body); err != nil {
			return 0, time.Since(now)
		}
		return resp.StatusCode, time.Since(now)
	}
	relay := "http://" + l.Addr().String()
	const file, page, news, script = "/d/key/f/Footage/notes.txt", "/d/key", "/d/key/v1/hello", "/a/x/page.js"
	for _, at := range []string{relay, straight} {
		for _, what := range []string{file, page, news, script} {
			if code, _ := gets(at, what); code != 200 {
				t.Errorf("%s: %d", what, code)
			}
		}
	}
	gone := func() float64 {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.relayed.most - p.relayed.left(time.Now())
	}
	if n := gone(); n < 20e3 || n > 45e3 {
		t.Errorf("%.0f bytes went through the relay", n) // our script, compressed, and not twice
	}
	if p.mu.Lock(); p.all["asha-pc"].relayed.gone == 0 {
		t.Error("nobody has counted that for this visitor")
	}
	p.mu.Unlock()
	// The second time somebody has asked for our words again and again.
	for missing, want := range map[float64]map[string]int{1e6: {file: 0, script: 200, page: 503, news: 200}, words + 1e6: {file: 0, script: 0, page: 0, news: 0}} {
		for what, want := range want {
			p.mu.Lock()
			p.relayed.gone, p.relayed.at = p.relayed.most+missing, time.Now() // a MB takes 17 s
			p.mu.Unlock()
			if code, took := gets(relay, what); code != want || want != 0 && took > 200*time.Millisecond {
				t.Errorf("%s through the relay, when %.0f MB are missing: %d after %v", what, missing/1e6, code, took)
			}
		}
		if code, _ := gets(straight, file); code != 200 {
			t.Errorf("straight, when %.0f MB are missing: %d", missing/1e6, code)
		}
	}
	// Browsers do not say who they are when they play a film.
	p.mu.Lock()
	p.relayed.gone = 0
	clear(p.all)
	p.mu.Unlock()
	for _, x := range []struct{ connections, asks int }{{1, 5}, {5, 1}} {
		for range x.connections {
			c := &http.Client{Transport: &http.Transport{}}
			for range x.asks {
				resp, err := c.Get(relay + file)
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			c.CloseIdleConnections()
			runtime.GC() // so that the next one gets the same place in memory
		}
	}
	p.mu.Lock()
	if n := len(p.all); n != 6 {
		t.Errorf("%d visitors have come through 6 connections", n)
	}
	p.mu.Unlock()
	stop()
	<-done
}

// Whoever has had a lot through our relays does not begin anew after a pause.
func TestPublicRemembers(t *testing.T) {
	p := NewPublic()
	r := httptest.NewRequest("GET", "/", nil)
	for name, n := range map[string]int{"a lot": 40e6, "a little": 100, "nothing": 0} {
		v, leave := p.enter(person{device: name}, r)
		if n > 0 {
			p.pay(t.Context(), v, n, true)
		}
		v.last = time.Now().Add(-2 * still)
		v.relayed.at = v.last
		leave()
	}
	_, leave := p.enter(person{device: "somebody else"}, r)
	leave()
	if p.all["a lot"] == nil || p.all["a little"] != nil || p.all["nothing"] != nil {
		t.Errorf("%v", p.all)
	}
}

// What a browser says about itself comes into the log only in words that we know.
func TestPublicTold(t *testing.T) {
	d := newDisk(t)
	told := func(q string) (int, string) {
		var b strings.Builder
		log.SetOutput(&b)
		resp, _ := d.open("GET", "/d/key/v1/told?"+q, nil)
		log.SetOutput(os.Stderr)
		return resp.StatusCode, b.String()
	}
	if code, b := told("how=plays"); code != 400 || b != "" {
		t.Errorf("a link for work: %d %q", code, b)
	}
	d.public()
	for q, want := range map[string]string{
		"how=plays&inside=1":          "inside an app on an iPhone: plays\n",
		"how=stuck&inside=0":          "elsewhere: stuck\n",
		"how=line&inside=%0Aanything": "elsewhere: line\n",
	} {
		if code, b := told(q); code != 200 || !strings.HasSuffix(b, "a film in a browser without a worker, "+want) || strings.Count(b, "\n") != 1 {
			t.Errorf("%s: %d %q", q, code, b)
		}
	}
	for _, q := range []string{"", "how=", "how=it+is+me", "how=plays%0Aline", "how=line%0A"} {
		if code, b := told(q); code != 400 || b != "" {
			t.Errorf("%s: %d %q", q, code, b)
		}
	}
}

func TestPublicWhole(t *testing.T) {
	d := newDisk(t)
	p := d.public()
	d.write("film.mov", "a long film")
	d.write("photo.jpg", "small")
	p.whole = 10
	for x, want := range map[string]int{
		"film.mov": 403, "film.mov?save=1": 403, "photo.jpg": 200, "photo.jpg?save=1": 200,
		"film.mov range": 206, "film.mov?save=1 range": 403, "photo.jpg?save=1 range": 206,
	} {
		var head []string
		at, part := strings.CutSuffix(x, " range")
		if part {
			head = []string{"Range", "bytes=0-3"}
		}
		if resp, b := d.open("GET", "/d/key/f/"+at, nil, head...); resp.StatusCode != want {
			t.Errorf("%s: %d %s", x, resp.StatusCode, b)
		}
	}
	if resp, _ := d.open("GET", "/d/key/v1/file?p=/film.mov", nil); resp.StatusCode != 403 {
		t.Errorf("%d", resp.StatusCode)
	}
	if o := d.page("/d/key"); o.Whole != 10 {
		t.Errorf("%+v", o)
	}
}
