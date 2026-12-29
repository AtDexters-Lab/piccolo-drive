package small

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/share"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// helpful is a bench whose box soon names films that came without a small copy. All
// computers there have mains power.
func helpful(t *testing.T) *bench {
	hurry(t)
	b := newBench(t)
	b.power = func() bool { return true }
	return b
}

func hurry(t *testing.T) {
	pace, free, a, w, y, l, r, f := share.Pace, share.KeepFree, ask, atWork, yield, look, respite, firm
	t.Cleanup(func() {
		share.Pace, share.KeepFree, ask, atWork, yield, look, respite, firm = pace, free, a, w, y, l, r, f
	})
	share.Pace.First, share.Pace.Again, share.Pace.Own, share.Pace.Idle, share.KeepFree = 20*time.Millisecond, 200*time.Millisecond, 0, 300*time.Millisecond, 0
	ask, atWork, yield, look, firm = 150*time.Millisecond, 200*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond, piece
	respite = 1500 * time.Millisecond
}

// put is for the owner of the disk, who does that without the box.
func (b *bench) put(rel string, film []byte) {
	b.t.Helper()
	name := filepath.Join(b.dir, filepath.FromSlash(rel))
	err := os.MkdirAll(filepath.Dir(name), 0o700)
	if err == nil {
		err = os.WriteFile(name+".new", film, 0o600)
	}
	if err == nil {
		err = os.Rename(name+".new", name)
	}
	if err != nil {
		b.t.Fatal(err)
	}
}

// folder puts a folder with films there, all at once: 0.mov is the newest one, which the box
// names first, and so on.
func (b *bench) folder(name string, all ...[]byte) {
	b.t.Helper()
	const new = ".piccolo/films" // the box does not look there
	for i, film := range all {
		p, then := fmt.Sprintf("%s/%d.mov", new, i), time.Now().Add(-time.Duration(i)*time.Hour)
		b.put(p, film)
		if err := os.Chtimes(filepath.Join(b.dir, p), then, then); err != nil {
			b.t.Fatal(err)
		}
	}
	if err := os.Rename(filepath.Join(b.dir, new), filepath.Join(b.dir, name)); err != nil {
		b.t.Fatal(err)
	}
}

// parts are the parts of films that computers have fetched to make small copies for others.
func (b *bench) parts() (all []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, x := range b.fetched {
		all = append(all, x[:strings.LastIndex(x, " ")])
	}
	return all
}

// holds says how much of a film from the box is on a computer.
func (s *seat) holds() int64 {
	fi, err := os.Stat(s.q.fetched())
	if err != nil {
		return 0
	}
	return fi.Size()
}

// idle waits until a computer has nothing left to do, not for others either.
func (s *seat) idle() {
	s.t.Helper()
	still := 0
	until(s.t, "a rest", func() bool {
		if x := s.q.Status(); x.Extra.Path != "" || x.Now != "" || s.holds() > 0 || s.d.O.Sending().Files > 0 {
			still = 0
		}
		still++
		return still > 40 // longer than it waits before it asks for the next film
	})
}

