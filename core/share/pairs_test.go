package share

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/films"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Most tests here say themselves when the box is to look. In the others it is in a hurry.
func init() {
	Pace.Quiet, Pace.Most, Pace.First, Pace.Empty = time.Hour, time.Hour, time.Hour, time.Hour
}

func hurry(t *testing.T) {
	was := Pace
	Pace.Quiet, Pace.Most, Pace.First, Pace.Empty = 40*time.Millisecond, 400*time.Millisecond, 150*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { Pace = was }) // after the box has ended
}

func box(kind string, b []byte) []byte {
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(b))), kind...), b...)
}

// small is a small copy as our app makes it.
func small(of films.ID, upload string) string {
	mark := append([]byte("\x00\x40\x00\x00"), of.Mark(upload)...)
	return string(slices.Concat(box("ftyp", []byte("qt  ")), box("moov", box("udta", box("\xa9cmt", mark))), box("mdat", []byte("small"))))
}

// older is one that a version of our app before 0.6 has made of a film with so many bytes.
// It does not say which film that was.
func older(size int64, seconds uint32) string {
	h := binary.BigEndian.AppendUint32(make([]byte, 12), 1)
	h = binary.BigEndian.AppendUint32(h, seconds)
	mark := append([]byte("\x00\x40\x00\x00"), films.ID{Size: size, MTime: then}.Mark("")...)
	parts := slices.Concat(box("mvhd", append(h, make([]byte, 80)...)), box("udta", box("\xa9cmt", mark)))
	return string(slices.Concat(box("ftyp", []byte("qt  ")), box("moov", parts), box("mdat", []byte("small"))))
}

const then int64 = 1700000000000

// add puts a film on the disk through the link, and returns what is in its small copy.
// All have the same time, so they are told apart by their length.
func (d *disk) add(p, text string) (copy string) {
	d.t.Helper()
	id := NewID(20)
	if code := d.upload(id, p, text, fmt.Sprint("&mtime=", then)); code != "" {
		d.t.Fatalf("%s: %s", p, code)
	}
	return small(films.ID{Size: int64(len(text)), MTime: then}, id)
}

func (d *disk) mkdir(p string) { d.t.Helper(); d.must("", "POST", "/v1/mkdir?p="+q(p), nil, nil) }

// again makes a folder as our app does when it finds that it has gone.
func (d *disk) again(p string) {
	d.t.Helper()
	d.must("", "POST", "/v1/mkdir?back=1&p="+q(p), nil, nil)
}

// move does what our app does when a program moves something: it says which version it
// means, and which one may be replaced.
func (d *disk) move(p, to string) {
	d.t.Helper()
	var there wire.Entry
	d.do("GET", "/v1/stat?p="+q(to), nil, &there)
	d.must("", "POST", "/v1/move?replace=1&v="+d.stat(p).Ver+"&over="+there.Ver+"&p="+q(p)+"&to="+q(to), nil, nil)
}

func (d *disk) remove(p string) {
	d.t.Helper()
	d.must("", "POST", "/v1/remove?p="+q(p)+"&v="+d.stat(p).Ver, nil, nil)
}

// makeWay is what our app does before it puts a newer small copy there.
func (d *disk) makeWay(p string) {
	d.t.Helper()
	d.must("", "POST", "/v1/remove?newer=1&p="+q(p)+"&v="+d.stat(p).Ver, nil, nil)
}

// handsOn is the same for one that belongs to a film that is elsewhere by now. Our app is
// not to believe that it has gone, or it would not show it there.
func (d *disk) handsOn(p string) {
	d.t.Helper()
	d.must(wire.Changed, "POST", "/v1/remove?newer=1&p="+q(p)+"&v="+d.stat(p).Ver, nil, nil)
}

// tree lists the files on the disk, and what each small copy shows.
func (d *disk) tree(below string) string {
	d.t.Helper()
	var all []string
	filepath.WalkDir(filepath.Join(d.dir, below), func(p string, e fs.DirEntry, err error) error {
		if e != nil && e.Name() == own {
			return fs.SkipDir
		}
		if err != nil || e.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(p)
		at, _ := filepath.Rel(filepath.Join(d.dir, below), p)
		if of, _, ours := films.Shown(bytes.NewReader(b), int64(len(b))); ours {
			at += fmt.Sprint("=", of.Size)
		}
		all = append(all, at)
		return nil
	})
	return strings.Join(all, " ")
}

// settle has the box look at all of the disk until it finds nothing more to do.
func (d *disk) settle() {
	d.t.Helper()
	for range 6 {
		was := d.tree("") + d.none()
		p := pairing{s: d.s, todo: map[string]spell{}, left: map[string]time.Time{}, all: []string{"."}}
		for len(p.all) > 0 {
			n := len(p.all) - 1
			p.all = append(p.all[:n], p.pair(p.all[n])...)
		}
		for _, f := range p.some {
			d.s.weigh(f)
		}
		if d.tree("")+d.none() == was {
			return
		}
	}
	d.t.Fatalf("it never ends: %s", d.tree(""))
}

// look has the box look at one folder, as it does soon after a change there.
func (d *disk) look(dir string) (p pairing) {
	d.t.Helper()
	p = pairing{s: d.s, todo: map[string]spell{}, left: map[string]time.Time{}}
	p.pair(dir)
	return p
}

// walk is what the box does after its start and then once a day.
func (d *disk) walk() { d.t.Helper(); d.walkWith(func(string) {}) }

func (d *disk) walkWith(after func(dir string)) {
	d.t.Helper()
	p := pairing{s: d.s, todo: map[string]spell{}, left: map[string]time.Time{}}
	p.next = time.Now()
	for p.step(); len(p.all) > 0; {
		dir := p.all[len(p.all)-1]
		p.step()
		after(dir)
	}
	for len(p.some) > 0 {
		p.step()
	}
}

func (d *disk) replace(p, text string) (copy string) {
	d.t.Helper()
	id := NewID(20)
	if code := d.upload(id, p, text, fmt.Sprint("&replace=1&base=", d.stat(p).Ver, "&mtime=", then)); code != "" {
		d.t.Fatalf("%s: %s", p, code)
	}
	return small(films.ID{Size: int64(len(text)), MTime: then}, id)
}

// change does what our app does when a program changes the end of a film and leaves the first
// bytes as they are.
func (d *disk) change(p string, keep int, text string) (copy string) {
	d.t.Helper()
	return d.writeFrom(p, keep, keep, text)
}

// writeFrom is for a program that writes into a film from there on.
func (d *disk) writeFrom(p string, keep, at int, text string) (copy string) {
	d.t.Helper()
	id, was := NewID(20), d.stat(p).Ver
	size := at + len(text)
	d.must("", "POST", fmt.Sprintf("/v1/new?id=%s&p=%s&size=%d&mtime=%d&replace=1&base=%s&from=%s", id, q(p), size, then, was, was), nil, nil)
	d.must("", "PUT", fmt.Sprintf("/v1/new/%s?at=%d", id, at), []byte(text), nil)
	d.must("", "POST", fmt.Sprintf("/v1/new/%s/done?p=%s&size=%d&have=%d&mtime=%d&keep=%d&from=%s", id, q(p), size, len(text), then, keep, was), nil, nil)
	return small(films.ID{Size: int64(size), MTime: then}, id)
}

// earlier has the box believe that a file was added that long ago.
func (d *disk) earlier(rel string, t time.Duration) {
	d.t.Helper()
	d.s.notes.mu.Lock()
	x, ok := d.s.notes.m[rel]
	if ok {
		x.At -= t.Milliseconds()
		d.s.notes.m[rel] = x
	}
	d.s.notes.mu.Unlock()
	if !ok {
		d.t.Fatalf("nobody has added %s", rel)
	}
	d.s.tell(filepath.Dir(rel)) // on a busy computer the box has looked at it before
}

func (d *disk) there(rel string) bool {
	_, err := os.Lstat(filepath.Join(d.dir, rel))
	return err == nil
}

