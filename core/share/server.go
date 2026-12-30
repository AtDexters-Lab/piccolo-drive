// Package share is the part that runs next to the disk. It shows one folder or
// disk to everybody who has the link: they can open everything and add files,
// and they can never change or delete what the owner put there.
package share

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/direct"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Server shares one disk.
type Server struct {
	// Key names the disk's key in links for our app. The page passes it on.
	Key string

	// App is where our app for Windows can be had. The page offers it.
	App string

	// First is the file that somebody new sees before anything else, such as
	// "Films/Hello.mp4".
	First string

	// Visitors says that the log names visitors and their addresses.
	Visitors bool

	// ReadOnly is for a link with which people can open everything and change
	// nothing. They do not see who else is here either, nor how full the disk is.
	ReadOnly bool

	// Public has the limits for a link that everybody can have.
	Public *Public

	// Direct lets browsers come straight to the box, past the relay. Without it
	// everything goes through the relay.
	Direct *direct.Host

	dir    string
	root   *os.Root
	top    *os.File      // the disk itself
	held   []*os.File    // .piccolo/lock and system folders
	system []fs.FileInfo // what nobody sees through a link
	name   string
	token  string
	id     string
	tight  bool // names can have 255 bytes, not 255 letters
	shares bool // two versions of a file can have their content in common
	epoch  string

	notes    *notes
	arrivals *arrivals
	feed     *feed
	watch    watch
	gate     gate
	answers  answers
	safe     rounds
	looks    looks
	crowd    crowd
	pairs    pairs

	ctx     context.Context // ends when Close is called
	stop    context.CancelFunc
	running atomic.Int32 // requests, and what looks after small copies

	// turn is held by whoever changes something, from looking at what is there
	// until it is done. shape is held in addition while the disk and our notes
	// about it change together, which takes only a moment, and for reading
	// while both are looked at. The order is: io of an arrival, turn, shape,
	// arrivals.mu, mu of an arrival, and then those of notes.
	turn  sync.Mutex
	later []func() // to be done after this turn
	shape sync.RWMutex
	steps atomic.Int64 // counts changes

	purging atomic.Bool // older versions are going to be looked through soon
	purge   atomic.Pointer[time.Timer]
}

// NewID returns a random name of the given strength in bytes.
func NewID(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return strings.ToLower(strings.TrimRight(base32.StdEncoding.EncodeToString(b), "="))
}

// Open starts sharing dir under a name, to everybody who has the token.
func Open(dir, name, token string) (_ *Server, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	s := &Server{dir: dir, root: root, name: name, token: token, epoch: NewID(8), feed: newFeed()}
	s.ctx, s.stop = context.WithCancel(context.Background())
	defer func() {
		if err != nil {
			s.shut()
		}
	}()
	if err := root.MkdirAll(own, 0o700); err != nil {
		return nil, fmt.Errorf("the disk cannot be written to: %w", err)
	}
	f, err := root.OpenFile(own+"/lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("the disk cannot be written to: %w", err)
	}
	s.held = append(s.held, f)
	if err := lock(f); err != nil {
		return nil, fmt.Errorf("another program is sharing %s already: %w", dir, err)
	}
	if s.top, err = openDir(root, "."); err != nil {
		return nil, err
	}
	for _, n := range systemFolders {
		// They stay open, because some disks number a file anew each time.
		if f, err := openDir(root, n); err == nil {
			s.held = append(s.held, f)
			if fi, err := f.Stat(); err == nil {
				s.system = append(s.system, fi)
			}
		}
	}
	if s.id = DiskID(dir); s.id == "" {
		s.id = NewID(10)
		if err := writeWhole(root, own+"/disk-id", []byte(s.id), true); err != nil {
			return nil, err
		}
	}
	// Many disks count bytes, and an Indian letter has three.
	_, err = root.Lstat(strings.Repeat("क", 86))
	s.tight = errors.Is(err, syscall.ENAMETOOLONG)
	s.shares = sharesParts(dir)
	if s.notes, err = openNotes(root, s.top, s.held[0]); err != nil {
		return nil, err
	}
	s.safe.sync = func() error { return syncDisk(s.top, s.notes.log.Load(), s.held[0]) }
	s.openPairs()
	s.settleOld()
	if err := s.notes.fold(); err != nil {
		log.Printf("the notes stay as they are: %v", err)
	}
	if s.arrivals, err = openArrivals(s); err != nil {
		return nil, err
	}
	s.sweepLooks()
	go s.purgeNow()
	go s.watching()
	s.running.Add(1)
	go s.pairing()
	return s, nil
}