// Films that came without a small copy get one from a computer that has nothing else to do.
// What it finds out about the others is not found out again.
func TestHelp(t *testing.T) {
	b := helpful(t)
	b.power = nil
	phone := b.sit("Phone", t.TempDir())
	phone.q.Set(false)
	phone.save("/B.mp4", shot(play{Of: "B"}, 9*mb))
	b.power = func() bool { return true }
	b.put("Day 1/A 01.MP4", shot(play{Of: "A"}, 9*mb))
	b.put("Day 1/light.mp4", shot(play{Of: "light", Len: 30}, mb))
	b.put("Day 1/odd.mov", shot(play{Kind: "vp9"}, mb+1)) // the box takes films of the same size and time for the same
	b.put("Day 1/mute.mov", shot(play{Sounds: []string{"none"}}, mb+2))
	b.put("Day 1/camera.R3D", shot(play{}, mb))
	b.put("Day 1/has.mov", shot(play{Of: "has"}, mb))
	b.put("Day 1/Proxy/has.mp4", []byte("their own"))
	s := b.sit("Mia", t.TempDir())
	b.want("Day 1/Proxy/A 01.mov", "small A")
	b.want("Proxy/B.mov", "small B")
	s.idle()
	if x := s.q.Status(); x.All != 0 || len(x.Not) != 0 {
		t.Errorf("these are not the films of anybody here: %+v", x)
	}
	want := func(when string) {
		t.Helper()
		if n := append(b.names("Day 1/Proxy"), b.names("Proxy")...); !slices.Equal(n, []string{"A 01.mov", "has.mp4", "B.mov"}) {
			t.Errorf("%s there are %q", when, n)
		}
		made, parts := strings.Fields(b.made()), b.parts()
		slices.Sort(made)
		slices.Sort(parts)
		if !slices.Equal(made, []string{"A", "B"}) || !slices.Equal(parts, []string{
			"/B.mp4 0-4194303", "/B.mp4 4194304-8388607", "/B.mp4 8388608-9437183",
			"/Day 1/A 01.MP4 0-4194303", "/Day 1/A 01.MP4 4194304-8388607", "/Day 1/A 01.MP4 8388608-9437183",
			"/Day 1/light.mp4 0-1048575", "/Day 1/mute.mov 0-1048577", "/Day 1/odd.mov 0-1048576",
		}) {
			t.Errorf("%s: made of %q, fetched %q", when, made, parts)
		}
	}
	want("at first")
	b.sit("Asha", t.TempDir()).idle()
	want("with another computer")
	why, err := os.ReadFile(filepath.Join(b.dir, ".piccolo/films.json"))
	if got := regexp.MustCompile(`"[a-z]+"`).FindAllString(string(why), -1); err != nil || !slices.Equal(got, []string{`"light"`, `"unknown"`, `"unknown"`}) {
		t.Errorf("the box has heard %q, %v", why, err)
	}
	// The box tells which film a small copy shows, so it moves along.
	phone.mkdir("/In")
	phone.move("/B.mp4", "/In/B.mp4")
	b.want("In/Proxy/B.mov", "small B")
}

// A computer that is switched off goes on where it was, and does not fetch it all again.
func TestHelpGoesOn(t *testing.T) {
	b := helpful(t)
	b.put("long.mov", shot(play{Of: "long", Slow: 30}, 5*piece+1000))
	var n atomic.Int64
	reached := make(chan struct{})
	b.first = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get(wire.HeaderClass) == fmt.Sprint(wire.Spare) && n.Add(1) == 4 {
			close(reached)
			<-r.Context().Done()
			return true
		}
		return false
	}
	home := t.TempDir()
	s := b.sit("Mia", home)
	<-reached
	if x := s.q.Status().Extra; x.Path != "/long.mov" || !x.Loads || x.Part < .5 || x.Part > .7 {
		t.Errorf("while it is fetched: %+v", x)
	}
	s.end()
	if got := s.holds(); got != 3*piece {
		t.Errorf("%d bytes are here", got)
	}
	s = b.sit("Mia", home)
	until(t, "work on it", func() bool { x := s.q.Status().Extra; return !x.Loads && x.Part > 0 })
	want := []string{"/long.mov 0-4194303", "/long.mov 4194304-8388607", "/long.mov 8388608-12582911",
		"/long.mov 12582912-16777215", "/long.mov 16777216-20971519", "/long.mov 20971520-20972519"}
	if got := b.parts(); !slices.Equal(got, want) {
		t.Errorf("fetched: %q", got)
	}
	// Now all of it is here, and the copy is begun again.
	s.end()
	s = b.sit("Mia", home)
	until(t, "work on it", func() bool { return s.q.Status().Extra.Part > 0 })
	if got := b.parts(); !slices.Equal(got, want) {
		t.Errorf("fetched after another restart: %q", got)
	}
	s.end()
	b.line.Break(true) // it does not even need the box to know that
	s = &seat{t: t, q: s.q}
	if s.holds() != 5*piece+1000 {
		t.Errorf("%d bytes are here", s.holds())
	}
	b.line.Break(false)
	b.put("long.mov", shot(play{Of: "another"}, mb))
	s = b.sit("Mia", home)
	b.want("Proxy/long.mov", "small another")
	s.idle()
	if made := b.made(); made != "long long another" {
		t.Errorf("made of %q", made)
	}
}