func (d *disk) until(what string, f func() bool) {
	d.t.Helper()
	for i := 0; !f(); i++ {
		if i > 500 {
			d.t.Fatalf("this never came: %s; there is %s", what, d.tree(""))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (d *disk) none() string {
	d.s.pairs.mu.Lock()
	defer d.s.pairs.mu.Unlock()
	var all []string
	for k, why := range d.s.pairs.none {
		for at, x := range d.s.notes.m {
			if k == append(slices.Clone(x.Was), wire.UploadOf(x.Ver))[0] {
				k = at
				break
			}
		}
		all = append(all, k+" "+why)
	}
	slices.Sort(all)
	return strings.Join(all, ",")
}

func (d *disk) lacks() string {
	d.s.pairs.mu.Lock()
	defer d.s.pairs.mu.Unlock()
	var all []string
	for _, x := range d.s.pairs.lacking {
		for _, x := range x {
			all = append(all, x.at)
		}
	}
	slices.Sort(all)
	return strings.Join(all, ",")
}

// When a film gets another place or name, its small copy goes along, and nothing else.
func TestCopyFollowsFilm(t *testing.T) {
	for _, x := range []struct {
		name  string
		do    func(d *disk)
		after string
	}{
		{"another name", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/W/B 2.mp4")
		}, "B 2.mp4 Proxy/B 2.mov=2"},
		{"another folder", func(d *disk) {
			d.mkdir("/W/New")
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/Proxy/B.mov", d.add("/W/B.mp4", "222"))
			d.move("/W/A.mp4", "/W/New/A.mp4")
		}, "B.mp4 New/A.mp4 New/Proxy/A.mov=2 Proxy/B.mov=3"},
		{"only other capitals", func(d *disk) {
			d.add("/W/PROXY/a.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/W/a.MP4")
			d.move("/W/a.MP4", "/W/B.MP4")
		}, "B.MP4 PROXY/B.mov=2"},
		{"only another ending", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/W/A.m4v")
		}, "A.m4v Proxy/A.mov=2"},
		{"two films change names", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/Proxy/B.mov", d.add("/W/B.mp4", "222"))
			d.move("/W/A.mp4", "/W/C.mp4")
			d.move("/W/B.mp4", "/W/A.mp4")
			d.move("/W/C.mp4", "/W/B.mp4")
		}, "A.mp4 B.mp4 Proxy/A.mov=3 Proxy/B.mov=2"},
		{"a program counts them anew", func(d *disk) {
			for i := range 5 {
				d.add(fmt.Sprintf("/W/Proxy/%d.mov", i), d.add(fmt.Sprintf("/W/%d.mp4", i), strings.Repeat("1", i+1)))
			}
			for i := 4; i >= 0; i-- {
				d.move(fmt.Sprintf("/W/%d.mp4", i), fmt.Sprintf("/W/%d.mp4", i+1))
			}
		}, "1.mp4 2.mp4 3.mp4 4.mp4 5.mp4 Proxy/1.mov=1 Proxy/2.mov=2 Proxy/3.mov=3 Proxy/4.mov=4 Proxy/5.mov=5"},
		{"in place of another film", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/Proxy/B.mov", d.add("/W/B.mp4", "222"))
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 Proxy/B.mov=2"},
		{"another film has the name, but for the ending", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/Proxy/B.mov", d.add("/W/B.mov", "222"))
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mov B.mp4 Proxy/A.mov=2 Proxy/B.mov=3"},
		{"somebody else has made it", func(d *disk) {
			d.add("/W/A.mp4", "11")
			d.add("/W/Proxy/A.mov", "their own")
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 Proxy/A.mov"},
		{"the owner has put it there", func(d *disk) {
			d.write("W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 Proxy/A.mov=2"},
		{"somebody's own copy is in the new place", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/Proxy/B.mp4", "their own")
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 Proxy/A.mov=2 Proxy/B.mp4"},
		{"the right one is there already", func(d *disk) {
			c := d.add("/W/A.mp4", "11")
			d.add("/W/Proxy/A.mov", c)
			d.add("/W/Proxy/B.mov", c)
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 Proxy/A.mov=2 Proxy/B.mov=2"},
		{"one for it is on its way to the new place", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.must("", "POST", "/v1/new?size=9&id="+NewID(20)+"&p=/W/Proxy/B.mov", nil, nil)
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 Proxy/A.mov=2"},
		{"one with another ending is", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.must("", "POST", "/v1/new?size=9&id="+NewID(20)+"&p=/W/Proxy/B.mp4", nil, nil)
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 Proxy/A.mov=2"},
		{"the owner's film has the name, but for the ending", func(d *disk) {
			d.write("W/B.mxf", "the owner's")
			at := time.UnixMilli(then)
			os.Chtimes(filepath.Join(d.dir, "W/B.mxf"), at, at)
			d.add("/W/Proxy/B.mov", small(films.ID{Size: 11, MTime: then}, ""))
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 B.mxf Proxy/A.mov=2 Proxy/B.mov=11"},
		{"one that somebody has moved is in the new place", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/Proxy/C.mov", d.add("/W/C.mp4", "333"))
			d.move("/W/Proxy/C.mov", "/W/Proxy/B.mov")
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 C.mp4 Proxy/B.mov=2"},
		{"a second one of another film is in the new place", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			c := d.add("/W/C.mp4", "333")
			d.add("/W/Proxy/C.mov", c)
			d.add("/W/Proxy/B.mov", c)
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 C.mp4 Proxy/B.mov=2 Proxy/C.mov=3"},
		{"it is still on its way, and no film any more", func(d *disk) {
			id := NewID(20)
			d.must("", "POST", "/v1/new?size=9&id="+id+"&p=/W/A.mp4", nil, nil)
			d.add("/W/Proxy/A.mov", small(films.ID{Size: 9, MTime: then}, id))
			d.must("", "POST", "/v1/move?v=*"+id+"&p=/W/A.mp4&to=/W/x/A.bak", nil, nil)
		}, "Proxy/A.mov=9"},
		{"it is still on its way, and gets another name", func(d *disk) {
			id := NewID(20)
			d.must("", "POST", "/v1/new?size=9&id="+id+"&p=/W/A.mp4", nil, nil)
			d.add("/W/Proxy/A.mov", small(films.ID{Size: 9, MTime: then}, id))
			d.must("", "POST", "/v1/move?v=*"+id+"&p=/W/A.mp4&to=/W/B.mp4", nil, nil)
		}, "Proxy/B.mov=9"},
		{"into the bin", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/$RECYCLE.BIN/$RABCDEF.mp4")
		}, "Proxy/A.mov=2"},
		{"out of the bin, to another place", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/$RECYCLE.BIN/$RABCDEF.mp4")
			d.settle()
			d.move("/$RECYCLE.BIN/$RABCDEF.mp4", "/W/x/A.mp4")
		}, "x/A.mp4 x/Proxy/A.mov=2"},
		{"it is no film any more", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/W/A.bak")
		}, "A.bak Proxy/A.mov=2"},
		{"the whole folder", func(d *disk) {
			d.mkdir("/W/Old")
			d.mkdir("/W/Old/Proxy")
			d.add("/W/Old/Proxy/A.mov", d.add("/W/Old/A.mp4", "11"))
			d.move("/W/Old", "/W/New")
		}, "New/A.mp4 New/Proxy/A.mov=2"},
		{"the folder with the small copies too, first", func(d *disk) {
			d.mkdir("/W/New")
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/Proxy", "/W/New/Proxy")
			d.settle()
			d.move("/W/A.mp4", "/W/New/A.mp4")
		}, "New/A.mp4 New/Proxy/A.mov=2"},
		{"the folder with the small copies too, last", func(d *disk) {
			d.mkdir("/W/New")
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/W/New/A.mp4")
			d.move("/W/Proxy", "/W/New/Proxy")
		}, "New/A.mp4 New/Proxy/A.mov=2"},
		{"a program gives both another name", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/W/B.mp4")
			d.move("/W/Proxy/A.mov", "/W/Proxy/B.mov")
		}, "B.mp4 Proxy/B.mov=2"},
		{"there is a file with the name of the folder", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.write("W/Neu/Proxy", "a file")
			d.move("/W/A.mp4", "/W/Neu/A.mp4")
		}, "Neu/A.mp4 Neu/Proxy Proxy/A.mov=2"},
		{"it was moved while the small copy was on its way", func(d *disk) {
			c := d.add("/W/A.mp4", "11")
			d.move("/W/A.mp4", "/W/x/B.mp4")
			d.add("/W/Proxy/A.mov", c)
		}, "x/B.mp4 x/Proxy/B.mov=2"},
		{"the folder was, and the app has made it once more", func(d *disk) {
			d.mkdir("/W/Old")
			c := d.add("/W/Old/A.mp4", "11")
			d.move("/W/Old", "/W/New")
			d.mkdir("/W/Old")
			d.mkdir("/W/Old/Proxy")
			d.add("/W/Old/Proxy/A.mov", c)
		}, "New/A.mp4 New/Proxy/A.mov=2"},
		{"a new film gets its old name and a small copy, before the box has looked", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/W/B.mp4")
			c := d.add("/W/A.mp4", "333")
			d.handsOn("/W/Proxy/A.mov")
			d.add("/W/Proxy/A.mov", c)
		}, "A.mp4 B.mp4 Proxy/A.mov=3 Proxy/B.mov=2"},
		{"and it is in another folder by now", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/W/x/A.mp4")
			c := d.add("/W/A.mp4", "333")
			d.handsOn("/W/Proxy/A.mov")
			d.add("/W/Proxy/A.mov", c)
		}, "A.mp4 Proxy/A.mov=3 x/A.mp4 x/Proxy/A.mov=2"},
		{"but it has another small copy there", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/W/B.mp4")
			d.add("/W/Proxy/B.mov", "their own")
			c := d.add("/W/A.mp4", "333")
			d.makeWay("/W/Proxy/A.mov")
			d.add("/W/Proxy/A.mov", c)
		}, "A.mp4 B.mp4 Proxy/A.mov=3 Proxy/B.mov"},
		{"but somebody has taken that away from it", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.mkdir("/W/x/Proxy")
			d.move("/W/Proxy/A.mov", "/W/x/Proxy/C.mov")
			c := d.add("/W/x/C.mp4", "333")
			d.makeWay("/W/x/Proxy/C.mov")
			d.add("/W/x/Proxy/C.mov", c)
		}, "A.mp4 x/C.mp4 x/Proxy/C.mov=3"},
		{"our app makes a better one of the same film", func(d *disk) {
			c := d.add("/W/A.mp4", "11")
			d.add("/W/Proxy/A.mov", c)
			d.makeWay("/W/Proxy/A.mov")
			d.add("/W/Proxy/A.mov", c)
		}, "A.mp4 Proxy/A.mov=2"},
		{"our app means one that was there before", func(d *disk) {
			c := d.add("/W/A.mp4", "11")
			d.add("/W/Proxy/A.mov", c)
			was := d.stat("/W/Proxy/A.mov").Ver
			d.replace("/W/Proxy/A.mov", c)
			d.mkdir("/W/x/Proxy")
			d.move("/W/A.mp4", "/W/x/A.mp4")
			d.must(wire.Changed, "POST", "/v1/remove?newer=1&p=/W/Proxy/A.mov&v="+was, nil, nil)
			if !d.there("W/Proxy/A.mov") {
				d.t.Error("it has gone at once")
			}
		}, "x/A.mp4 x/Proxy/A.mov=2"},
		{"two cameras began in the same second", func(d *disk) {
			d.add("/W/Proxy/CAM1.mov", d.add("/W/CAM1.mxf", "11"))
			d.add("/W/CAM2.mxf", "22")
			d.remove("/W/CAM1.mxf")
		}, "CAM2.mxf Proxy/CAM1.mov=2"},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			d := newDisk(t)
			for _, p := range []string{"/W", "/W/x", "/W/Proxy"} {
				d.mkdir(p)
			}
			if strings.Contains(x.after, "PROXY") {
				d.must("", "POST", "/v1/move?p=/W/Proxy&to=/W/PROXY", nil, nil)
			}
			x.do(d)
			d.settle()
			if got := d.tree("W"); got != x.after {
				t.Errorf("there is now %q, want %q", got, x.after)
			}
			d.same("Footage/Day 1/A001.mov", "the owner's film")
			d.restart()
			d.settle()
			if got := d.tree("W"); got != x.after {
				t.Errorf("after a restart there is %q, want %q", got, x.after)
			}
		})
	}
}

// A small copy that shows an older version of its film goes aside, but only if it is
// certain that it does.
func TestCopyOutdated(t *testing.T) {
	for _, x := range []struct {
		name  string
		do    func(d *disk)
		after string
		lacks string
	}{
		{"the film was replaced", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.replace("/W/A.mp4", "222")
		}, "A.mp4", "W/A.mp4"},
		{"by one that is still on its way", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.must("", "POST", "/v1/new?size=9&replace=1&base="+d.stat("/W/A.mp4").Ver+"&id="+NewID(20)+"&p=/W/A.mp4", nil, nil)
		}, "A.mp4 Proxy/A.mov=2", ""},
		{"it has none, and a newer one is on its way", func(d *disk) {
			d.add("/W/A.mp4", "11")
			d.must("", "POST", "/v1/new?size=9&replace=1&base="+d.stat("/W/A.mp4").Ver+"&id="+NewID(20)+"&p=/W/A.mp4", nil, nil)
		}, "A.mp4", ""},
		{"the copy of the newer one is there already, and does not name it", func(d *disk) {
			d.add("/W/A.mp4", "11")
			d.must("", "POST", "/v1/new?size=9&replace=1&base="+d.stat("/W/A.mp4").Ver+"&id="+NewID(20)+"&p=/W/A.mp4", nil, nil)
			d.add("/W/Proxy/A.mov", small(films.ID{Size: 9, MTime: then}, ""))
		}, "A.mp4 Proxy/A.mov=9", ""},
		{"and names an upload that has begun again under another name", func(d *disk) {
			d.add("/W/A.mp4", "11")
			first, begin := NewID(20), "/v1/new?size=9&replace=1&base="+d.stat("/W/A.mp4").Ver+"&p=/W/A.mp4&id="
			d.must("", "POST", begin+first, nil, nil)
			d.add("/W/Proxy/A.mov", small(films.ID{Size: 9, MTime: then}, first))
			d.must("", "DELETE", "/v1/new/"+first, nil, nil)
			d.must("", "POST", begin+NewID(20), nil, nil)
		}, "A.mp4 Proxy/A.mov=9", ""},
		{"a program has changed a few bytes", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.change("/W/A.mp4", 1, "two")
			d.change("/W/A.mp4", 2, "and once more")
		}, "A.mp4 Proxy/A.mov=2", "W/A.mp4"},
		{"and beside it is a duplicate of before", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/copy.mp4", "11")
			d.change("/W/A.mp4", 1, "two")
		}, "A.mp4 Proxy/A.mov=2 copy.mp4", "W/A.mp4,W/copy.mp4"},
		{"a few bytes, then there is a new one, and then a few more", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			c := d.change("/W/A.mp4", 1, "two")
			d.makeWay("/W/Proxy/A.mov")
			d.add("/W/Proxy/A.mov", c)
			d.change("/W/A.mp4", 1, "three")
			d.change("/W/A.mp4", 1, "another")
		}, "A.mp4 Proxy/A.mov=4", "W/A.mp4"},
		{"a few bytes were changed, and the copy of another film would like its place", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/Proxy/B.mov", d.add("/W/B.mxf", "333"))
			d.change("/W/A.mp4", 1, "two")
			d.move("/W/B.mxf", "/W/A.mxf")
		}, "A.mp4 A.mxf Proxy/A.mov=2 Proxy/B.mov=3", "W/A.mp4"},
		{"and there is a better one", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			c := d.change("/W/A.mp4", 1, "two")
			d.makeWay("/W/Proxy/A.mov")
			d.add("/W/Proxy/A.mov", c)
		}, "A.mp4 Proxy/A.mov=4", ""},
		{"a program has changed it and nothing is left", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.change("/W/A.mp4", 0, "all of it")
		}, "A.mp4", "W/A.mp4"},
		{"a program has written all of it anew, in the same file", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.writeFrom("/W/A.mp4", 2, 0, "all of it")
		}, "A.mp4", "W/A.mp4"},
		{"a few bytes were changed, but it is another film's", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/A.mxf", "333")
			d.change("/W/A.mxf", 1, "two")
			d.change("/W/A.mp4", 1, "three")
		}, "A.mp4 A.mxf Proxy/A.mov=2", "W/A.mp4"},
		{"the film got another time", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.must("", "POST", fmt.Sprint("/v1/time?p=/W/A.mp4&mtime=", then+5000), nil, nil)
		}, "A.mp4 Proxy/A.mov=2", "W/A.mp4"},
		{"only a little, as some disks do", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.must("", "POST", fmt.Sprint("/v1/time?p=/W/A.mp4&mtime=", then+1500), nil, nil)
		}, "A.mp4 Proxy/A.mov=2", ""},
		{"nobody has made one, and our program cannot", func(d *disk) {
			d.add("/W/A.braw", "11")
			d.add("/W/notes.txt", "text")
		}, "A.braw notes.txt", ""},
		{"by one that we have not heard of", func(d *disk) {
			d.add("/W/A.mp4", "11")
			d.add("/W/Proxy/A.mov", small(films.ID{Size: 3, MTime: then}, NewID(20)))
		}, "A.mp4 Proxy/A.mov=3", ""},
		{"we should have heard of it since", func(d *disk) {
			d.add("/W/A.mp4", "11")
			d.add("/W/Proxy/A.mov", small(films.ID{Size: 3, MTime: then}, NewID(20)))
			d.earlier("W/Proxy/A.mov", 25*time.Hour)
		}, "A.mp4", "W/A.mp4"},
		{"the owner has replaced it", func(d *disk) {
			d.write("W/A.mp4", "the owner's")
			d.add("/W/Proxy/A.mov", small(films.ID{Size: 3, MTime: then}, ""))
		}, "A.mp4 Proxy/A.mov=3", "W/A.mp4"},
		{"a program has changed a few bytes, and an older app has made the copy", func(d *disk) {
			d.add("/W/A.mp4", "11")
			d.add("/W/Proxy/A.mov", small(films.ID{Size: 2, MTime: then}, ""))
			d.change("/W/A.mp4", 1, "two")
		}, "A.mp4 Proxy/A.mov=2", "W/A.mp4"},
		{"an older app has made the copy, and then the film was replaced", func(d *disk) {
			d.add("/W/A.mp4", movie(2, 4e6))
			d.add("/W/Proxy/A.mov", older(4e6, 2))
			d.earlier("W/Proxy/A.mov", 25*time.Hour)
			d.replace("/W/A.mp4", movie(4, 7e6))
		}, "A.mp4", "W/A.mp4"},
		{"today", func(d *disk) {
			d.add("/W/A.mp4", movie(2, 4e6))
			d.add("/W/Proxy/A.mov", older(4e6, 2))
			d.replace("/W/A.mp4", movie(4, 7e6))
		}, "A.mp4 Proxy/A.mov=4000000", ""},
		{"by one that is as long", func(d *disk) {
			d.add("/W/A.mp4", movie(2, 4e6))
			d.add("/W/Proxy/A.mov", older(4e6, 2))
			d.earlier("W/Proxy/A.mov", 25*time.Hour)
			d.replace("/W/A.mp4", movie(2, 5e6))
		}, "A.mp4 Proxy/A.mov=4000000", "W/A.mp4"},
		{"by one that does not say how long it is", func(d *disk) {
			d.add("/W/A.mp4", movie(2, 4e6))
			d.add("/W/Proxy/A.mov", older(4e6, 2))
			d.earlier("W/Proxy/A.mov", 25*time.Hour)
			d.replace("/W/A.mp4", "333")
		}, "A.mp4 Proxy/A.mov=4000000", "W/A.mp4"},
		{"and the copy does not say it either", func(d *disk) {
			d.add("/W/A.mp4", movie(2, 4e6))
			d.add("/W/Proxy/A.mov", small(films.ID{Size: 4e6, MTime: then}, ""))
			d.earlier("W/Proxy/A.mov", 25*time.Hour)
			d.replace("/W/A.mp4", movie(4, 7e6))
		}, "A.mp4 Proxy/A.mov=4000000", "W/A.mp4"},
		{"a program has changed a few bytes of a long film", func(d *disk) {
			d.add("/W/A.mp4", movie(2, 4e6))
			d.add("/W/Proxy/A.mov", older(4e6, 2))
			d.earlier("W/Proxy/A.mov", 25*time.Hour)
			d.change("/W/A.mp4", 39e5, "and a few more bytes")
		}, "A.mp4 Proxy/A.mov=4000000", "W/A.mp4"},
		{"the film of an older copy is in another folder, and the next one has its name", func(d *disk) {
			d.add("/W/A.mp4", movie(2, 4e6))
			d.add("/W/Proxy/A.mov", older(4e6, 2))
			d.earlier("W/Proxy/A.mov", 25*time.Hour)
			d.mkdir("/X")
			d.move("/W/A.mp4", "/X/A.mp4")
			d.add("/W/A.mp4", movie(4, 7e6))
		}, "A.mp4", "W/A.mp4,X/A.mp4"},
		{"the owner has put the next card there", func(d *disk) {
			card := func(text string) {
				d.write("W/A.mp4", text)
				at := time.UnixMilli(then)
				if err := os.Chtimes(filepath.Join(d.dir, "W/A.mp4"), at, at); err != nil {
					d.t.Fatal(err)
				}
			}
			card(movie(2, 4e6))
			d.add("/W/Proxy/A.mov", older(4e6, 2))
			d.earlier("W/Proxy/A.mov", 25*time.Hour)
			d.settle()
			if got := d.tree("W"); got != "A.mp4 Proxy/A.mov=4000000" {
				d.t.Errorf("before that: %s", got)
			}
			card(movie(4, 7e6))
			d.walk()
		}, "A.mp4", "W/A.mp4"},
		{"and the film gets another place", func(d *disk) {
			d.add("/W/A.mp4", "11")
			d.add("/W/Proxy/A.mov", small(films.ID{Size: 2, MTime: then}, ""))
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 Proxy/A.mov=2", "W/B.mp4"},
		{"a few bytes were changed, and where it goes an older app has left the right one", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.change("/W/A.mp4", 1, "two")
			d.add("/W/Proxy/B.mov", small(films.ID{Size: 4, MTime: then}, ""))
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 Proxy/A.mov=2 Proxy/B.mov=4", ""},
		{"and a film with its own copy comes there", func(d *disk) {
			d.add("/W/A.mp4", "11")
			d.add("/W/Proxy/A.mov", small(films.ID{Size: 2, MTime: then}, ""))
			d.add("/W/Proxy/B.mov", d.add("/W/B.mp4", "333"))
			d.move("/W/B.mp4", "/W/A.mp4")
		}, "A.mp4 Proxy/A.mov=3", ""},
		{"an older app has made the copies, and somebody has counted the films anew", func(d *disk) {
			d.add("/W/1.mp4", "11")
			d.add("/W/2.mp4", "222")
			d.add("/W/Proxy/1.mov", small(films.ID{Size: 2, MTime: then}, ""))
			d.add("/W/Proxy/2.mov", small(films.ID{Size: 3, MTime: then}, ""))
			d.move("/W/2.mp4", "/W/3.mp4")
			d.move("/W/1.mp4", "/W/2.mp4")
		}, "2.mp4 3.mp4 Proxy/1.mov=2", "W/2.mp4,W/3.mp4"},
		{"or two of them have changed names", func(d *disk) {
			d.add("/W/1.mp4", "11")
			d.add("/W/2.mp4", "222")
			d.add("/W/Proxy/1.mov", small(films.ID{Size: 2, MTime: then}, ""))
			d.add("/W/Proxy/2.mov", small(films.ID{Size: 3, MTime: then}, ""))
			d.move("/W/2.mp4", "/W/x/2.mp4")
			d.move("/W/1.mp4", "/W/2.mp4")
			d.move("/W/x/2.mp4", "/W/1.mp4")
		}, "1.mp4 2.mp4", "W/1.mp4,W/2.mp4"},
		{"or there are two films of this name, and it shows one of them", func(d *disk) {
			d.add("/W/1.mp4", "11")
			d.add("/W/1.mxf", "222")
			d.add("/W/copy.mp4", "11")
			d.add("/W/Proxy/1.mov", small(films.ID{Size: 2, MTime: then}, ""))
		}, "1.mp4 1.mxf Proxy/1.mov=2 copy.mp4", "W/copy.mp4"},
		{"somebody else has made the copy", func(d *disk) {
			d.add("/W/A.mp4", "11")
			d.add("/W/Proxy/A.mov", "their own")
			d.replace("/W/A.mp4", "222")
		}, "A.mp4 Proxy/A.mov", ""},
		{"the owner has put the copy there", func(d *disk) {
			d.write("W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.replace("/W/A.mp4", "222")
		}, "A.mp4 Proxy/A.mov=2", ""},
		{"it shows the other film with this name", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/A.mxf", "222")
		}, "A.mp4 A.mxf Proxy/A.mov=2", ""},
		{"and that one goes", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/A.mxf", "222")
			d.remove("/W/A.mp4")
		}, "A.mxf", "W/A.mxf"},
		{"another film got the name, and the first another place", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.move("/W/A.mp4", "/W/x/A.mp4")
			d.add("/W/A.mp4", "222")
		}, "A.mp4 x/A.mp4 x/Proxy/A.mov=2", "W/A.mp4"},
		{"its film has one in the new place", func(d *disk) {
			c := d.add("/W/A.mp4", "11")
			d.add("/W/Proxy/A.mov", c)
			d.move("/W/A.mp4", "/W/x/A.mp4")
			d.mkdir("/W/x/Proxy")
			d.add("/W/x/Proxy/A.mov", c)
			d.add("/W/A.mp4", "222")
		}, "A.mp4 x/A.mp4 x/Proxy/A.mov=2", "W/A.mp4"},
		{"an outdated one is where another belongs", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/Proxy/B.mov", d.add("/W/B.mp4", "222"))
			d.replace("/W/B.mp4", "3333")
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 Proxy/B.mov=2", ""},
		{"it is still right for the film that is there, until another one with its own copy has arrived", func(d *disk) {
			d.add("/W/Proxy/B.mov", d.add("/W/B.mp4", "333"))
			id := NewID(20)
			d.must("", "POST", "/v1/new?size=2&p=/W/A.mp4&id="+id, nil, nil)
			d.add("/W/Proxy/A.mov", small(films.ID{Size: 2, MTime: then}, id))
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "B.mp4 Proxy/A.mov=2 Proxy/B.mov=3", ""},
		{"no film has its name", func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.remove("/W/A.mp4")
		}, "Proxy/A.mov=2", ""},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			d := newDisk(t)
			for _, p := range []string{"/W", "/W/x", "/W/Proxy"} {
				d.mkdir(p)
			}
			x.do(d)
			d.settle()
			if got := d.tree("W"); got != x.after {
				t.Errorf("there is now %q, want %q", got, x.after)
			}
			if got := d.lacks(); got != strings.Trim("Footage/Day 1/A001.mov,"+x.lacks, ",") {
				t.Errorf("without a small copy are %q, want also %q", got, x.lacks)
			}
		})
	}
}