// DiskID says which disk is at dir. A disk nobody has shared yet has no name.
func DiskID(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, own, "disk-id"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Close saves everything that has arrived.
func (s *Server) Close() error {
	s.stop()
	for t := time.Now(); s.running.Load() > 0 && time.Since(t) < 5*time.Second; {
		time.Sleep(5 * time.Millisecond)
	}
	if t := s.purge.Load(); t != nil {
		t.Stop()
	}
	s.turn.Lock()
	defer s.turn.Unlock()
	s.arrivals.close()
	s.saveNone()
	err := s.notes.close()
	s.shut()
	return err
}

func (s *Server) shut() {
	s.stop()
	if s.top != nil {
		s.top.Close()
	}
	for _, f := range s.held {
		f.Close()
	}
	s.root.Close()
}

// Handler answers our app below /v1/, and browsers below /d/ and the key.
func (s *Server) Handler() http.Handler {
	m := s.inner()
	m.HandleFunc("GET /a/{version}/{file}", func(w http.ResponseWriter, r *http.Request) {
		w, leave := s.Public.limited(person{}, w, r)
		defer leave()
		getAsset(w, r)
	})
	m.HandleFunc("/", sorry)
	m.HandleFunc("/d/{key}", s.byLink(m))
	m.HandleFunc("/d/{key}/{rest...}", s.byLink(m))
	return m
}

// inner is what people with the link can ask.
func (s *Server) inner() *http.ServeMux {
	m := http.NewServeMux()
	on := func(pattern string, f func(who person, w http.ResponseWriter, r *http.Request) error) {
		looks := strings.HasPrefix(pattern, "GET ") && !strings.Contains(pattern, "/new/") || strings.Contains(pattern, "/direct/")
		m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if s.ReadOnly && !looks {
				s.answer(w, r, onlyLook)
				return
			}
			s.answer(w, r, f)
		})
	}
	on("GET /v1/hello", s.hello)
	on("GET /v1/dir", s.getDir)
	on("GET /v1/stat", s.getStat)
	on("GET /v1/file", s.getFile)
	on("GET /v1/changes", s.getChanges)
	on("POST /v1/mkdir", s.postMkdir)
	on("POST /v1/move", s.postMove)
	on("POST /v1/remove", s.postRemove)
	on("POST /v1/time", s.postTime)
	on("POST /v1/new", s.postNew)
	on("GET /v1/new/{id}", s.getNew)
	on("PUT /v1/new/{id}", s.putNew)
	on("POST /v1/new/{id}/done", s.postDone)
	on("DELETE /v1/new/{id}", s.deleteNew)
	on("PUT /v1/new/{id}/look/{part}", s.putLook)
	on("GET /v1/find", s.getFind)
	on("POST /v1/film", s.postFilm)
	on("GET /f/{path...}", s.getShown)
	on("GET /look/{look}/{part}", s.getLook)
	on("GET /card.jpg", s.getCard)
	on("GET /page", s.getPage)
	m.HandleFunc("GET /open", func(w http.ResponseWriter, r *http.Request) {
		if s.Public == nil {
			sorry(w, r)
			return
		}
		s.answer(w, r, s.getOpen)
	})
	on("GET /sw.js", s.getWorker)
	on("PUT /v1/direct/{id}", s.putDirect)
	on("GET /v1/told", s.getTold)
	return m
}

func onlyLook(person, http.ResponseWriter, *http.Request) error {
	return refuse(wire.NotYours, "with this link one can only look")
}

