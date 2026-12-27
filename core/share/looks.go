package share

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Looks are small copies of files: a picture, a strip of frames, a film that
// plays over any line. With them a browser has something to show at once. They
// are on the disk in our own folder, and one folder there belongs to one
// version of a file. Where one is missing, a file just has no picture.
const looksDir = own + "/looks"

// looks remembers what is in there, so that a big folder can be listed without
// asking the disk about every file in it.
type looks struct {
	mu    sync.Mutex
	at    time.Time
	facts map[string]json.RawMessage // by folder; nil until somebody asks
}

// lookOf names the folder for a version. All versions of one upload share it.
func lookOf(ver string) string {
	if id := wire.UploadOf(ver); id != "" {
		return "u" + id
	}
	return ver
}

// factsOf returns what is known about a version, or nil. It is the content of
// look.json, and only the page reads it.
func (s *Server) factsOf(ver string) json.RawMessage {
	l := &s.looks
	l.mu.Lock()
	defer l.mu.Unlock()
	name := lookOf(ver)
	b, there := l.facts[name]
	if !there || b != nil {
		return b
	}
	b, err := s.root.ReadFile(path.Join(looksDir, name, "look.json"))
	if err != nil || len(b) > 64<<10 || !json.Valid(b) {
		b = json.RawMessage("null")
	}
	l.facts[name] = b
	return b
}

// freshLooks notices when looks were added or taken away.
func (s *Server) freshLooks() {
	l := &s.looks
	fi, err := s.root.Stat(looksDir)
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		l.facts = nil
		return
	}
	if l.facts != nil && fi.ModTime().Equal(l.at) {
		return
	}
	f, err := s.root.Open(looksDir)
	if err != nil {
		return
	}
	defer f.Close()
	names, _ := f.Readdirnames(-1)
	l.at, l.facts = fi.ModTime(), make(map[string]json.RawMessage, len(names))
	for _, n := range names {
		l.facts[n] = nil
	}
}

// seen is an entry with what the page shows about it.
type seen struct {
	wire.Entry
	Look json.RawMessage `json:"l,omitempty"`
	Part float64         `json:"part,omitempty"` // how much of it has arrived, up to 1
}

type sight struct {
	Path    string `json:"p"`
	Entries []seen `json:"e"`
}

func (s *Server) sights(all []wire.Listing) []sight {
	s.freshLooks()
	out := make([]sight, len(all))
	for i, l := range all {
		out[i] = sight{l.Path, make([]seen, len(l.Entries))}
		for k, e := range l.Entries {
			x := &out[i].Entries[k]
			if x.Entry = e; e.Dir {
				continue
			}
			if b := s.factsOf(e.Ver); len(b) > 4 {
				x.Look = b
			}
			if a := s.arrivals.get(wire.UploadOf(e.Ver)); a != nil && e.Arriving && e.Size > 0 {
				a.mu.Lock()
				x.Part = float64(a.have.Len()*1000/e.Size) / 1000
				a.mu.Unlock()
			}
		}
	}
	return out
}

var (
	lookName  = regexp.MustCompile(`^[a-z0-9]{8,60}$`)
	lookPart  = regexp.MustCompile(`^[a-z0-9-]{1,20}\.(jpg|mp4|mp3)$`)
	lookKinds = map[string]string{".jpg": "image/jpeg", ".mp4": "video/mp4", ".mp3": "audio/mpeg"}
)

func (s *Server) getLook(who person, w http.ResponseWriter, r *http.Request) error {
	at, part := r.PathValue("look"), r.PathValue("part")
	if !lookName.MatchString(at) || !lookPart.MatchString(part) {
		return refuse(wire.NotFound, "%s/%s", at, part)
	}
	if name := arg(r, "save"); name != "" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)}))
	}
	return s.sendWhole(w, r, path.Join(looksDir, at, part))
}

// putLook takes the picture of a file from the browser that is adding it. That
// one has the whole file already, so others see what it is before it is here.
func (s *Server) putLook(who person, w http.ResponseWriter, r *http.Request) error {
	a, err := s.upload(r)
	if err != nil {
		return err
	}
	if a.device != who.device {
		return refuse(wire.NotYours, "upload %s", a.id)
	}
	part := r.PathValue("part")
	most, ok := map[string]int64{"t.jpg": 200 << 10, "s.jpg": 1 << 20}[part]
	if !ok {
		return refuse(wire.Bad, "%s", part)
	}
	if err := s.room(most); err != nil {
		return err
	}
	stillReading(w)
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, most))
	if err != nil || !bytes.HasPrefix(b, []byte{0xff, 0xd8, 0xff}) {
		return refuse(wire.Bad, "this is not a small picture")
	}
	number := func(name string, most int64) int64 { return max(0, min(most, atoi(arg(r, name), 0))) }
	l := &s.looks
	l.mu.Lock()
	defer l.mu.Unlock()
	dir := path.Join(looksDir, "u"+a.id)
	if err := s.root.MkdirAll(dir, 0o755); err != nil {
		return translate(err, part)
	}
	var x lookFacts
	if old, err := s.root.ReadFile(dir + "/look.json"); err == nil {
		json.Unmarshal(old, &x)
	}
	x.Kind = "video"
	if arg(r, "kind") == "picture" {
		x.Kind = "picture"
	}
	x.Len, x.W, x.H = float64(number("ms", 1e9))/1000, number("w", 1e5), number("h", 1e5)
	if part == "s.jpg" {
		x.Strip = &lookStrip{max(1, number("cols", 100)), max(1, number("rows", 100)), max(1, number("n", 1000))}
	}
	if has := part[:1]; !slices.Contains(x.Has, has) {
		x.Has = append(x.Has, has)
	}
	facts, _ := json.Marshal(x)
	if err := writeWhole(s.root, dir+"/"+part, b, false); err != nil {
		return translate(err, part)
	}
	if err := writeWhole(s.root, dir+"/look.json", facts, false); err != nil {
		return translate(err, part)
	}
	if l.facts != nil {
		l.facts["u"+a.id] = facts
		if fi, err := s.root.Stat(looksDir); err == nil {
			l.at = fi.ModTime()
		}
	}
	s.tell(path.Dir(a.place()))
	send(w, r, 200, struct{}{})
	return nil
}