// Two cameras can write films of the same size in the same second. A small copy that says
// it was made of a film then counts more than one that only could be.
func TestCopyOfTwins(t *testing.T) {
	for _, x := range []struct {
		name  string
		do    func(d *disk)
		after string
		lacks string
	}{
		{"they change names", func(d *disk) {
			d.move("/W/A.mp4", "/W/x.mp4")
			d.move("/W/B.mp4", "/W/A.mp4")
			d.move("/W/x.mp4", "/W/B.mp4")
		}, "W/A.mp4 own, W/B.mp4 own", ""},
		{"they change names, and one has none on purpose", func(d *disk) {
			d.remove("/W/Proxy/B.mov")
			d.move("/W/A.mp4", "/W/x.mp4")
			d.move("/W/B.mp4", "/W/A.mp4")
			d.move("/W/x.mp4", "/W/B.mp4")
		}, "W/A.mp4 none, W/B.mp4 own", ""},
		{"one goes, and the other gets its name", func(d *disk) {
			d.remove("/W/A.mp4")
			d.move("/W/B.mp4", "/W/A.mp4")
		}, "W/A.mp4 own", ""},
		{"one takes the place of the other", func(d *disk) { d.move("/W/B.mp4", "/W/A.mp4") }, "W/A.mp4 own", ""},
		{"one goes, and the others are counted anew", func(d *disk) {
			d.add("/W/Proxy/C.mov", d.add("/W/C.mp4", "33"))
			d.remove("/W/A.mp4")
			d.move("/W/B.mp4", "/W/A.mp4")
			d.move("/W/C.mp4", "/W/B.mp4")
		}, "W/A.mp4 own, W/B.mp4 own", ""},
		{"they change folders", func(d *disk) {
			d.mkdir("/V/Proxy")
			d.add("/V/Proxy/A.mov", d.add("/V/A.mp4", "33"))
			d.move("/V/A.mp4", "/V/x.mp4")
			d.move("/W/A.mp4", "/V/A.mp4")
			d.move("/V/x.mp4", "/W/A.mp4")
		}, "V/A.mp4 own, W/A.mp4 own, W/B.mp4 own", ""},
		{"somebody has copied the folder", func(d *disk) { d.twice() }, "V/A.mp4 of W/A.mp4, V/B.mp4 of W/B.mp4, W/A.mp4 own, W/B.mp4 own", ""},
		{"and then moves the first films", func(d *disk) {
			d.twice()
			d.settle()
			d.move("/W/A.mp4", "/W/C.mp4")
			d.move("/W/B.mp4", "/B.mp4")
			d.look("W") // where something has changed comes first
		}, "B.mp4 own, V/A.mp4 of W/C.mp4, V/B.mp4 of B.mp4, W/C.mp4 own", ""},
		{"and deletes the first small copies", func(d *disk) {
			d.twice()
			d.move("/W/Proxy", "/$RECYCLE.BIN/$RP")
		}, "V/A.mp4 of W/A.mp4, V/B.mp4 of W/B.mp4, W/A.mp4 none, W/B.mp4 none", ""},
		{"and deletes the first films", func(d *disk) {
			d.twice()
			d.move("/W", "/$RECYCLE.BIN/$RW")
		}, "V/A.mp4 of one in a bin, V/B.mp4 of one in a bin", ""},
		{"and one of the second films gets a new small copy", func(d *disk) {
			d.twice()
			d.add("/V/Proxy/new.mov", small(films.ID{Size: 2, MTime: then}, wire.UploadOf(d.stat("/V/A.mp4").Ver)))
		}, "V/A.mp4 own, V/B.mp4 of W/B.mp4, W/A.mp4 own, W/B.mp4 own", ""},
		{"somebody else has made the one of the first film", func(d *disk) {
			c := small(films.ID{Size: 2, MTime: then}, wire.UploadOf(d.stat("/W/A.mp4").Ver))
			d.remove("/W/Proxy/A.mov")
			d.add("/W/Proxy/A.mov", "their own")
			d.mkdir("/V/Proxy")
			d.add("/V/A.mp4", "33")
			d.add("/V/Proxy/A.mov", c)
		}, "V/A.mp4 of W/A.mp4, W/A.mp4 theirs, W/B.mp4 own", ""},
		{"only the first film has none", func(d *disk) {
			c := small(films.ID{Size: 2, MTime: then}, wire.UploadOf(d.stat("/W/A.mp4").Ver))
			d.makeWay("/W/Proxy/A.mov")
			d.mkdir("/V/Proxy")
			d.add("/V/A.mp4", "33")
			d.add("/V/Proxy/A.mov", c)
		}, "V/A.mp4 none, W/A.mp4 own, W/B.mp4 own", "V/A.mp4"},
		{"and there is no place for one, because another film has its name", func(d *disk) {
			c := small(films.ID{Size: 2, MTime: then}, wire.UploadOf(d.stat("/W/A.mp4").Ver))
			d.makeWay("/W/Proxy/A.mov")
			d.add("/W/Proxy/A.mov", d.add("/W/A.mxf", "another"))
			d.mkdir("/V/Proxy")
			d.add("/V/A.mp4", "33")
			d.add("/V/Proxy/A.mov", c)
		}, "V/A.mp4 of W/A.mp4, W/A.mp4 of W/A.mxf, W/A.mxf own, W/B.mp4 own", ""},
		{"another one has none on purpose, and gets the small copy of a third that has no place for it", func(d *disk) {
			d.remove("/W/Proxy/A.mov")
			d.mkdir("/V/Proxy")
			d.move("/W/B.mp4", "/V/B.mp4")
			d.add("/V/Proxy/B.mov", d.add("/V/B.mxf", "another"))
			d.move("/W/A.mp4", "/W/B.mp4")
		}, "V/B.mp4 of V/B.mxf, V/B.mxf own, W/B.mp4 of V/B.mp4", ""},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			d := newDisk(t)
			for _, p := range []string{"/W", "/W/Proxy", "/V"} {
				d.mkdir(p)
			}
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/Proxy/B.mov", d.add("/W/B.mp4", "22"))
			x.do(d)
			for _, when := range []string{"then", "after a restart"} {
				d.settle()
				if got := d.whose(); got != x.after {
					t.Errorf("%s: %s, want %s (%s)", when, got, x.after, d.tree(""))
				}
				if got := d.none(); got != "" && !strings.Contains(x.after, "none") {
					t.Errorf("%s: no small copy is wanted for %s, but it has one", when, got)
				}
				if got := d.lacks(); got != strings.Trim("Footage/Day 1/A001.mov,"+x.lacks, ",") && x.lacks != "V/A.mp4" || !strings.Contains(got, x.lacks) {
					t.Errorf("%s: without a small copy are %q, want also %q", when, got, x.lacks)
				}
				d.restart()
			}
		})
	}
}