// What is there of a film when our app starts is not always of use.
func TestBegun(t *testing.T) {
	const all = 3*piece + 7
	film := shot(play{Of: "A", Slow: .5}, all)
	for _, x := range []struct {
		name     string
		have, is int64 // so much is here as the note says, and in truth
		do       func(t *testing.T, note, data string) error
		from     int64 // it goes on there
	}{
		{"as it was", 2 * piece, 2 * piece, nil, 2 * piece},
		{"all of it", all, all, nil, all},
		{"more than was noted", piece, 2*piece + 5, nil, piece},
		{"less than was noted", 2 * piece, 2*piece - 1, nil, 0},
		{"longer than the film", 0, 0, func(_ *testing.T, _, data string) error { return os.Truncate(data, all+9) }, 0},
		{"no film", piece, 0, func(_ *testing.T, _, data string) error { return os.Remove(data) }, 0},
		{"no note", piece, piece, func(_ *testing.T, note, _ string) error { return os.Remove(note) }, 0},
		{"half a note", piece, piece, func(_ *testing.T, note, _ string) error { return os.Truncate(note, 50) }, 0},
		{"an empty note", piece, piece, func(_ *testing.T, note, _ string) error { return os.WriteFile(note, []byte("{}"), 0o600) }, 0},
		{"days ago", piece, piece, func(_ *testing.T, _, data string) error {
			then := time.Now().Add(-keeps + time.Hour)
			return os.Chtimes(data, then, then)
		}, piece},
		{"too long ago", piece, piece, func(_ *testing.T, _, data string) error {
			then := time.Now().Add(-keeps - time.Hour)
			return os.Chtimes(data, then, then)
		}, 0},
	} {
		t.Run(x.name, func(t *testing.T) {
			b := helpful(t)
			b.put("A.mov", film)
			e, err := b.sitWith("Phone", t.TempDir(), link.Options{Keep: 90 * mb, Run: "one", Free: func() int64 { return 0 }}).d.R.Stat(context.Background(), "/A.mov")
			if err != nil {
				t.Fatal(err)
			}
			home := t.TempDir()
			note, data := filepath.Join(home, "small", "film.json"), filepath.Join(home, "small", "film.data")
			text, err := json.Marshal(lent{Path: "/A.mov", Film: e, Have: x.have})
			for _, err := range []error{err, os.MkdirAll(filepath.Dir(note), 0o700), os.WriteFile(note, text, 0o600), os.WriteFile(data, film[:x.is], 0o600)} {
				if err != nil {
					t.Fatal(err)
				}
			}
			if x.do != nil {
				if err := x.do(t, note, data); err != nil {
					t.Fatal(err)
				}
			}
			s := b.sit("Mia", home)
			until(t, "all of it", func() bool { x := s.q.Status().Extra; return x.Path != "" && !x.Loads })
			if is, err := os.ReadFile(data); !bytes.Equal(is, film) {
				t.Errorf("this is not the film: %d bytes, %v", len(is), err)
			}
			b.want("Proxy/A.mov", "small A")
			s.idle()
			var want []string
			for at := x.from; at < all; at += piece {
				want = append(want, fmt.Sprintf("/A.mov %d-%d", at, min(at+piece, all)-1))
			}
			if got := b.parts(); !slices.Equal(got, want) {
				t.Errorf("fetched %q, want %q", got, want)
			}
			if left, _ := os.ReadDir(filepath.Dir(note)); len(left) > 0 {
				t.Errorf("this is left: %v", left)
			}
		})
	}
}