// lookFacts is look.json as we write it. Prepared ones say more.
type lookFacts struct {
	Kind  string     `json:"kind"`
	Has   []string   `json:"has"` // t: small picture, s: strip, p: large picture, b: pages, v: film, a: sound
	Len   float64    `json:"len,omitempty"`
	W     int64      `json:"w,omitempty"`
	H     int64      `json:"h,omitempty"`
	Strip *lookStrip `json:"strip,omitempty"`
}

type lookStrip struct {
	Cols int64 `json:"cols"`
	Rows int64 `json:"rows"`
	N    int64 `json:"n"`
}

// sweepLooks removes the pictures of added files that are not here any more.
func (s *Server) sweepLooks() {
	f, err := s.root.Open(looksDir)
	if err != nil {
		return
	}
	names, _ := f.Readdirnames(-1)
	f.Close()
	for _, n := range names {
		if id, ok := strings.CutPrefix(n, "u"); ok && goodID.MatchString(id) && s.notes.find(id) == "" && s.arrivals.get(id) == nil {
			s.root.RemoveAll(looksDir + "/" + n)
		}
	}
}

// sendWhole sends one of our own files.
func (s *Server) sendWhole(w http.ResponseWriter, r *http.Request, rel string) error {
	f, err := s.root.Open(rel)
	if err != nil {
		return refuse(wire.NotFound, "%s", path.Base(rel))
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return refuse(wire.NotFound, "%s", path.Base(rel))
	}
	h := w.Header()
	h.Set("Content-Type", lookKinds[path.Ext(rel)])
	h.Set("Cache-Control", "private, max-age=3600")
	defer s.gate.enter(wire.Waiting)()
	http.ServeContent(&steady{ResponseWriter: w, s: s}, r, "", fi.ModTime(), &onlyRead{f})
	return nil
}

// steady gives the other computer time for every part of a long answer.
type steady struct {
	http.ResponseWriter
	s *Server
}

func (x *steady) Write(b []byte) (int, error) {
	if x.s.ctx.Err() != nil {
		return 0, x.s.ctx.Err()
	}
	x.s.gate.step(wire.Waiting)
	stillWriting(x.ResponseWriter)
	return x.ResponseWriter.Write(b)
}

type onlyRead struct{ f *os.File }

func (o *onlyRead) Read(b []byte) (int, error)                { return o.f.Read(b) }
func (o *onlyRead) Seek(off int64, whence int) (int64, error) { return o.f.Seek(off, whence) }

var _ io.ReadSeeker = (*onlyRead)(nil)

// shows says which files a browser may open by itself, and as what. It never
// gets anything that could be a page with a program in it: that would run in
// the name of the disk.
var shows = map[string]string{
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/mp4", ".webm": "video/webm",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".aac": "audio/aac", ".wav": "audio/wav", ".flac": "audio/flac", ".ogg": "audio/ogg",
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif",
	".pdf": "application/pdf",
	".txt": "text/plain; charset=utf-8", ".md": "text/plain; charset=utf-8", ".srt": "text/plain; charset=utf-8", ".csv": "text/plain; charset=utf-8",
}

// getShown is getFile for a browser. What it can show has the right kind, and
// everything else is saved. The name of the file is at the end of the address,
// so it is saved under that name.
func (s *Server) getShown(who person, w http.ResponseWriter, r *http.Request) error {
	p := "/" + r.PathValue("path")
	q := r.URL.Query()
	h := w.Header()
	if kind := shows[strings.ToLower(path.Ext(p))]; kind != "" && q.Get("save") == "" {
		h.Set("Content-Type", kind)
	} else {
		h.Set("Content-Disposition", "attachment")
	}
	if v := q.Get("v"); v != "" && wire.UploadOf(v) == "" {
		h.Set("Cache-Control", "private, max-age=86400") // this version never changes
	} else {
		h.Set("Cache-Control", "no-store")
	}
	q.Set("p", p)
	r.URL.RawQuery = q.Encode()
	return s.getFile(who, w, r)
}