// Two films have changed names. When the box has moved one small copy out of the way,
// somebody deletes the film of that.
func TestCopyGoneWhileAway(t *testing.T) {
	d := newDisk(t)
	d.mkdir("/W")
	d.mkdir("/W/Proxy")
	d.add("/W/A.mp4", "11")
	d.add("/W/Proxy/A"+away+".mov", d.add("/W/B.mp4", "222"))
	d.remove("/W/B.mp4")
	d.add("/W/Proxy/C.mov", d.add("/W/C.mp4", "4444"))
	d.remove("/W/C.mp4")
	d.settle()
	if got := d.tree("W"); got != "A.mp4 Proxy/C.mov=4" {
		t.Errorf("there is now %s", got) // people keep the one of C, but nobody has given the other one this name
	}
}

// twice copies the folder W to V, as people do: with the small copies.
func (d *disk) twice() {
	d.t.Helper()
	d.mkdir("/V/Proxy")
	for _, n := range []string{"A", "B"} {
		c := small(films.ID{Size: 2, MTime: then}, wire.UploadOf(d.stat("/W/"+n+".mp4").Ver))
		d.add("/V/"+n+".mp4", "33")
		d.add("/V/Proxy/"+n+".mov", c)
	}
}

// whose says of each film which one the small copy beside it was made of.
func (d *disk) whose() string {
	d.t.Helper()
	var all []string
	filepath.WalkDir(d.dir, func(p string, e fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(d.dir, p)
		if rel == own || rel == "Footage" {
			return fs.SkipDir
		}
		f, ok := d.s.filmAt(rel)
		if !ok {
			return nil
		}
		is := "none"
		if _, copies, _ := d.s.copiesFor(rel); len(copies) > 0 {
			c := copies[0]
			switch at := d.s.notes.find(c.upload); {
			case c.names(f):
				is = "own"
			case !c.ours:
				is = "theirs"
			case inBin(at):
				is = "of one in a bin"
			default:
				is = "of " + at
			}
		}
		all = append(all, rel+" "+is)
		return nil
	})
	return strings.Join(all, ", ")
}