// A film can have a small copy by now, and nothing else is left to do.
func TestLeftOver(t *testing.T) {
	b, home := helpful(t), t.TempDir()
	dir := filepath.Join(home, "small")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"now.mov", "film.data"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("?"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b.sit("Mia", home).idle()
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		t.Errorf("this is left: %v", left)
	}
}

// What happens while a computer fetches a film, or makes its copy.
func TestHelpMeanwhile(t *testing.T) {
	hurry(t)
	const all = 4*piece - 1000 // bytes
	type desk struct {
		*bench
		s, phone *seat
		off, far atomic.Bool // the mains, and at home
		free     atomic.Int64
		asked    atomic.Int64 // so many questions about films has the box heard
		bad      atomic.Int64 // and so many films it got back
		loads    bool
	}
	pause := func(d *desk) { // the computer does nothing for others
		d.t.Helper()
		until(d.t, "a pause", func() bool { return d.s.q.Status().Extra.Path == "" })
		time.Sleep(ask) // the box can still be at the last part
		n := len(d.parts())
		time.Sleep(4 * ask)
		if x := d.s.q.Status().Extra; x.Path != "" || len(d.parts()) != n {
			d.t.Errorf("it goes on: %+v, fetched %q", x, d.parts())
		}
	}
	gives := func(d *desk) { // the room back
		d.t.Helper()
		until(d.t, "room", func() bool { return d.s.holds() == 0 })
		pause(d)
	}
	keeps := func(d *desk) {
		d.t.Helper()
		pause(d)
		if n := d.s.holds(); n < 2*piece {
			d.t.Errorf("only %d bytes are left", n)
		}
	}
	next := func(d *desk) { d.phone.save("/B.mov", shot(play{Of: "B"}, mb)) }
	for _, x := range []struct {
		name string
		do   func(d *desk)
		want string // the small copies in the end
		made string // of which films, in this order
	}{
		{"nothing", func(d *desk) {}, "/Proxy/A.mov: small A", "^A$"},
		{"a film of its own", func(d *desk) {
			d.s.save("/Own.mov", shot(play{Of: "Own"}, mb))
			d.want("Proxy/Own.mov", "small Own")
			if of := d.of("Proxy/A.mov"); of != "" {
				d.t.Errorf("that of the other one was first: %q", of)
			}
		}, "/Proxy/A.mov: small A, /Proxy/Own.mov: small Own", "^(A )?Own A$"},
		{"no mains", func(d *desk) { d.off.Store(true); keeps(d); d.off.Store(false) }, "/Proxy/A.mov: small A", "^(A )?A$"},
		{"no mains, many times", func(d *desk) {
			for range often + 1 {
				d.off.Store(true)
				until(d.t, "a pause", func() bool { return d.s.q.Status().Extra.Path == "" })
				d.off.Store(false)
				until(d.t, "work", func() bool { return d.s.q.Status().Extra.Part > 0 })
			}
			if d.bad.Load() > 0 {
				d.t.Error("it has given the film back")
			}
		}, "/Proxy/A.mov: small A", "^(A ?)+$"},
		{"films of its own, and no room for all", func(d *desk) {
			d.s.save("/Own 1.mov", shot(play{Of: "1", Slow: .7}, mb))
			d.s.save("/Own 2.mov", shot(play{Of: "2", Slow: .7}, mb))
			until(d.t, "work on them", func() bool { return d.s.q.Status().Now != "" })
			d.free.Store(20 * mb)
			until(d.t, "room", func() bool { return d.s.holds() == 0 })
			if d.of("Proxy/Own 2.mov") != "" {
				d.t.Error("too late")
			}
			next(d)
			d.want("Proxy/Own 2.mov", "small 2")
			d.free.Store(1 << 40)
		}, "/Proxy/B.mov: small B, /Proxy/Own 1.mov: small 1, /Proxy/Own 2.mov: small 2", "^(A )?1 2 B$"},
		{"switched off", func(d *desk) {
			d.s.q.Set(false)
			gives(d)
			n := d.asked.Load()
			time.Sleep(4 * ask)
			if d.asked.Load() != n {
				d.t.Error("it still asks for films")
			}
			d.s.q.Set(true)
			next(d) // the box believes for a while that it still has the other one
		}, "/Proxy/B.mov: small B", "^(A )?B$"},
		{"no room", func(d *desk) {
			d.free.Store(20 * mb)
			gives(d)
			d.free.Store(1 << 40)
			next(d)
		}, "/Proxy/B.mov: small B", "^(A )?B$"},
		{"moved", func(d *desk) {
			d.phone.mkdir("/In")
			d.phone.move("/A.mov", "/In/B.mov")
			until(d.t, "the new name", func() bool { return d.s.q.Status().Extra.Path == "/In/B.mov" })
		}, "/In/Proxy/B.mov: small A", "^A$"},
		{"replaced by the owner", func(d *desk) {
			d.put("A.mov", shot(play{Of: "new"}, all))
			if d.want("Proxy/A.mov", "small new"); d.loads && d.made() != "new" {
				d.t.Errorf("made of %q, and that was half of each", d.made())
			}
		}, "/Proxy/A.mov: small new", "^(A )?new$"},
		{"replaced", func(d *desk) { d.phone.save("/A.mov", shot(play{Of: "new"}, 2*mb)) }, "/Proxy/A.mov: small new", "^(A )?new$"},
		{"deleted", func(d *desk) {
			if err := d.phone.d.Remove(context.Background(), "/A.mov", wire.Background); err != nil {
				d.t.Error(err)
			}
			next(d)
		}, "/Proxy/B.mov: small B", "^(A )?B$"},
		{"somebody brings one", func(d *desk) {
			d.phone.mkdir("/Proxy")
			d.phone.save("/Proxy/A.mp4", shot(play{Of: "their own"}, mb))
			until(d.t, "their own", func() bool { return d.of("Proxy/A.mp4") != "" })
			next(d)
		}, "/Proxy/A.mp4: their own, /Proxy/B.mov: small B", "^(A )?B$"},
		{"no line", func(d *desk) {
			d.line.Break(true)
			time.Sleep(4 * ask)
			d.line.Break(false)
		}, "/Proxy/A.mov: small A", "^A$"},
		{"far from home", func(d *desk) {
			if d.far.Store(true); d.loads {
				keeps(d)
			} else {
				d.want("Proxy/A.mov", "small A") // it has all that it needs
			}
			d.far.Store(false)
		}, "/Proxy/A.mov: small A", "^A$"},
		{"somebody plays music", func(d *desk) {
			n := len(d.parts())
			for range 40 {
				if resp, err := http.Get(strings.Replace(d.link, "/d/key", "/d/key/f/music.wav", 1)); err != nil || resp.StatusCode != 200 {
					d.t.Fatal(resp, err)
				} else {
					resp.Body.Close()
				}
				time.Sleep(share.Pace.Idle / 12)
			}
			if now := len(d.parts()); now > n+1 { // one was on its way
				d.t.Errorf("%d parts are fetched meanwhile", now-n)
			}
		}, "/Proxy/A.mov: small A", "^A$"},
	} {
		for _, stage := range []string{"fetches", "makes"} {
			t.Run(x.name+", while it "+stage, func(t *testing.T) {
				d := &desk{bench: newBench(t), loads: stage == "fetches"}
				d.free.Store(1 << 40)
				d.power = func() bool { return !d.off.Load() }
				reached, goOn := make(chan struct{}), make(chan struct{})
				var once sync.Once
				d.first = func(w http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path == "/v1/film" {
						d.asked.Add(1)
						if r.URL.Query().Has("bad") {
							d.bad.Add(1)
						}
					}
					if r.Header.Get(wire.HeaderClass) != fmt.Sprint(wire.Spare) {
						return false
					}
					if d.loads && len(d.parts()) == 2 {
						once.Do(func() {
							close(reached)
							select {
							case <-goOn:
							case <-r.Context().Done():
							}
						})
					}
					if d.far.Load() {
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprintf(w, `{"code":%q}`, wire.Far)
						return true
					}
					return false
				}
				d.phone = d.sit("Phone", t.TempDir())
				d.phone.q.Set(false)
				d.phone.save("/music.wav", make([]byte, mb))
				d.phone.save("/A.mov", shot(play{Of: "A", Slow: .7}, all))
				until(t, "the films", func() bool { return d.phone.d.O.Sending().Files == 0 })
				d.s = d.sitWith("Mia", t.TempDir(), link.Options{Keep: 90 * mb, Run: "one", Free: d.free.Load})
				if d.loads {
					<-reached
				} else {
					until(t, "work on the copy", func() bool { x := d.s.q.Status().Extra; return !x.Loads && x.Part > .1 })
				}
				go func() {
					time.Sleep(look * 3)
					close(goOn)
				}()
				x.do(d)
				got := func() string {
					var all []string
					filepath.WalkDir(d.dir, func(p string, e os.DirEntry, _ error) error {
						if rel := strings.TrimPrefix(p, d.dir); strings.Contains(rel, "/Proxy/") && !strings.HasPrefix(rel, "/.piccolo") {
							all = append(all, rel+": "+d.of(rel))
						}
						return nil
					})
					return strings.Join(all, ", ")
				}
				until(t, x.want, func() bool { return got() == x.want })
				d.s.idle()
				if got() != x.want {
					t.Errorf("in the end: %q", got())
				}
				d.mu.Lock()
				parts := slices.Sorted(slices.Values(d.fetched))
				d.mu.Unlock()
				if twice := len(parts) - len(slices.Compact(slices.Clone(parts))); twice > 1 { // one can be interrupted
					t.Errorf("fetched twice: %q", parts)
				}
				if !regexp.MustCompile(x.made).MatchString(d.made()) {
					t.Errorf("made of %q, want %q", d.made(), x.made)
				}
			})
		}
	}
}