func (s *Server) answer(w http.ResponseWriter, r *http.Request, f func(who person, w http.ResponseWriter, r *http.Request) error) {
	key, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(key), []byte(s.token)) != 1 {
		send(w, r, http.StatusUnauthorized, wire.Problem{Code: wire.NotFound, Text: "this link does not work"})
		return
	}
	welcome(w, r)
	s.running.Add(1)
	defer s.running.Add(-1)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	r = r.WithContext(ctx)
	who, err := whoIs(r)
	if err != nil {
		w.Header().Set("Connection", "close")
		s.fail(w, r, err)
		return
	}
	w, leave := s.Public.limited(who, w, r)
	defer leave()
	do := func(w http.ResponseWriter) {
		if err := f(who, w, r); err != nil {
			s.fail(w, r, err)
		}
	}
	if once := r.Header.Get(wire.HeaderOnce); once != "" && len(once) < 100 && r.Method == http.MethodPost {
		s.answers.once(once, w, r, do)
		return
	}
	do(w)
}

// whoIs reads who is asking, and refuses requests our app never makes.
func whoIs(r *http.Request) (who person, err error) {
	name, _ := url.PathUnescape(r.Header.Get(wire.HeaderName))
	name = strings.ToValidUTF8(name, "")
	if all := []rune(name); len(all) > 100 {
		name = string(all[:100])
	}
	who = person{name: name, device: r.Header.Get(wire.HeaderDevice)}
	reads := r.Method == http.MethodGet || r.Method == http.MethodHead
	switch {
	case len(who.device) > 100 || who.device == "" && !reads:
		return who, refuse(wire.Bad, "which computer is this?")
	case r.Method != http.MethodPut && r.ContentLength != 0:
		return who, refuse(wire.Bad, "this request has no content")
	}
	return who, nil
}

// arg reads one of the values in the address. FormValue would also look for
// them in the content, and store that somewhere first.
func arg(r *http.Request, name string) string { return r.URL.Query().Get(name) }

var statusOf = map[string]int{
	wire.NotFound: http.StatusNotFound,
	wire.NotYours: http.StatusForbidden,
	wire.Exists:   http.StatusConflict,
	wire.NotEmpty: http.StatusConflict,
	wire.Changed:  http.StatusPreconditionFailed,
	wire.Newer:    http.StatusPreconditionFailed,
	wire.NotReady: http.StatusTooEarly,
	wire.Busy:     http.StatusLocked,
	wire.Gone:     http.StatusGone,
	wire.Full:     http.StatusInsufficientStorage,
	wire.Long:     http.StatusBadRequest,
	wire.Far:      http.StatusForbidden,
	wire.Bad:      http.StatusBadRequest,
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errStopping) || s.ctx.Err() != nil {
		panic(http.ErrAbortHandler) // no answer is better than a wrong one: they ask again
	}
	var p problem
	if !errors.As(err, &p) {
		p = problem{wire.Broken, err.Error()}
	}
	code := statusOf[p.code]
	if code == 0 {
		code = http.StatusInternalServerError
		log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
	}
	w.Header().Del("Content-Disposition") // this is not the file
	send(w, r, code, wire.Problem{Code: p.code, Text: p.text})
}

func send(w http.ResponseWriter, r *http.Request, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h := http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}}
	if len(b) > 1400 && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		var small bytes.Buffer
		z, _ := gzip.NewWriterLevel(&small, gzip.BestSpeed)
		z.Write(b)
		z.Close()
		h.Set("Content-Encoding", "gzip")
		b = small.Bytes()
	}
	reply(w, code, h, b)
}

func reply(w http.ResponseWriter, code int, h http.Header, b []byte) {
	maps.Copy(w.Header(), h)
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	stillWriting(w)
	w.WriteHeader(code)
	w.Write(b)
}

func (s *Server) hello(who person, w http.ResponseWriter, r *http.Request) error {
	send(w, r, 200, s.greeting(r))
	return nil
}