// Whatever has the name of a small copy, or of the folder for them, takes that place.
// Otherwise a computer would make a small copy again and again that nobody can put there.
func TestCopyNoPlace(t *testing.T) {
	for _, x := range []struct {
		name  string
		do    func(d *disk) error
		lacks string
	}{
		{"a link to a file", func(d *disk) error { return os.Symlink("../B.mp4", filepath.Join(d.dir, "own/Proxy/A.mov")) }, "own/B.mp4"},
		{"a link to nothing", func(d *disk) error { return os.Symlink("gone", filepath.Join(d.dir, "own/Proxy/A.mov")) }, "own/B.mp4"},
		{"a folder", func(d *disk) error { return os.Mkdir(filepath.Join(d.dir, "own/Proxy/A.mov"), 0o755) }, "own/B.mp4"},
		{"a folder of somebody else", func(d *disk) error { d.mkdir("/own/Proxy/A.mov"); return nil }, "own/B.mp4"},
		{"the folder is a file", func(d *disk) error { return d.instead("a file") }, ""},
		{"the folder is a link", func(d *disk) error { return d.instead("") }, ""},
		{"there is a folder, and a file with other capitals", func(d *disk) error {
			d.write("own/PROXY", "a file")
			return nil
		}, "own/A.mp4,own/B.mp4"},
	} {
		t.Run(x.name, func(t *testing.T) {
			d := newDisk(t)
			d.write("own/A.mp4", "11")
			d.write("own/B.mp4", "222")
			d.write("own/Proxy/about.txt", "text")
			if err := x.do(d); err != nil {
				t.Skip(err)
			}
			d.settle()
			if got := d.lacks(); got != strings.Trim("Footage/Day 1/A001.mov,"+x.lacks, ",") {
				t.Errorf("without a small copy are %q, want also %q", got, x.lacks)
			}
			for i, p := range []string{"own/A.mp4", "own/B.mp4"} { // it looks once more before it names one
				f, ok := d.s.filmAt(p)
				if got, want := d.s.needs(f), strings.Contains(x.lacks, p); !ok || got != want {
					t.Errorf("film %d needs one: %v, want %v", i, got, want)
				}
			}
		})
	}
}

// instead puts a file with this text where the folder for small copies was, or a link to
// that folder.
func (d *disk) instead(text string) error {
	at := filepath.Join(d.dir, "own/Proxy")
	if err := os.Rename(at, at+" elsewhere"); err != nil {
		return err
	}
	if text == "" {
		return os.Symlink("Proxy elsewhere", at)
	}
	return os.WriteFile(at, []byte(text), 0o644)
}