// While a computer is at a film, the box hears of it, or it would name the film to others.
func TestHelpSaysSo(t *testing.T) {
	b := helpful(t)
	var says atomic.Int64
	b.first = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/film" && r.URL.Query().Get("p") == "/A.mov" {
			says.Add(1)
		}
		if r.URL.Path == "/v1/file" { // the box is busy at first
			time.Sleep(2 * atWork)
		}
		return false
	}
	b.put("A.mov", shot(play{Of: "A", Slow: 2}, 4*piece))
	s := b.sit("Mia", t.TempDir())
	until(t, "work on the copy", func() bool { x := s.q.Status().Extra; return x.Path != "" && !x.Loads })
	n := says.Load()
	b.want("Proxy/A.mov", "small A")
	if both := says.Load(); n < 4 || both < n+5 {
		t.Errorf("it said so %d times while it was fetched, and then %d times", n, both-n)
	}
}

// When there is no room for the small copy of a film that was saved here, one that we
// make for somebody else makes way.
func TestHelpGivesRoom(t *testing.T) {
	b := newBench(t)
	free := int64(90 * mb)
	s := b.sitWith("Mia", t.TempDir(), link.Options{Keep: 90 * mb, Run: "one", Free: func() int64 { return free }})
	s.save("/new.wav", make([]byte, mb))
	until(t, "all sent", func() bool { return s.d.O.Sending().Files == 0 })
	for _, x := range []struct {
		own   bool
		need  int64
		ok    bool
		left  int64
		cache bool // that is only to be quick
	}{
		{false, 50 * mb, true, 9, true}, {false, 70 * mb, false, 9, true}, {true, 50 * mb, true, 9, true}, {true, 70 * mb, false, 0, false}, // a third stays free
	} {
		s.q.lent = &lent{Path: "/A.mov", Have: 9}
		if err := os.WriteFile(s.q.fetched(), make([]byte, 9), 0o600); err != nil {
			t.Fatal(err)
		}
		f := &film{path: "/A.mov", lent: s.q.lent}
		if x.own {
			f = &film{path: "/B.mov"}
		}
		ok := s.q.room(f, x.need)
		time.Sleep(200 * time.Millisecond) // the others go a little later
		if ok != x.ok || s.holds() != x.left || (s.q.lent == nil) != (x.left == 0) || (s.d.C.Size() > 0) != x.cache {
			t.Errorf("%+v: %v, and %d bytes are left, and %d others", x, ok, s.holds(), s.d.C.Size())
		}
	}
}