func (s *Server) greeting(r *http.Request) wire.Hello {
	size, free := space(s.dir)
	if s.ReadOnly {
		free = 0
	}
	return wire.Hello{Disk: s.name, DiskID: s.id, Epoch: s.epoch, Seq: s.feed.now(), Size: size, Free: free, Tight: s.tight, Lookup: s.lookup(r), Pairs: !s.ReadOnly, ReadOnly: s.ReadOnly}
}

func (s *Server) getStat(who person, w http.ResponseWriter, r *http.Request) error {
	rel, err := s.locate(who, arg(r, "p"))
	if err != nil {
		return err
	}
	e, err := s.statNow(rel)
	if err != nil {
		return err
	}
	send(w, r, 200, e)
	return nil
}

// getDir lists a folder. With deep=1 it lists the folders right inside it
// instead, as many as it can in a short time, so the next click needs no trip
// to the box.
func (s *Server) getDir(who person, w http.ResponseWriter, r *http.Request) error {
	rel, err := s.locate(who, arg(r, "p"))
	if err != nil {
		return err
	}
	l, err := s.list(who, rel)
	if err != nil {
		return err
	}
	out := []wire.Listing{l}
	if arg(r, "deep") != "" {
		out = s.inside(who, l)
	}
	if arg(r, "looks") != "" {
		send(w, r, 200, s.sights(out))
		return nil
	}
	send(w, r, 200, out)
	return nil
}

// inside lists the folders right inside l.
func (s *Server) inside(who person, l wire.Listing) []wire.Listing {
	out := []wire.Listing{}
	n, start := 0, time.Now()
	for _, e := range l.Entries {
		if n > 5000 || len(out) > 100 || time.Since(start) > 1500*time.Millisecond {
			break // the disk is slow or the folders are big; the rest is asked for when needed
		}
		if !e.Dir || e.Hidden {
			continue
		}
		s.gate.step(wire.Background)
		if c, err := s.list(who, path.Join(strings.TrimPrefix(l.Path, "/"), e.Name)); err == nil {
			out = append(out, c)
			n += len(c.Entries)
		}
	}
	return out
}

func (s *Server) getChanges(who person, w http.ResponseWriter, r *http.Request) error {
	since := uint64(atoi(arg(r, "since"), 0))
	c := wire.Changes{Epoch: s.epoch}
	if !s.ReadOnly && s.crowd.here(who) {
		if s.Visitors {
			log.Printf("%s is on the disk", s.called(who))
		}
		s.feed.nudge()
	}
	known := atoi(arg(r, "crowd"), -1) // our app does not ask
	if s.ReadOnly {
		known = -1
	}
	if arg(r, "epoch") != s.epoch {
		c.Seq, c.Reset = s.feed.now(), true
	} else {
		c.Seq, c.Dirs, c.Reset = s.feed.since(r.Context(), since, 25*time.Second, func() bool { return known >= 0 && known != s.crowd.now() })
	}
	if known >= 0 {
		c.People, c.Crowd = s.crowd.others(who)
	}
	c.Free = s.greeting(r).Free
	send(w, r, 200, c)
	return nil
}

func (s *Server) postMkdir(who person, w http.ResponseWriter, r *http.Request) error {
	rel, err := s.locate(who, arg(r, "p"))
	if err != nil {
		return err
	}
	var e wire.Entry
	if err := s.changing(func() (err error) {
		if e, err = s.mkdir(who, rel); err == nil {
			s.pairs.made(rel, arg(r, "back") != "")
		}
		return err
	}); err != nil {
		return err
	}
	send(w, r, 200, e)
	return nil
}

func (s *Server) postMove(who person, w http.ResponseWriter, r *http.Request) error {
	from, err := s.locate(who, arg(r, "p"))
	if err != nil {
		return err
	}
	to, err := s.locate(who, arg(r, "to"))
	if err != nil {
		return err
	}
	var e wire.Entry
	if err := s.changing(func() (err error) {
		then := s.taking(from)
		e, err = s.move(who, from, to, arg(r, "v"), arg(r, "over"), arg(r, "replace") != "", arg(r, "only") != "", arg(r, "quiet") != "", arg(r, "again") != "")
		if err == nil {
			then()
			s.pairs.moved(from, to)
		}
		return err
	}); err != nil {
		return err
	}
	send(w, r, 200, e)
	return nil
}