// Who takes a small copy away does not want one. That holds for this film, wherever it
// goes, until somebody puts one there again.
func TestCopyTaken(t *testing.T) {
	for _, x := range []struct {
		name string
		do   func(d *disk)
		none string
	}{
		{"deleted", func(d *disk) { d.remove("/W/Proxy/A.mov") }, "W/A.mp4 taken"},
		{"deleted, and the film moved", func(d *disk) {
			d.remove("/W/Proxy/A.mov")
			d.move("/W/A.mp4", "/W/x/B.mp4")
		}, "W/x/B.mp4 taken"},
		{"and a program changes parts of the film", func(d *disk) {
			d.remove("/W/Proxy/A.mov")
			d.change("/W/A.mp4", 1, "two")
		}, "W/A.mp4 taken"},
		{"after a program has changed parts of the film", func(d *disk) {
			d.change("/W/A.mp4", 1, "two")
			d.change("/W/A.mp4", 1, "three")
			d.remove("/W/Proxy/A.mov")
		}, "W/A.mp4 taken"},
		{"into the bin", func(d *disk) { d.move("/W/Proxy/A.mov", "/$RECYCLE.BIN/$RA.mov") }, "W/A.mp4 taken"},
		{"and out of it again", func(d *disk) {
			d.move("/W/Proxy/A.mov", "/$RECYCLE.BIN/$RA.mov")
			d.settle()
			d.move("/$RECYCLE.BIN/$RA.mov", "/W/Proxy/A.mov")
		}, ""},
		{"one of before a program has changed parts of the film, and out of the bin again", func(d *disk) {
			d.change("/W/A.mp4", 1, "two")
			d.move("/W/Proxy/A.mov", "/$RECYCLE.BIN/$RA.mov")
			d.settle()
			d.move("/$RECYCLE.BIN/$RA.mov", "/W/Proxy/A.mov")
		}, ""},
		{"by our app, because it has a newer one", func(d *disk) {
			d.change("/W/A.mp4", 1, "two")
			d.makeWay("/W/Proxy/A.mov")
		}, ""},
		{"to another place", func(d *disk) { d.move("/W/Proxy/A.mov", "/W/x/A.mov") }, "W/A.mp4 taken"},
		{"another name", func(d *disk) { d.move("/W/Proxy/A.mov", "/W/Proxy/A old.mov") }, "W/A.mp4 taken"},
		{"the whole folder", func(d *disk) { d.move("/W/Proxy", "/$RECYCLE.BIN/$RP") }, "W/A.mp4 taken,W/B.mp4 taken"},
		{"the whole folder, and in it is more with these names", func(d *disk) {
			for _, n := range []string{"A.xml", "A.txt", "A.jpg", "B.xml", "B.txt", "B.jpg"} {
				d.add("/W/Proxy/"+n, "about it")
			}
			d.move("/W/Proxy", "/$RECYCLE.BIN/$RP")
		}, "W/A.mp4 taken,W/B.mp4 taken"},
		{"the whole folder, with the films in it", func(d *disk) { d.move("/W", "/$RECYCLE.BIN/$RW") }, ""},
		{"the film", func(d *disk) { d.remove("/W/A.mp4") }, ""},
		{"it was replaced, too", func(d *disk) {
			d.remove("/W/Proxy/A.mov")
			d.replace("/W/A.mp4", "4444")
		}, ""},
		{"one of an older film", func(d *disk) {
			d.replace("/W/A.mp4", "4444")
			d.remove("/W/Proxy/A.mov")
		}, ""},
		{"one that somebody else has made", func(d *disk) {
			d.add("/W/C.mp4", "55555")
			d.add("/W/Proxy/C.mov", "their own")
			d.remove("/W/Proxy/C.mov")
		}, "W/C.mp4 taken"},
		{"one of an older app, of nobody knows which film", func(d *disk) {
			d.add("/W/C.mp4", "55555")
			d.add("/W/Proxy/C.mov", small(films.ID{Size: 9, MTime: then}, ""))
			d.remove("/W/Proxy/C.mov")
		}, ""},
		{"one of an older app, of this film", func(d *disk) {
			d.add("/W/C.mp4", "55555")
			d.add("/W/Proxy/C.mov", small(films.ID{Size: 5, MTime: then}, ""))
			d.remove("/W/Proxy/C.mov")
		}, "W/C.mp4 taken"},
		{"the same film was copied to another folder, too", func(d *disk) {
			d.mkdir("/W/x/Proxy")
			c := d.add("/W/x/A.mp4", "11")
			d.add("/W/x/Proxy/A.mov", c)
			d.remove("/W/Proxy/A.mov")
			d.settle()
		}, "W/A.mp4 taken"},
		{"while the film is still on its way", func(d *disk) {
			id := NewID(20)
			d.must("", "POST", "/v1/new?size=2&id="+id+"&p=/W/C.mp4", nil, nil)
			d.add("/W/Proxy/C.mov", small(films.ID{Size: 2, MTime: then}, id))
			d.remove("/W/Proxy/C.mov")
			d.walk()
			d.must("", "PUT", "/v1/new/"+id+"?at=0", []byte("cc"), nil)
			d.must("", "POST", "/v1/new/"+id+"/done?p=/W/C.mp4&size=2&have=2&mtime=1700000000000", nil, nil)
		}, "W/C.mp4 taken"},
		{"the whole folder, while the film is still on its way", func(d *disk) {
			id := NewID(20)
			d.must("", "POST", "/v1/new?size=2&id="+id+"&p=/W/x/C.mp4", nil, nil)
			d.mkdir("/W/x/Proxy")
			d.add("/W/x/Proxy/C.mov", small(films.ID{Size: 2, MTime: then}, id))
			d.move("/W/x/Proxy", "/$RECYCLE.BIN/$RP")
			d.must("", "PUT", "/v1/new/"+id+"?at=0", []byte("cc"), nil)
			d.must("", "POST", "/v1/new/"+id+"/done?p=/W/x/C.mp4&size=2&have=2&mtime=1700000000000", nil, nil)
		}, "W/x/C.mp4 taken"},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			d := newDisk(t)
			for _, p := range []string{"/W", "/W/x", "/W/Proxy"} {
				d.mkdir(p)
			}
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/Proxy/B.mov", d.add("/W/B.mp4", "222"))
			d.settle()
			x.do(d)
			d.restart()
			was := d.tree("")
			d.walk()
			if got := d.none(); got != x.none {
				t.Errorf("no small copy is wanted for %q, want %q", got, x.none)
			}
			if got := d.tree(""); got != was && !strings.Contains(x.name, "older film") {
				t.Errorf("there was %q, and now there is %q", was, got)
			}
			for _, p := range strings.Split(x.none, ",") {
				if p, _, _ = strings.Cut(p, " "); p != "" && strings.Contains(","+d.lacks()+",", ","+p+",") {
					t.Errorf("%s is to get one", p)
				}
			}
		})
	}
}

// Which small copy is looked at first depends on the file system. Here each one is, once.
func TestCopyAnyFirst(t *testing.T) {
	for _, x := range []struct {
		name  string
		first []string
		do    func(d *disk)
		after string
	}{
		{"two films change names", []string{"A", "B"}, func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/Proxy/B.mov", d.add("/W/B.mp4", "222"))
			d.move("/W/A.mp4", "/W/C.mp4")
			d.move("/W/B.mp4", "/W/A.mp4")
			d.move("/W/C.mp4", "/W/B.mp4")
		}, "A.mp4 B.mp4 Proxy/A.mov=3 Proxy/B.mov=2"},
		{"the other one was put away on purpose", []string{"A", "C"}, func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			d.add("/W/Proxy/B.mov", d.add("/W/B.mp4", "222"))
			d.move("/W/Proxy/B.mov", "/W/Proxy/C.mov")
			d.move("/W/A.mp4", "/W/C.mp4")
		}, "B.mp4 C.mp4 Proxy/C.mov=2"},
		{"the film of the other one has one already", []string{"A", "C"}, func(d *disk) {
			d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
			c := d.add("/W/x/B.mp4", "222")
			d.mkdir("/W/x/Proxy")
			d.add("/W/x/Proxy/B.mov", c)
			d.add("/W/Proxy/C.mov", c)
			d.move("/W/A.mp4", "/W/C.mp4")
		}, "C.mp4 Proxy/C.mov=2 x/B.mp4 x/Proxy/B.mov=3"},
	} {
		for _, first := range x.first {
			t.Run(x.name+", "+first+" first", func(t *testing.T) {
				t.Parallel()
				d := newDisk(t)
				for _, p := range []string{"/W", "/W/x", "/W/Proxy"} {
					d.mkdir(p)
				}
				x.do(d)
				p := pairing{s: d.s, todo: map[string]spell{}, left: map[string]time.Time{}}
				if c, ok := d.s.copyAt("W/Proxy/" + first + ".mov"); !ok || !c.ours {
					t.Fatalf("there is no such small copy: %+v", c)
				} else {
					p.astray(c, "", false)
				}
				d.settle()
				if got := d.tree("W"); got != x.after {
					t.Errorf("there is now %q, want %q", got, x.after)
				}
			})
		}
	}
}

func TestPairOf(t *testing.T) {
	for dir, want := range map[string]string{
		"/": ".", "/Proxy": ".", "/V": "V", "/V/Proxy": "V", "/V/proxy": "V", "/V/x/Proxy": "V/x", "/V/Proxy/x": "",
		"/$RECYCLE.BIN": "", "/$Recycle.Bin/$RV/Proxy": "", "/V/Our film.fcpbundle/Media": "",
	} {
		if got := pairOf(dir); got != want {
			t.Errorf("a change in %s is about %q, want %q", dir, got, want)
		}
	}
}

// Programs change parts of a film again and again. That it is to have no small copy stays
// known, and what we note about it does not grow for ever.
func TestCopyManyChanges(t *testing.T) {
	d := newDisk(t)
	d.mkdir("/W")
	d.mkdir("/W/Proxy")
	d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
	d.remove("/W/Proxy/A.mov")
	first := wire.UploadOf(d.s.notes.m["W/A.mp4"].Ver)
	for i := range 2 * mostWas {
		d.change("/W/A.mp4", 1, strings.Repeat("x", i+1))
	}
	d.restart()
	d.walk()
	was := d.s.notes.m["W/A.mp4"].Was
	if len(was) != mostWas || was[0] != first || d.none() != "W/A.mp4 taken" || strings.Contains(d.lacks(), "W/") {
		t.Errorf("it was %d uploads before, the first one %s, want %s; none for %q, and %q lack one", len(was), was[0], first, d.none(), d.lacks())
	}
}