// A film that does not work on one computer can work on another. But one where nothing works
// does not fetch all films of the disk, one after the other.
func TestHelpFails(t *testing.T) {
	b := helpful(t)
	respite = 4 * time.Second
	began := time.Now()
	b.folder("Films", shot(play{Of: "broken"}, mb), shot(play{Of: "2"}, mb), shot(play{Of: "broken"}, mb),
		shot(play{Of: "spoilt"}, mb), shot(play{Of: "broken"}, mb), shot(play{Of: "1"}, mb))
	s := b.sit("Mia", t.TempDir())
	until(t, "three in a row", func() bool { return b.made() == "broken 2 broken spoilt broken" })
	if d := time.Since(began); d > respite {
		t.Errorf("it rested before that: %v", d)
	}
	time.Sleep(respite / 2)
	if got := b.made(); got != "broken 2 broken spoilt broken" {
		t.Errorf("it does not rest: %q", got)
	}
	b.want("Films/Proxy/5.mov", "small 1")
	s.idle()
	if got := b.made(); got != "broken 2 broken spoilt broken 1" {
		t.Errorf("made of %q", got)
	}
	b.sit("Asha", t.TempDir())
	until(t, "the same on another computer", func() bool { return b.made() == "broken 2 broken spoilt broken 1 broken broken spoilt broken" })
}