func (s *Server) postTime(who person, w http.ResponseWriter, r *http.Request) error {
	rel, err := s.locate(who, arg(r, "p"))
	if err != nil {
		return err
	}
	var e wire.Entry
	if err := s.changing(func() (err error) {
		e, err = s.setTime(who, rel, arg(r, "v"), atoi(arg(r, "mtime"), 0))
		return err
	}); err != nil {
		return err
	}
	send(w, r, 200, e)
	return nil
}

func (s *Server) postRemove(who person, w http.ResponseWriter, r *http.Request) error {
	rel, err := s.locate(who, arg(r, "p"))
	if err != nil {
		return err
	}
	if err := s.changing(func() error {
		then := func() {}
		if arg(r, "newer") == "" {
			then = s.taking(rel)
		} else if s.handOn(rel, arg(r, "v")) { // our app has a newer one for its place
			return refuse(wire.Changed, "%s", outside(rel)) // it has not gone, but is somewhere else now
		}
		err := s.remove(who, rel, arg(r, "v"), arg(r, "dir") != "", arg(r, "quiet") != "")
		if err == nil {
			then()
		}
		return err
	}); err != nil {
		return err
	}
	send(w, r, 200, struct{}{})
	return nil
}

func (s *Server) postNew(who person, w http.ResponseWriter, r *http.Request) error {
	rel, err := s.locate(who, arg(r, "p"))
	if err != nil {
		return err
	}
	var a *arrival
	if err := s.inTurn(func() (err error) {
		a, err = s.arrivals.start(who, arg(r, "id"), rel, atoi(arg(r, "size"), -1), atoi(arg(r, "mtime"), time.Now().UnixMilli()), arg(r, "replace") != "", arg(r, "base"), arg(r, "from"))
		return err
	}); err != nil {
		return err
	}
	send(w, r, 200, s.arrivals.state(a, who))
	return nil
}

func (s *Server) upload(r *http.Request) (*arrival, error) {
	id := r.PathValue("id")
	if !goodID.MatchString(id) {
		return nil, refuse(wire.Bad, "bad upload id")
	}
	a := s.arrivals.get(id)
	if a == nil {
		return nil, s.arrivals.missing(id)
	}
	return a, nil
}

// landed finds a file by the name of its upload, wherever it is now.
func (s *Server) landed(who person, id string) (l wire.Landed, ok bool) {
	s.shape.RLock()
	defer s.shape.RUnlock()
	rel := s.notes.find(id)
	if rel == "" {
		return l, false
	}
	fi, err := s.root.Lstat(rel)
	if err != nil {
		return l, false
	}
	l = wire.Landed{Entry: s.entry(rel, fi), Place: who.sees(rel)}
	return l, wire.UploadOf(l.Ver) == id
}

// How long somebody who asks for an upload waits while it is being put in its
// place.
const landWait = 8 * time.Second

// getNew says what arrived, so an interrupted upload can continue.
func (s *Server) getNew(who person, w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), landWait)
	defer cancel()
	for {
		a, err := s.upload(r)
		if err != nil {
			if l, ok := s.landed(who, r.PathValue("id")); ok {
				if err := s.safe.settle(); err != nil { // its computer gives up its own copy now
					return err
				}
				send(w, r, 200, wire.Arrived{Landed: &l.Entry, Place: l.Place})
				return nil
			}
			return err
		}
		a.mu.Lock()
		if a.over {
			a.mu.Unlock()
			continue // this very moment
		}
		if !a.landing {
			x := wire.Arrived{Parts: append(Ranges{}, a.have...), Place: who.sees(a.rel)}
			a.floor = max(a.floor, atoi(arg(r, "n"), 0)) // nothing older may change this answer
			a.heard = time.Now()
			a.mu.Unlock()
			send(w, r, 200, x)
			return nil
		}
		wake := a.wake
		a.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return errLanding // ask again
		}
	}
}