// Films whose small copies somebody has taken away. One of them is moved while the box looks
// at all of the disk, to where it has been already.
func TestCopyTakenAndMoved(t *testing.T) {
	d := newDisk(t)
	for _, n := range []string{"A", "Z"} {
		d.mkdir("/" + n)
		d.mkdir("/" + n + "/Proxy")
		d.add("/"+n+"/Proxy/"+n+".mov", d.add("/"+n+"/"+n+".mp4", "11"+n))
	}
	d.settle()
	d.remove("/A/Proxy/A.mov")
	d.remove("/Z/Proxy/Z.mov")
	moved, want := "", ""
	d.walkWith(func(dir string) {
		if last := map[string]string{"A": "Z", "Z": "A"}[dir]; last != "" && moved == "" { // which one is first depends on the file system
			moved = dir + "/" + last + ".mp4"
			d.move("/"+last+"/"+last+".mp4", "/"+moved)
			want = dir + "/A.mp4 taken," + dir + "/Z.mp4 taken"
		}
	})
	if got := d.none(); got != want {
		t.Errorf("no small copy is wanted for %q, want %q", got, want)
	}
	for _, change := range []bool{false, true} {
		if change {
			d.change("/"+moved, 1, "two")
		}
		d.move("/"+moved, "/$RECYCLE.BIN/$R.mp4")
		if d.walk(); !strings.Contains(d.none(), "R.mp4 taken") {
			t.Errorf("no small copy is wanted for %q, and the film is in the bin", d.none())
		}
		if !change {
			d.move("/$RECYCLE.BIN/$R.mp4", "/"+moved)
		}
	}
	d.remove("/$RECYCLE.BIN/$R.mp4")
	if d.walk(); strings.Contains(d.none(), ",") {
		t.Errorf("no small copy is wanted for %q, but one of the films has gone", d.none())
	}
}

// A folder that nobody but an app has made goes when it is empty. One that somebody has
// given its name stays.
func TestCopyFolderMadeAgain(t *testing.T) {
	for _, x := range []struct {
		name  string
		do    func(d *disk)
		stays bool
	}{
		{"an app has made it", func(d *disk) {}, false},
		{"somebody has given it another name", func(d *disk) { d.move("/W/Old", "/W/x"); d.move("/W/x", "/W/Old") }, true},
		{"that was long ago", func(d *disk) {
			d.s.pairs.mu.Lock()
			d.s.pairs.back["W/Old"] = time.Now().Add(-61 * time.Minute)
			d.s.pairs.mu.Unlock()
		}, true},
		{"there is something in it", func(d *disk) { d.add("/W/Old/notes.txt", "text") }, true},
	} {
		t.Run(x.name, func(t *testing.T) {
			d := newDisk(t)
			d.mkdir("/W")
			d.again("/W/Old")
			d.again("/W/Old/Proxy")
			x.do(d)
			d.s.tidy("W/Old/Proxy")
			if d.there("W/Old/Proxy") || d.there("W/Old") != x.stays || !d.there("W") {
				t.Errorf("there are now: the folder for small copies %v, the one above it %v (want %v), and the next one %v", d.there("W/Old/Proxy"), d.there("W/Old"), x.stays, d.there("W"))
			}
		})
	}
}

// A folder that nobody can read, or notes that nobody can write, are not a reason to forget
// that somebody does not want a small copy.
func TestCopyTakenStays(t *testing.T) {
	d := newDisk(t)
	d.mkdir("/Footage/Day 1/Proxy")
	d.add("/Footage/Day 1/Proxy/A001.mov", "their own")
	d.remove("/Footage/Day 1/Proxy/A001.mov")
	want := d.stat("/Footage/Day 1/A001.mov").Ver + " taken"
	at := filepath.Join(d.dir, "Footage/Day 1")
	if err := os.Chmod(at, 0); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.Chmod(at, 0o755) })
	if _, err := os.ReadDir(at); err != nil { // an administrator can read everything
		if d.walk(); d.none() != want {
			t.Errorf("the folder cannot be read, and then no small copy is wanted for %q, want %q", d.none(), want)
		}
	}
	os.Chmod(at, 0o755)

	new := filepath.Join(d.dir, noneFile+".new")
	if err := os.Mkdir(new, 0o755); err != nil {
		t.Fatal(err)
	}
	d.must("", "POST", "/v1/film?none=5-5&why=light", nil, nil)
	if err := os.Remove(new); err != nil {
		t.Fatal(err)
	}
	d.s.saveNone()
	d.crash()
	d.start()
	if got, want := d.none(), "5-5 light,"+want; got != want {
		t.Errorf("no small copy is wanted for %q, want %q", got, want)
	}

	// What is not true any more is not believed after a restart either.
	d.walk() // there is no film like that
	d.crash()
	d.start()
	if got := d.none(); got != want {
		t.Errorf("no small copy is wanted for %q, want %q", got, want)
	}
	d.add("/Footage/Day 1/Proxy/A001.mov", "their own")
	p := pairing{s: d.s, todo: map[string]spell{"Footage/Day 1": {}}}
	p.step()
	d.crash()
	d.start()
	if got := d.none(); got != "" {
		t.Errorf("no small copy is wanted for %q, but it has one", got)
	}
}

// A folder gets another name at the moment when an app sends a small copy to it.
func TestCopyBringsFolderBack(t *testing.T) {
	hurry(t)
	d := newDisk(t)
	d.mkdir("/W")
	d.mkdir("/W/Old")
	c := d.add("/W/Old/A.mp4", "11")
	d.move("/W/Old", "/W/New")
	d.again("/W/Old")
	d.again("/W/Old/Proxy")
	d.add("/W/Old/Proxy/A.mov", c)
	d.until("the old folder goes", func() bool { return !d.there("W/Old") })
	if got := d.tree("W"); got != "New/A.mp4 New/Proxy/A.mov=2" {
		t.Error(got)
	}

	// Folders that somebody has made stay, but for the one for small copies.
	d.mkdir("/W/Mine")
	d.mkdir("/W/Mine/Proxy")
	d.add("/W/Mine/Proxy/C.mov", d.add("/W/Mine/C.mp4", "333"))
	d.move("/W/Mine/C.mp4", "/W/New/C.mp4")
	d.until("the empty folder goes", func() bool { return !d.there("W/Mine/Proxy") })
	time.Sleep(2 * Pace.Empty)
	if got := d.tree("W"); !d.there("W/Mine") || got != "New/A.mp4 New/C.mp4 New/Proxy/A.mov=2 New/Proxy/C.mov=3" {
		t.Error(got)
	}

	// So do those that are used again meanwhile.
	d.mkdir("/W/Mine/Proxy")
	d.add("/W/Mine/Proxy/D.mov", d.add("/W/Mine/D.mp4", "4444"))
	d.move("/W/Mine/D.mp4", "/W/New/D.mp4")
	d.until("the small copy follows", func() bool { return d.there("W/New/Proxy/D.mov") })
	d.add("/W/Mine/Proxy/notes.txt", "text")
	time.Sleep(3 * Pace.Empty)
	if !d.there("W/Mine/Proxy/notes.txt") {
		t.Error("a folder with something in it went")
	}
}

// Without anybody asking, the box repairs what it hears of, and what was there before.
func TestCopyByItself(t *testing.T) {
	hurry(t)
	d := newDisk(t)
	d.mkdir("/W")
	d.mkdir("/W/Proxy")
	d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
	d.move("/W/A.mp4", "/W/B.mp4")
	d.until("the small copy follows", func() bool { return d.tree("W") == "B.mp4 Proxy/B.mov=2" })
	d.until("the owner's film is found", func() bool { return d.lacks() == "Footage/Day 1/A001.mov" })

	// It waits while somebody is still busy there, but not forever.
	stop := make(chan struct{})
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(Pace.Quiet / 4):
				d.s.tell("W")
			}
		}
	}()
	start := time.Now()
	d.move("/W/B.mp4", "/W/C.mp4")
	d.until("the small copy follows although somebody is busy", func() bool { return d.tree("W") == "C.mp4 Proxy/C.mov=2" })
	if took := time.Since(start); took < Pace.Most/2 {
		t.Errorf("it did not wait: %v", took)
	}
	close(stop)

	d.restart()
	d.until("the owner's film is found again", func() bool { return d.lacks() == "Footage/Day 1/A001.mov" })
}

// People and programs do all of this in any order, and the power goes in between. In the
// end every film has the small copy that was made of it, if nobody has taken that away,
// no copy shows an older version of the film beside it, and nothing is lost. In half of
// them many films are alike, as those of two cameras can be.
func TestCopyAnyOrder(t *testing.T) {
	first, n := 1, 24
	if s := os.Getenv("SEED"); s != "" {
		fmt.Sscanf(s, "%d,%d", &first, &n)
	}
	for seed := first; seed < first+n; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			anyOrder(t, rand.New(rand.NewPCG(uint64(seed), 7)), seed%2 == 0)
		})
	}
}