// Not even the box can read all of this film.
func TestHelpUnread(t *testing.T) {
	b := helpful(t)
	b.folder("Films", shot(play{Of: "bad"}, 3*piece), shot(play{Of: "good"}, mb))
	var tries atomic.Int64
	b.first = func(w http.ResponseWriter, r *http.Request) bool {
		if p := r.URL.Query().Get("p"); r.URL.Path != "/v1/file" || p != "/Films/0.mov" || !strings.HasPrefix(r.Header.Get("Range"), "bytes=4194304-") {
			return false
		}
		tries.Add(1)
		w.Header().Set("Content-Length", "4194304")
		w.WriteHeader(http.StatusPartialContent)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	b.sit("Mia", t.TempDir())
	b.want("Films/Proxy/1.mov", "small good")
	if n := tries.Load(); n != often {
		t.Errorf("it has tried %d times", n)
	}
}

// The line can break again and again. That does not matter as long as more comes each time.
func TestHelpHurdles(t *testing.T) {
	b := helpful(t)
	film := shot(play{Of: "A", Slow: .5}, (often+3)*piece)
	b.put("A.mov", film)
	var n, back atomic.Int64
	b.first = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Has("bad") {
			back.Add(1)
		}
		if r.Header.Get(wire.HeaderClass) != fmt.Sprint(wire.Spare) || n.Add(1)%2 == 0 {
			return false
		}
		w.Header().Set("Content-Length", fmt.Sprint(piece))
		w.Header().Set("ETag", `"`+r.URL.Query().Get("v")+`"`)
		if n.Load()%4 == 1 {
			w.Header().Set("ETag", `"another"`)
		}
		w.WriteHeader(http.StatusPartialContent)
		var from int
		fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from)
		if n.Load()%4 == 1 {
			w.Write(make([]byte, piece))
			return true
		}
		w.Write(film[from : from+1000])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	s := b.sit("Mia", t.TempDir())
	until(t, "all of it", func() bool { x := s.q.Status().Extra; return x.Path != "" && !x.Loads })
	if is, err := os.ReadFile(s.q.fetched()); !bytes.Equal(is, film) {
		t.Errorf("this is not the film: %d bytes, %v", len(is), err)
	}
	b.want("Proxy/A.mov", "small A")
	if back.Load() > 0 {
		t.Error("it has given the film back")
	}
}