func (s *Server) putNew(who person, w http.ResponseWriter, r *http.Request) error {
	a, err := s.upload(r)
	if err != nil {
		return err
	}
	at := atoi(arg(r, "at"), -1)
	if at < 0 {
		return refuse(wire.Bad, "no position")
	}
	number := atoi(arg(r, "n"), 0)
	a.mu.Lock()
	err = s.arrivals.openLocked(a)
	if err == nil && a.lateLocked(number, at) {
		err = errLate
	}
	if size := arg(r, "size"); err == nil && size != "" && number >= a.sized {
		a.sized = number
		if a.sizeLocked(max(-1, atoi(size, -1))) {
			s.arrivals.differsLocked(a)
		}
	}
	a.mu.Unlock()
	if err != nil {
		return err
	}
	s.arrivals.enter(a)
	defer s.arrivals.leave(a)
	// A part waits a moment for the one before it. What has come of it is taken
	// all the same: on a line that both share, it would stand in the way of
	// what it waits for.
	var held [][]byte
	turn, wait := arg(r, "holes") != "", time.Now().Add(partsWait)
	for {
		stillReading(w)
		buf := make([]byte, 64<<10)
		n, err := io.ReadFull(r.Body, buf)
		s.gate.use()
		if n > 0 {
			held = append(held, buf[:n])
		}
		over := err == io.EOF || err == io.ErrUnexpectedEOF // if the connection broke, what came is still good
		if over && !turn {
			a.nearly(r.Context(), at, time.Until(wait))
		}
		if turn = turn || over || len(held) > 32 || a.nearly(r.Context(), at, 0); turn {
			for _, b := range held {
				if err := s.arrivals.write(a, number, at, b); err != nil {
					return err
				}
				at += int64(len(b))
			}
			held = held[:0]
		}
		if over {
			break
		}
		if err != nil {
			return refuse(wire.Bad, "the connection broke")
		}
	}
	send(w, r, 200, s.arrivals.state(a, who))
	return nil
}

func (s *Server) postDone(who person, w http.ResponseWriter, r *http.Request) error {
	a, err := s.upload(r)
	if err != nil {
		// Perhaps it is done and only our answer got lost.
		if l, ok := s.landed(who, r.PathValue("id")); ok {
			if err := s.safe.settle(); err != nil {
				return err
			}
			send(w, r, 200, l)
			return nil
		}
		return err
	}
	size := atoi(arg(r, "size"), -1)
	if size < 0 {
		return refuse(wire.Bad, "no size")
	}
	e, err := s.arrivals.finish(who, a, atoi(arg(r, "n"), 0), size, atoi(arg(r, "mtime"), time.Now().UnixMilli()), atoi(arg(r, "have"), -1), atoi(arg(r, "keep"), 0), arg(r, "from"))
	if err != nil {
		return err
	}
	send(w, r, 200, e)
	return nil
}

// deleteNew forgets an upload. If it was finished a moment ago, and the other
// computer has not heard of that, the finished file goes, unless it says that
// only an unfinished one should. A newer one that is on its way to the same
// place stays.
func (s *Server) deleteNew(who person, w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if !goodID.MatchString(id) {
		return refuse(wire.Bad, "bad upload id")
	}
	if err := s.changing(func() error {
		s.notes.over(id)
		a := s.arrivals.get(id)
		if a != nil {
			s.arrivals.drop(a)
			s.tell(path.Dir(a.place()))
		}
		rel := s.notes.find(id)
		fi, err := s.root.Lstat(rel)
		if rel == "" || err != nil {
			if a == nil {
				return refuse(wire.NotFound, "upload %s", id)
			}
			return nil
		}
		if arg(r, "unfinished") != "" {
			return nil
		}
		x, ok := s.notes.get(rel, fi)
		if !ok {
			return errOwners(rel)
		}
		c := change{To: rel}
		if c.Aside, err = s.asideFor(rel, fi); err != nil {
			return translate(err, outside(rel))
		}
		if err := s.do(c, false, func() error { return s.swap(c, &x, nil) }, nil); err != nil {
			return translate(err, outside(rel))
		}
		s.purgeOlder()
		s.tell(path.Dir(rel))
		return nil
	}); err != nil {
		return err
	}
	send(w, r, 200, struct{}{})
	return nil
}