func anyOrder(t *testing.T, r *rand.Rand, alike bool) {
	d := newDisk(t)
	var story []string
	t.Cleanup(func() {
		if t.Failed() {
			t.Log("\n" + strings.Join(story, "\n"))
		}
	})
	ask := func(what string) bool {
		_, code := d.do("POST", "/v1/"+what, nil, nil)
		story = append(story, what+" "+code)
		return code == ""
	}
	dirs := []string{"", "/x", "/x/y", "/z"}
	for _, p := range dirs[1:] {
		ask("mkdir?p=" + p)
	}
	dir := func() string { return dirs[r.IntN(len(dirs))] }
	stem := func() string { return []string{"A", "B", "C", "a"}[r.IntN(4)] }
	anyFilm := func() string { return dir() + "/" + stem() + []string{".mp4", ".mp4", ".mxf"}[r.IntN(3)] }
	proxy := func(p string) string { return path.Dir(p) + "/Proxy/" + films.Stem(path.Base(p)) + ".mov" }
	some := func(want func(p string) bool) string { // one that is there
		var all []string
		for _, x := range strings.Fields(strings.ReplaceAll(d.tree(""), " Volume Information", "")) {
			if x, _, _ = strings.Cut("/"+x, "="); want(x) && !strings.HasPrefix(x, "/Footage") {
				all = append(all, x)
			}
		}
		if len(all) == 0 {
			return "/nothing.mp4"
		}
		return all[r.IntN(len(all))]
	}
	isCopy := func(p string) bool { return strings.Contains(p, "/Proxy/") }
	isFilm := func(p string) bool { return films.Wanted(p) }
	copies, size := map[string]bool{}, 1 // the small copies we have added, and the length of the last film
	next := func() {
		if size++; alike {
			size = 2 + r.IntN(2)
		}
	}
	send := func(p, text, how string) (id string) {
		id = NewID(20)
		code := d.upload(id, p, text, fmt.Sprint(how, "&mtime=", then))
		story = append(story, fmt.Sprintf("%s is %d long, %s %s %s", p, len(text), id[:4], how, code))
		if code != "" {
			return ""
		}
		return id
	}
	for range 30 + r.IntN(30) {
		p := some(isFilm)
		var there wire.Entry
		switch d.do("GET", "/v1/stat?p="+q(p), nil, &there); r.IntN(17) {
		case 0, 1, 2, 3, 4: // a film, new or in place of another, and mostly also its copy
			p, how := anyFilm(), ""
			if d.do("GET", "/v1/stat?p="+q(p), nil, &there); there.Ver != "" {
				how = "&replace=1&base=" + there.Ver
			}
			next()
			id := send(p, strings.Repeat("x", size), how)
			if id == "" || r.IntN(4) == 0 {
				continue
			}
			if r.IntN(4) == 0 { // it is moved while the copy is made
				to := anyFilm()
				ask("move?p=" + p + "&to=" + to + "&v=*" + id)
			}
			c, at := small(films.ID{Size: int64(size), MTime: then}, id), proxy(p)
			d.do("POST", "/v1/mkdir?back=1&p="+path.Dir(path.Dir(at)), nil, nil)
			d.do("POST", "/v1/mkdir?back=1&p="+path.Dir(at), nil, nil)
			var old wire.Entry
			d.do("GET", "/v1/stat?p="+q(at), nil, &old)
			if send(at, c, "&replace=1&base="+old.Ver) != "" {
				copies[c] = true
			}
		case 5, 6, 7, 8: // a film to another place, also of another
			to := anyFilm()
			var old wire.Entry
			d.do("GET", "/v1/stat?p="+q(to), nil, &old)
			ask("move?replace=1&p=" + p + "&to=" + to + "&v=" + there.Ver + "&over=" + old.Ver)
		case 9:
			ask("remove?p=" + p + "&v=" + there.Ver)
		case 10: // a small copy goes, or gets another place
			p := some(isCopy)
			d.do("GET", "/v1/stat?p="+q(p), nil, &there)
			if r.IntN(2) == 0 {
				ask("move?p=" + p + "&to=" + proxy(anyFilm()) + "&v=" + there.Ver)
			} else {
				ask("move?p=" + p + "&to=/$RECYCLE.BIN/" + NewID(6) + ".mov&v=" + there.Ver)
			}
		case 11: // somebody makes one with another program
			at := proxy(p)
			d.do("POST", "/v1/mkdir?p="+path.Dir(at), nil, nil)
			send(at, "their own", "")
		case 12: // a folder gets another name
			from, to := dirs[1+r.IntN(3)], "/"+string('p'+rune(r.IntN(6)))
			if ask("move?p=" + from + "&to=" + to) {
				for i, x := range dirs {
					if x == from || strings.HasPrefix(x, from+"/") {
						dirs[i] = to + x[len(from):]
					}
				}
			}
		case 13: // the folder with the small copies goes elsewhere
			ask("move?p=" + dir() + "/Proxy&to=" + dir() + "/Proxy")
		case 14:
			story = append(story, "it looks")
			d.settle()
		case 15: // a program changes a few bytes in a film
			if there.Size > 1 {
				next()
				story = append(story, fmt.Sprintf("a program changes %s, then it is %d long", p, size))
				d.change(p, 1, strings.Repeat("y", size-1))
			}
		case 16:
			if r.IntN(2) == 0 {
				story = append(story, "it starts anew")
				d.restart()
			} else {
				story = append(story, "it crashes")
				d.crash()
				d.start()
			}
			if r.IntN(2) == 0 {
				d.walk()
			}
		}
	}
	d.settle()

	// What we have added is still there, or goes aside for a while.
	left := map[string]bool{}
	filepath.WalkDir(d.dir, func(p string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			b, _ := os.ReadFile(p)
			left[string(b)] = true
		}
		return nil
	})
	for c := range copies {
		if !left[c] {
			t.Errorf("a small copy has gone: %q", c)
		}
	}
	d.same("Footage/Day 1/A001.mov", "the owner's film")

	type copied struct {
		at string
		shown
	}
	var all []copied
	var on []film
	var lack []string
	filepath.WalkDir(d.dir, func(p string, e fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(d.dir, p)
		if e.IsDir() && rel == own {
			return fs.SkipDir
		}
		if f, ok := d.s.filmAt(rel); ok {
			on = append(on, f)
		} else if c, ok := d.s.copyAt(rel); ok {
			all = append(all, copied{rel, c.shown})
		}
		return nil
	})
	for _, c := range all {
		if strings.Contains(c.at, away) {
			t.Errorf("%s was only to wait for its turn", c.at)
		}
	}
	for _, f := range on {
		up, belongs := wire.UploadOf(d.stat("/"+f.at).Ver), path.Join(path.Dir(f.at), "Proxy")
		var beside, elsewhere []copied
		for _, c := range all {
			if path.Dir(c.at) == belongs && films.Alike(c.at, f.at) {
				beside = append(beside, c)
			} else if c.ours && c.upload == up && c.id.Same(f.id()) {
				elsewhere = append(elsewhere, c)
			}
		}
		var named []film
		for _, x := range on {
			if path.Dir(x.at) == path.Dir(f.at) && films.Key(x.at) == films.Key(f.at) {
				named = append(named, x)
			}
		}
		right := func(c copied, f film) bool { return !c.ours || c.id.Same(f.id()) }
		old := func(c copied, f film) bool { return c.ours && slices.Contains(f.of, c.upload) }
		place := true
		for _, c := range beside {
			if !slices.ContainsFunc(named, func(x film) bool { return right(c, x) || old(c, x) }) {
				t.Errorf("%s shows none of the films beside it, but %v", c.at, c.shown)
			}
			if slices.ContainsFunc(named, func(x film) bool { return right(c, x) }) || !slices.ContainsFunc(beside, func(c copied) bool { return old(c, f) }) {
				place = false
			}
		}
		why := d.s.pairs.why(f)
		of := func(c copied) bool { // only one of the films with this name can have one
			return !c.ours || slices.ContainsFunc(named, func(x film) bool { return old(c, x) || x.at != f.at && right(c, x) })
		}
		if !slices.ContainsFunc(beside, of) && len(elsewhere) > 0 && why != taken {
			t.Errorf("%s does not have its small copy, although that is there: %s", f.at, elsewhere[0].at)
		}
		others := func(c copied) bool {
			return !old(c, f) && slices.ContainsFunc(named, func(x film) bool { return old(c, x) })
		}
		if slices.ContainsFunc(beside, func(c copied) bool { return right(c, f) && !others(c) }) && why == taken {
			t.Errorf("%s has a small copy, and is to have none", f.at)
		}
		if place && why == "" {
			lack = append(lack, f.at)
		}
	}
	if slices.Sort(lack); d.lacks() != strings.Join(lack, ",") {
		t.Errorf("without a small copy are %q, and we know of %q", lack, d.lacks())
	}
	if t.Failed() {
		t.Log(d.tree(""))
	}
}

// We know where the films are that need a small copy, also when their folder moves.
func TestCopyLacking(t *testing.T) {
	d := newDisk(t)
	for _, p := range []string{"/W", "/W/x", "/W/x/y"} {
		d.mkdir(p)
	}
	d.add("/W/x/A.mp4", "11")
	d.add("/W/x/y/B.mp4", "222")
	d.add("/W/C.mp4", "3333")
	d.settle()
	const owners = "Footage/Day 1/A001.mov,"
	if got := d.lacks(); got != owners+"W/C.mp4,W/x/A.mp4,W/x/y/B.mp4" {
		t.Error(got)
	}
	d.move("/W/x", "/W/z")
	if got := d.lacks(); got != owners+"W/C.mp4,W/z/A.mp4,W/z/y/B.mp4" {
		t.Error(got)
	}
	d.move("/W/z/y", "/$RECYCLE.BIN/$RY")
	if got := d.lacks(); got != owners+"W/C.mp4,W/z/A.mp4" {
		t.Error(got)
	}
	d.move("/W/z", "/W/Proxies") // nobody looks for films there
	p := pairing{s: d.s, todo: map[string]spell{}, left: map[string]time.Time{}}
	if p.hear([]string{"/", "/W", "/W/Proxy", "/W/Proxies", "/W/Proxies/y", "/$RECYCLE.BIN", "/a.fcpbundle/x"}, false); len(p.todo) != 2 {
		t.Errorf("it looks at %v", p.todo)
	}
	if p.hear(nil, true); time.Until(p.next) < Pace.Quiet/2 || time.Until(p.next) > Pace.Quiet {
		t.Errorf("it looks at all of the disk in %v", time.Until(p.next))
	}
}

// The box looks at everything once more before it acts, because others can have been
// faster.
func TestCopyAtTheSameMoment(t *testing.T) {
	d := newDisk(t)
	d.mkdir("/W")
	d.mkdir("/W/Proxy")
	d.add("/W/Proxy/A.mov", d.add("/W/A.mp4", "11"))
	d.move("/W/A.mp4", "/W/B.mp4")
	was, ok := d.s.copyAt("W/Proxy/A.mov")
	if !ok || !was.ours || was.id.Size != 2 {
		t.Fatalf("%+v", was)
	}
	d.replace("/W/Proxy/A.mov", d.add("/W/A.mp4", "333"))
	p := pairing{s: d.s, left: map[string]time.Time{}}
	p.astray(was, "", false)
	if got := d.tree("W"); got != "A.mp4 B.mp4 Proxy/A.mov=3" {
		t.Error(got)
	}
}