// If our program does not work at all, that says nothing about films.
func TestHelpMute(t *testing.T) {
	b := helpful(t)
	b.put("1.mov", shot(play{Of: "1"}, mb))
	b.put("2.mov", shot(play{Of: "2"}, mb+1))
	b.tool = "/bin/true"
	s := b.sit("Mia", t.TempDir())
	until(t, "both", func() bool { return len(b.parts()) == 2 })
	s.idle()
	s.end()
	b.tool = os.Args[0]
	b.sit("Asha", t.TempDir())
	b.want("Proxy/1.mov", "small 1")
	b.want("Proxy/2.mov", "small 2")
}

// A film has to fit twice: when it is here, others still need room.
func TestHelpRoom(t *testing.T) {
	b := helpful(t)
	b.put("small.mov", shot(play{Of: "small"}, 9*mb))
	b.put("big.mov", shot(play{Of: "big"}, 11*mb))
	b.sitWith("Mia", t.TempDir(), link.Options{Keep: 90 * mb, Run: "one", Free: func() int64 { return 30 * mb }}) // and we leave a third of that alone
	b.want("Proxy/small.mov", "small small")
	time.Sleep(3 * ask)
	if got := b.parts(); len(got) != 3 {
		t.Errorf("fetched: %q", got)
	}
}

// Old ones do not know each other: our app asks the box for nothing then.
func TestHelpOldBox(t *testing.T) {
	hurry(t)
	b := benchWith(t, true, false)
	b.power = func() bool { return true }
	var asked atomic.Int64
	b.first = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/film" {
			asked.Add(1)
		}
		return false
	}
	b.put("A.mov", shot(play{Of: "A"}, mb))
	s := b.sit("Mia", t.TempDir())
	s.save("/light.mp4", shot(play{Of: "light", Len: 30}, mb))
	s.save("/B.mov", shot(play{Of: "B"}, mb))
	b.want("Proxy/B.mov", "small B")
	time.Sleep(3 * ask)
	if n := asked.Load(); n > 0 {
		t.Errorf("asked %d times", n)
	}
	b.says.Store(true) // the box gets a newer program, and starts again
	b.line.Break(true)
	until(t, "the app has noticed", func() bool { return !s.d.T.Live() })
	b.line.Break(false)
	b.want("Proxy/A.mov", "small A")
}

// There was no room for the small copy of a film that was saved here. When it gets one
// after all, nobody has to hear about it any more.
func TestHelpItself(t *testing.T) {
	b := helpful(t)
	s := b.sit("Mia", t.TempDir())
	s.q.mu.Lock()
	s.q.films = append(s.q.films, &film{path: "/A.mov", state: cannot, sure: true, err: link.ErrFull}, &film{path: "/B.mov", state: cannot, sure: true, err: link.ErrFull})
	s.q.mu.Unlock()
	s.rest(0, "/A.mov", "/B.mov")
	b.put("A.mov", shot(play{Of: "A"}, mb))
	b.want("Proxy/A.mov", "small A")
	s.rest(0, "/B.mov")
}

// Many films are light, or of a kind that we do not know. Only the computer that has one
// knows that at once, so it tells the box.
func TestSaysWhy(t *testing.T) {
	b := helpful(t)
	share.Pace.Again = time.Hour // it says so before the film is on its way, and the box forgets what it does not find
	b.power = nil
	s := b.sit("Mia", t.TempDir())
	s.save("/light.mp4", shot(play{Of: "light", Len: 30}, mb))
	s.save("/odd.mov", shot(play{Kind: "vp9"}, mb+1))
	s.save("/A.mov", shot(play{Of: "A"}, mb+2))
	s.rest(1, "/odd.mov")
	b.power = func() bool { return true }
	b.sit("Asha", t.TempDir()).idle()
	if got := b.parts(); len(got) > 0 {
		t.Errorf("fetched: %q", got)
	}
}