// span reads "bytes=from-to" and returns it as [from,to).
func span(r *http.Request, size int64) (from, to int64, partial bool, err error) {
	h := r.Header.Get("Range")
	if h == "" {
		return 0, size, false, nil
	}
	x, ok := strings.CutPrefix(h, "bytes=")
	a, b, ok2 := strings.Cut(x, "-")
	if !ok || !ok2 || strings.Contains(x, ",") {
		return 0, 0, false, refuse(wire.Bad, "range %q", h)
	}
	if a == "" { // the last n bytes
		n := atoi(b, 0)
		return max(0, size-n), size, true, nil
	}
	from = atoi(a, -1)
	to = size
	if b != "" {
		to = atoi(b, -1) + 1
	}
	if size >= 0 {
		to = min(to, size)
	}
	if from < 0 || to <= from {
		return 0, 0, false, refuse(wire.Bad, "range %q of %d", h, size)
	}
	return from, to, true, nil
}

// opened is a file somebody wants to read: one that is still arriving, or one
// that is there, or none if only another version is there.
type opened struct {
	a   *arrival
	f   *os.File
	rel string
	fi  fs.FileInfo
	ver string
}

func (s *Server) openNow(rel, ver string) (x opened, err error) {
	s.shape.RLock()
	defer s.shape.RUnlock()
	if id := wire.UploadOf(ver); id != "" {
		if x.a = s.arrivals.get(id); x.a != nil {
			return x, nil
		}
	}
	x.f, x.rel, x.fi, x.ver, err = s.openVersion(rel, ver)
	if ver == "" && err != nil {
		if x.a = s.arrivals.at(rel); x.a != nil {
			err = nil
		}
	}
	return x, err
}

func (s *Server) getFile(who person, w http.ResponseWriter, r *http.Request) error {
	class := int(atoi(r.Header.Get(wire.HeaderClass), 0))
	if class >= wire.Spare && !near(r) {
		return refuse(wire.Far, "only computers in the home of this disk get whole films")
	} else if class >= wire.Spare && !s.gate.quiet() {
		return refuse(wire.Busy, "somebody else uses the disk")
	}
	v := arg(r, "v")
	rel, err := s.locate(who, arg(r, "p"))
	if err != nil {
		return err
	}
	x, err := s.openNow(rel, v)
	for try := 0; err == nil && x.a != nil; try++ {
		if err = s.sendArriving(x.a, v, class, w, r); err != errOver || try == 3 {
			return err
		}
		x, err = s.openNow(rel, v) // it was completed this very moment
	}
	if err != nil {
		return translate(err, outside(rel))
	}
	f, rel, fi := x.f, x.rel, x.fi
	if f == nil {
		return refuse(wire.Changed, "%s", outside(rel))
	}
	defer f.Close()
	if !fi.Mode().IsRegular() {
		return refuse(wire.Bad, "%s is not a file", outside(rel))
	}
	from, to, partial, err := span(r, fi.Size())
	if err != nil {
		if v != "" && v != x.ver { // it was longer when they looked
			err = refuse(wire.Changed, "%s", outside(rel))
		}
		return err
	}
	if s.Public != nil && fi.Size() > s.Public.whole && (!partial || arg(r, "save") != "") {
		return refuse(wire.NotYours, "%s is too big for this link", outside(rel))
	}
	head(w, from, to, fi.Size(), partial, x.ver)
	if r.Method == http.MethodHead {
		return nil
	}
	leave := s.gate.enter(class)
	defer leave()
	buf := make([]byte, 64<<10)
	for from < to && s.ctx.Err() == nil {
		s.gate.step(class)
		n, err := f.ReadAt(buf[:min(int64(len(buf)), to-from)], from)
		if n > 0 {
			stillWriting(w)
			if _, err := w.Write(buf[:n]); err != nil {
				return nil // they went away
			}
			from += int64(n)
		}
		if err != nil && from < to {
			log.Printf("read %s at %d: %v", rel, from, err)
			panic(http.ErrAbortHandler) // better a broken answer than a wrong one
		}
	}
	return nil
}

func head(w http.ResponseWriter, from, to, size int64, partial bool, ver string) {
	h := w.Header()
	if h.Get("Content-Type") == "" { // a browser wants to know what it is
		h.Set("Content-Type", "application/octet-stream")
	}
	h.Set("Accept-Ranges", "bytes")
	h.Set("ETag", strconv.Quote(ver))
	h.Set("Content-Length", strconv.FormatInt(to-from, 10))
	if !partial {
		w.WriteHeader(http.StatusOK)
		return
	}
	total := "*"
	if size >= 0 {
		total = strconv.FormatInt(size, 10)
	}
	h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", from, to-1, total))
	w.WriteHeader(http.StatusPartialContent)
}

// How long a read waits for a part that is still on its way. The computer
// asking tries again after this, so it is only one step of a longer wait.
const partWait = 20 * time.Second

var errOver = refuse(wire.Changed, "it is not arriving any more")

func (s *Server) sendArriving(a *arrival, v string, class int, w http.ResponseWriter, r *http.Request) error {
	a.mu.Lock()
	size, ends, over, rel := a.size, a.endsLocked(), a.over, a.rel
	a.mu.Unlock()
	if over {
		return errOver
	}
	from, to, partial, err := span(r, ends)
	if err != nil {
		if v != "" && v != a.ver() {
			err = refuse(wire.Changed, "%s", outside(rel))
		}
		return err
	}
	ctx := r.Context()
	if class > 0 {
		// Guesses do not wait and do not disturb the sending computer.
		c, cancel := context.WithCancel(ctx)
		cancel()
		ctx = c
	}
	if n, over := s.arrivals.present(ctx, a, from, partWait); n == 0 {
		if over {
			return errOver
		}
		return refuse(wire.NotReady, "this part of %s has not arrived yet", outside(rel))
	}
	// Its files stay the same when it lands, so this can go on through that.
	var files [2]*os.File
	open := func(early bool) (*os.File, error) {
		i, kind := 0, ".data"
		if early {
			i, kind = 1, ".early"
		}
		if files[i] == nil {
			f, err := s.root.OpenFile(a.file(kind), toRead, 0)
			if err != nil {
				return nil, err
			}
			files[i] = f
		}
		return files[i], nil
	}
	defer func() { files[0].Close(); files[1].Close() }()
	open(false) // so it is ours when it is needed
	if early, _, _ := a.source(from, 1); files[0] == nil && !early {
		return errOver
	}
	head(w, from, to, size, partial, a.ver())
	if r.Method == http.MethodHead {
		return nil
	}
	leave := s.gate.enter(class)
	defer func() { leave() }()
	buf := make([]byte, 64<<10)
	for from < to {
		n, _ := s.arrivals.present(ctx, a, from, 0)
		if n == 0 {
			// Do not hold others back while we wait for the other computer.
			if f, ok := w.(http.Flusher); ok {
				stillWriting(w)
				f.Flush()
			}
			leave()
			leave = func() {}
			if n, _ = s.arrivals.present(ctx, a, from, partWait); n == 0 {
				panic(http.ErrAbortHandler)
			}
			leave = s.gate.enter(class)
		}
		s.gate.step(class)
		early, pos, m := a.source(from, min(n, int64(len(buf)), to-from))
		moved := func() bool { e, p, k := a.source(from, 1); return k == 0 || e != early || p != pos }
		k, err := 0, error(nil)
		if m > 0 {
			var f *os.File
			if f, err = open(early); err == nil {
				k, err = f.ReadAt(buf[:m], pos)
			}
		}
		if m == 0 || (early || err != nil) && moved() {
			continue // from the side file into the main one, this very moment
		}
		if k > 0 {
			stillWriting(w)
			if _, err := w.Write(buf[:k]); err != nil {
				return nil
			}
			from += int64(k)
		}
		if err != nil && k == 0 {
			log.Printf("read %s at %d: %v", rel, from, err)
			panic(http.ErrAbortHandler)
		}
	}
	return nil
}
