//go:build windows

// Package winfs shows disks behind links as a normal drive in Windows.
package winfs

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"path"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Drive is one drive in Windows, with a folder for each disk.
type Drive struct {
	d      *link.Shelf
	fs     uintptr // the driver's number for this drive
	lib    *library
	letter string
	label  []uint16
	began  time.Time
	who    processes
	lists  rights
	log    func(format string, a ...any)
	slow   time.Duration

	refused func(why Why, path string)
	hears   func(program string, id int, i link.Info) Reader

	mu      sync.RWMutex
	open    map[uintptr]*node
	next    uintptr
	started bool
	closing bool
	late    sync.WaitGroup // requests that will be answered later

	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
	ended  chan struct{}

	staleMu sync.Mutex
	stale   map[string]bool // folders File Explorer has to read again soon

	saidMu sync.Mutex
	said   string // the last trouble in the log
	saidAt time.Time
}

// node is one opening of a file or folder by a program.
type node struct {
	h      *link.Opened // nil for a folder
	reader Reader       // may be nil

	mu   sync.Mutex
	path string       // of a folder
	ents []wire.Entry // what a program is reading of it
	at   int          // where it goes on
	last string       // the name it got last
}

// Options of a drive.
type Options struct {
	Letter string // "P:"
	Label  string // what File Explorer calls it
	Log    func(format string, a ...any)
	Slow   time.Duration // log what takes longer than this; 0 logs nothing
	Trace  string        // a file where the driver writes down every request

	// Refused hears when a person tries something that cannot be. Windows'
	// own words for that are hard to understand.
	Refused func(why Why, path string)

	// Opened hears which program opens a file; id is the number of the process. What
	// it returns hears of what the program reads there. That may be nil.
	Opened func(program string, id int, i link.Info) Reader
}

// Reader hears of a file that a program has open.
type Reader interface {
	Read(began time.Time, off int64) // something from there has come, for which the program has waited since then
	Close()
}

// Why something was refused.
type Why int

const (
	NotYours  Why = iota // it would delete or rename what belongs to the owner of the disk
	OnlyDisks            // it would put something next to the folders of the disks
	OnlyLook             // it would add something to a disk that can only be looked at
)

// Mount makes the drive appear. It returns when programs can use it.
func Mount(d *link.Shelf, o Options) (*Drive, error) {
	v := &Drive{d: d, letter: o.Letter, began: time.Now(), open: map[uintptr]*node{}, log: o.Log, refused: o.Refused, hears: o.Opened, slow: o.Slow, ended: make(chan struct{})}
	if v.log == nil {
		v.log = func(string, ...any) {}
	}
	var err error
	if v.lists, err = newRights(); err != nil {
		return nil, err
	}
	if v.label, err = windows.UTF16FromString(label(o.Label)); err != nil {
		return nil, err
	}
	v.label = v.label[:len(v.label)-1]
	v.ctx, v.cancel = context.WithCancel(context.Background())
	p := volumeParams{
		SectorSize: 512, SectorsPerUnit: 8, MaxName: 255,
		Created:         filetime(v.began.UnixMilli()),
		Serial:          uint32(number("Piccolo " + o.Letter)), // programs know a drive by this; it is the same for the whole team
		IrpTimeout:      300000,
		IrpCapacity:     1000,
		FileInfoTimeout: 1000,
		Flags:           casePreserved | unicode | accessLists | cleanupWhenChanged | askForOneName | forgetPages | contextPerOpening | deleteWhileOpen,
	}
	name, _ := windows.UTF16FromString("Piccolo")
	copy(p.FileSystem[:], name)
	if err := v.attach(p, o.Trace); err != nil {
		v.cancel()
		return nil, err
	}
	d.Watch(v.changed)
	go v.renewing()
	return v, nil
}

// label is what Windows allows as the name of a disk.
func label(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || strings.ContainsRune(`,\/:*?"<>|`, r) {
			return '-'
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 32 {
		s = strings.TrimSpace(string(r[:32]))
	}
	return s
}

// Unmount takes the drive away.
func (v *Drive) Unmount() {
	v.once.Do(func() {
		v.d.Watch(nil)
		v.mu.Lock()
		v.closing = true
		v.mu.Unlock()
		v.cancel()
		v.late.Wait()
		v.detach()
		close(v.ended)
	})
	<-v.ended
}

// Ended is closed when the drive has gone.
func (v *Drive) Ended() <-chan struct{} { return v.ended }

func (v *Drive) wrong(what string, r any) { v.log("%s: %v\n%s", what, r, debug.Stack()) }

// timed logs what took long.
func (v *Drive) timed(what, p string, x ...any) func() {
	if v.slow == 0 {
		return func() {}
	}
	began := time.Now()
	return func() {
		if d := time.Since(began); d > v.slow {
			v.log("slow: %s %s %v took %v", what, p, x, d.Round(time.Millisecond))
		}
	}
}

// soon is how long opening, renaming or deleting p may take before a program
// gets an error. The driver lets nobody open anything while something is
// being renamed, so this must not be long.
func (v *Drive) soon(p string) (context.Context, context.CancelFunc) {
	d := 10 * time.Second
	if !v.d.Live(p) {
		d = 2 * time.Second
	}
	return context.WithTimeout(v.ctx, d)
}

// later answers the current request when f is done, so waiting for a part of
// one file holds up nobody else.
func (v *Drive) later(what string, f func(ctx context.Context, i *fileInfo) (int, status)) status {
	r := v.lib.asked()
	kind, hint := r.Kind, r.Hint
	v.mu.RLock()
	if v.closing {
		v.mu.RUnlock()
		return cancelled
	}
	v.late.Add(1)
	v.mu.RUnlock()
	go func() {
		defer v.late.Done()
		n, s, i := 0, failed, (*fileInfo)(nil)
		if kind == writeKind {
			i = new(fileInfo)
		}
		defer func() {
			if r := recover(); r != nil {
				v.wrong(what, r)
				n, s = 0, failed
			}
			v.send(kind, hint, n, s, i)
		}()
		ctx, cancel := context.WithTimeout(v.ctx, link.Patience)
		defer cancel()
		n, s = f(ctx, i)
	}()
	return pending
}

// trouble writes down what went wrong, but not the same thing all the time.
func (v *Drive) trouble(format string, a ...any) {
	s := fmt.Sprintf(format, a...)
	v.saidMu.Lock()
	again := s == v.said && time.Since(v.saidAt) < time.Minute
	if !again {
		v.said, v.saidAt = s, time.Now()
	}
	v.saidMu.Unlock()
	if !again {
		v.log("%s", s)
	}
}

// code is what a program gets to see of an error.
func (v *Drive) code(what, p string, err error) status {
	if err == nil {
		return ok
	}
	if full(err) {
		v.trouble("%s %s: %v", what, p, err)
		return diskFull
	}
	if errors.Is(err, link.ErrOtherDisk) {
		return otherDevice // programs copy it then, and delete the first one
	}
	var no *link.Refused
	if errors.As(err, &no) {
		switch no.Code {
		case wire.NotFound:
			return notFound
		case wire.NotYours:
			return accessDenied
		case wire.Exists:
			return nameTaken
		case wire.Long:
			return nameTooLong
		case wire.NotEmpty:
			return notEmpty
		case wire.Full:
			return diskFull
		case wire.Bad:
			return invalid
		case wire.Busy:
			return inUse
		case wire.Changed, wire.Newer, wire.Gone:
			v.trouble("%s %s: %v", what, p, err)
			return altered
		}
	}
	v.trouble("%s %s: %v", what, p, err)
	if no != nil && no.Code == wire.Broken {
		return ioError
	}
	return unreachable // never "not found": the file is there, only the line is not
}

// where is code for an operation with a path. Programs want to know whether
// the file is missing or already its folder.
func (v *Drive) where(ctx context.Context, what, p string, err error) status {
	s := v.code(what, p, err)
	if s == notFound {
		if i, err := v.d.Stat(ctx, path.Dir(p)); link.Is(err, wire.NotFound) || err == nil && !i.Dir {
			return pathNotFound
		}
	}
	return s
}

// real finds how something is called on the disk.
func (v *Drive) real(ctx context.Context, p string) string {
	if !strings.ContainsAny(p, lookalikes) {
		return p
	}
	out := "/"
	for _, name := range strings.Split(strings.Trim(p, "/"), "/") {
		next := path.Join(out, name)
		if o := original(name); o != name {
			if _, err := v.d.Stat(ctx, next); link.Is(err, wire.NotFound) {
				if _, err := v.d.Stat(ctx, path.Join(out, o)); err == nil {
					next = path.Join(out, o)
				}
			}
		}
		out = next
	}
	return out
}

func (v *Drive) keep(n *node) uintptr {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.next++
	v.open[v.next] = n
	return v.next
}

func (v *Drive) node(id uintptr) *node {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.open[id]
}

// classOf tells what kind of program has opened something. While it is renamed
// or deleted, the driver does not say.
func (v *Drive) classOf(id uintptr) int {
	if n := v.node(id); n != nil && n.h != nil {
		return n.h.Class()
	}
	return wire.Background
}

// look describes something that is open.
func (v *Drive) look(ctx context.Context, id uintptr) (link.Info, error) {
	n := v.node(id)
	if n == nil {
		return link.Info{}, &link.Refused{Problem: wire.Problem{Code: wire.Bad, Text: "not open"}}
	}
	if n.h != nil {
		return n.h.Info(ctx)
	}
	return v.d.Stat(ctx, n.where())
}

func (v *Drive) pathOf(id uintptr) string {
	if n := v.node(id); n != nil {
		return n.where()
	}
	return "/"
}

func (n *node) where() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.path
}

// filetime is how Windows writes a moment.
func filetime(ms int64) uint64 { return uint64(ms*10000 + 116444736000000000) }

func number(s string) uint64 {
	h := fnv.New64a()
	io.WriteString(h, s)
	return h.Sum64()
}

const (
	hidden    = 0x2
	system    = 0x4
	directory = 0x10
	archive   = 0x20
)

func (v *Drive) fill(out *fileInfo, i link.Info) {
	t := filetime(i.MTime)
	if i.MTime == 0 {
		t = filetime(v.began.UnixMilli())
	}
	*out = fileInfo{Attributes: archive, CreationTime: t, LastAccessTime: t, LastWriteTime: t, ChangeTime: t, Index: number(strings.ToLower(i.Path))}
	if i.Dir {
		out.Attributes = directory
	} else {
		out.Size = uint64(i.Size)
		out.AllocationSize = (out.Size + 4095) &^ 4095
	}
	name := i.Name
	if name == "" {
		name = path.Base(i.Path)
	}
	if i.Hidden || strings.HasPrefix(name, "~$") {
		out.Attributes |= hidden
	}
	if strings.EqualFold(name, "desktop.ini") || strings.EqualFold(name, "Thumbs.db") {
		out.Attributes |= hidden | system
	}
	if wire.InBin(i.Path) && strings.Count(i.Path, "/") < 3 { // the bin and each person's part of it
		out.Attributes |= hidden | system
	}
}

// opened fills in what a program gets when it opens something.
func (v *Drive) opened(out *openInfo, i link.Info) {
	v.fill(&out.fileInfo, i)
	name, err := windows.UTF16FromString(strings.ReplaceAll(shownPath(i.Path), "/", `\`))
	if err != nil || out.Name == nil || len(name) > 1024 {
		return
	}
	copy(unsafe.Slice(out.Name, len(name)), name)
	out.NameSize = uint16(2 * (len(name) - 1))
}

func (v *Drive) volume(out *volumeInfo) status {
	size, free := v.d.Space()
	out.Size, out.Free = uint64(size), uint64(free)
	out.LabelSize = uint16(2 * copy(out.Label[:], v.label))
	return ok
}

func (v *Drive) rightsOf(p string, attr *uint32, list unsafe.Pointer, size *uintptr) status {
	defer v.timed("look for", p)()
	ctx, cancel := v.soon(p)
	defer cancel()
	p = v.real(ctx, p)
	i, err := v.d.Stat(ctx, p)
	if err != nil {
		return v.where(ctx, "look for", p, err)
	}
	if attr != nil {
		var f fileInfo
		v.fill(&f, i)
		*attr = f.Attributes
	}
	if r := v.lib.asked(); v.refused != nil && !i.Mine() && r != nil && r.Kind == openKind {
		why, no := NotYours, r.Wanted&deleteIt != 0
		if p == "/" {
			why, no = OnlyDisks, r.Options>>24 != onlyOpen
		} else if !no && r.Options>>24 != onlyOpen && i.Dir && v.d.ReadOnly(p) {
			why, no = OnlyLook, true
		}
		if _, by := v.program(); no && by.class == wire.Background {
			go v.refused(why, i.Path)
		}
	}
	return give(v.listOf(i), list, size)
}

func (v *Drive) rightsOfOpen(id uintptr, list unsafe.Pointer, size *uintptr) status {
	ctx, cancel := v.soon(v.pathOf(id))
	defer cancel()
	i, err := v.look(ctx, id)
	if err != nil {
		return v.code("rights of", i.Path, err)
	}
	return give(v.listOf(i), list, size)
}

func (v *Drive) listOf(i link.Info) []byte {
	if i.Dir && !i.Mine() && v.d.ReadOnly(i.Path) {
		return v.lists.top
	}
	return v.lists.of(i)
}

// setRights takes no notice of an access list a program wants to give its own
// file: on this disk everybody has the same rights.
func (v *Drive) setRights(id uintptr) status {
	ctx, cancel := v.soon(v.pathOf(id))
	defer cancel()
	i, err := v.look(ctx, id)
	if err == nil && !i.Mine() {
		return accessDenied
	}
	return v.code("set rights of", i.Path, err)
}

// program tells which program the current request comes from.
func (v *Drive) program() (id int, s seen) {
	pid, _, _ := v.lib.process.Call()
	id = int(uint32(pid))
	return id, v.who.look(id)
}

func (v *Drive) openFile(p string, granted uint32, id *uintptr, out *openInfo) status {
	pid, by := v.program()
	defer v.timed("open", p, by.name)()
	ctx, cancel := v.soon(p)
	defer cancel()
	p = v.real(ctx, p)
	i, err := v.d.Stat(ctx, p)
	if err != nil {
		return v.where(ctx, "open", p, err)
	}
	if r := v.lib.asked(); !i.Mine() && r != nil && r.Kind == openKind && r.Wanted&whatIsAllowed == 0 && r.Wanted&harm(i.Dir) != 0 {
		return accessDenied // somebody with special powers got past the access list
	}
	n := &node{path: i.Path}
	if !i.Dir {
		if n.h, err = v.d.Open(ctx, i.Path, i.Mine() && granted&(writeData|appendData) != 0, by.class); err != nil {
			return v.where(ctx, "open", p, err)
		}
		if now, err := n.h.Info(ctx); err == nil {
			i = now
		}
		if v.hears != nil {
			n.reader = v.hears(by.name, pid, i)
		}
		// No scanner looks at what File Explorer and its helpers open: more of their
		// reads wait at once than it can have.
		if r := v.lib.asked(); by.class == wire.Waiting && granted&(readData|execute) != 0 && r != nil && (r.Options>>24 == onlyOpen || r.Options>>24 == openOr) {
			if err = n.h.Prepare(v.ctx); err != nil {
				n.close()
				return v.code("open", p, err)
			}
		}
	}
	v.opened(out, i)
	*id = v.keep(n)
	return ok
}

func (v *Drive) create(p string, options uint32, id *uintptr, out *openInfo) status {
	_, by := v.program()
	defer v.timed("create", p, by.name)()
	ctx, cancel := v.soon(p)
	defer cancel()
	p = path.Join(v.real(ctx, path.Dir(p)), path.Base(p))
	n := &node{path: p}
	var err error
	if options&1 != 0 {
		err = v.d.Mkdir(ctx, p)
	} else {
		n.h, err = v.d.Create(ctx, p, by.class)
	}
	if err != nil {
		if s := v.code("create", p, err); s != notFound {
			return s
		}
		return pathNotFound
	}
	*id = v.keep(n)
	i, err := v.look(ctx, *id)
	if err != nil {
		v.close(*id)
		return v.code("create", p, err)
	}
	n.mu.Lock()
	n.path = i.Path
	n.mu.Unlock()
	v.opened(out, i)
	return ok
}

func (v *Drive) close(id uintptr) {
	v.mu.Lock()
	n := v.open[id]
	delete(v.open, id)
	v.mu.Unlock()
	if n != nil && n.h != nil {
		n.close()
	}
}

func (n *node) close() {
	n.h.Close()
	if n.reader != nil {
		n.reader.Close()
	}
}

func (v *Drive) describe(id uintptr, out *fileInfo) status {
	ctx, cancel := v.soon(v.pathOf(id))
	defer cancel()
	return v.after(ctx, "look at", id, out, nil)
}

// after ends an operation that returns how the file is now.
func (v *Drive) after(ctx context.Context, what string, id uintptr, out *fileInfo, err error) status {
	i, looked := v.look(ctx, id)
	if err == nil {
		err = looked
	}
	if err != nil {
		return v.code(what, i.Path, err)
	}
	v.fill(out, i)
	return ok
}

func (v *Drive) read(id uintptr, b []byte, off int64) status {
	n := v.node(id)
	if n == nil || n.h == nil {
		return invalid
	}
	return v.later("read", func(ctx context.Context, _ *fileInfo) (int, status) {
		defer v.timed("read", n.path, off, len(b))()
		began := time.Now()
		got, err := n.h.ReadAt(ctx, b, off)
		if got > 0 && n.reader != nil {
			n.reader.Read(began, off)
		}
		switch {
		case err == nil, got > 0 && errors.Is(err, io.EOF):
			return got, ok
		case errors.Is(err, io.EOF):
			return 0, endOfFile
		}
		return 0, v.code("read", n.path, err)
	})
}

func (v *Drive) write(id uintptr, b []byte, off int64, atEnd, within bool, got *uint32, out *fileInfo) status {
	n := v.node(id)
	if n == nil || n.h == nil {
		return invalid
	}
	if !n.h.Fits(len(b)) {
		// This computer is full until something has been sent. Others must not
		// wait for that.
		return v.later("write", func(ctx context.Context, i *fileInfo) (int, status) {
			var done uint32
			s := v.writeNow(ctx, n, id, b, off, atEnd, within, &done, i)
			return int(done), s
		})
	}
	ctx, cancel := context.WithTimeout(v.ctx, link.Patience)
	defer cancel()
	return v.writeNow(ctx, n, id, b, off, atEnd, within, got, out)
}

func (v *Drive) writeNow(ctx context.Context, n *node, id uintptr, b []byte, off int64, atEnd, within bool, got *uint32, out *fileInfo) status {
	defer v.timed("write", n.path, off, len(b))()
	if atEnd || within {
		i, err := n.h.Info(ctx)
		if err != nil {
			return v.code("write", n.path, err)
		}
		if atEnd {
			off = i.Size
		} else if b = b[:max(0, min(int64(len(b)), i.Size-off))]; len(b) == 0 {
			*got = 0
			v.fill(out, i)
			return ok
		}
	}
	done, err := n.h.WriteAt(ctx, b, off)
	if done < len(b) && err == nil {
		err = io.ErrShortWrite
	}
	*got = uint32(done)
	return v.after(ctx, "write", id, out, err)
}

func (v *Drive) flush(id uintptr, out *fileInfo) status {
	n := v.node(id)
	if n == nil {
		return ok // the whole drive; every file is saved on its own
	}
	defer v.timed("save", n.path)()
	ctx, cancel := v.soon(n.where())
	defer cancel()
	var err error
	if n.h != nil {
		err = n.h.Sync()
	}
	return v.after(ctx, "save", id, out, err)
}

func (v *Drive) resize(id uintptr, size int64, out *fileInfo) status {
	n := v.node(id)
	if n == nil || n.h == nil {
		return invalid
	}
	defer v.timed("resize", n.path, size)()
	ctx, cancel := context.WithTimeout(v.ctx, link.Patience)
	defer cancel()
	return v.after(ctx, "resize", id, out, n.h.Truncate(ctx, size))
}

// reserve is asked before a program writes much. Only a smaller size means
// something here.
func (v *Drive) reserve(id uintptr, size int64, out *fileInfo) status {
	ctx, cancel := v.soon(v.pathOf(id))
	defer cancel()
	i, err := v.look(ctx, id)
	if err == nil && size < i.Size {
		return v.resize(id, size, out)
	}
	return v.after(ctx, "reserve", id, out, err)
}

// setTime keeps the time a program gives a file, as File Explorer does after
// copying one.
func (v *Drive) setTime(id uintptr, written uint64, out *fileInfo) status {
	ctx, cancel := v.soon(v.pathOf(id))
	defer cancel()
	i, err := v.look(ctx, id)
	if err == nil && !i.Mine() {
		return accessDenied
	}
	if n := v.node(id); err == nil && written != 0 && n != nil && n.h != nil { // folders have no time
		err = n.h.SetTime(ctx, (int64(written)-116444736000000000)/10000)
	}
	return v.after(ctx, "set time of", id, out, err)
}

func (v *Drive) mayDelete(id uintptr) status {
	ctx, cancel := v.soon(v.pathOf(id))
	defer cancel()
	i, err := v.look(ctx, id)
	if err != nil {
		return v.code("delete", i.Path, err)
	}
	defer v.timed("may delete", i.Path)()
	if !i.Mine() {
		return accessDenied
	}
	if !v.d.Live(i.Path) {
		return unreachable // the real answer would come when nobody can hear it
	}
	if i.Growing && v.d.InUse(ctx, i.Path) {
		return inUse
	}
	if i.Dir {
		ents, err := v.d.ReadDir(ctx, i.Path)
		if err != nil {
			return v.code("delete", i.Path, err)
		}
		if len(ents) > 0 {
			return notEmpty
		}
	}
	return ok
}

// remove deletes something when the last program has closed it. Windows tells
// the person that it is gone as soon as we return, so if that is wrong it has
// to come back in the open windows after that.
func (v *Drive) remove(id uintptr, p string) {
	defer v.timed("delete", p)()
	class := v.classOf(id)
	ctx, cancel := v.soon(p)
	defer cancel()
	i, err := v.d.Stat(ctx, v.real(ctx, p))
	if err == nil {
		if i.Dir {
			err = v.d.Rmdir(ctx, i.Path)
		} else {
			err = v.d.Remove(ctx, i.Path, class)
		}
	}
	if err != nil && !link.Is(err, wire.NotFound) {
		v.log("delete %s: %v", p, err)
		time.AfterFunc(200*time.Millisecond, func() { v.d.Look(i) })
	}
}

func (v *Drive) rename(id uintptr, from, to string, replace bool) status {
	defer v.timed("rename", from, to)()
	class := v.classOf(id)
	ctx, cancel := v.soon(from)
	defer cancel()
	from = v.real(ctx, from)
	dir := v.real(ctx, path.Dir(to))
	to = path.Join(dir, path.Base(to))
	if err := v.d.Rename(ctx, from, to, replace, class); err != nil {
		if s := v.code("rename", from, err); s != notFound {
			return s
		}
		if i, err := v.d.Stat(ctx, dir); err != nil || !i.Dir {
			return pathNotFound
		}
		return notFound
	}
	k := strings.ToLower(from)
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, n := range v.open {
		if n.h != nil {
			continue // the disk itself keeps these right
		}
		n.mu.Lock()
		if p := strings.ToLower(n.path); p == k {
			n.path = to
		} else if strings.HasPrefix(p, k+"/") {
			n.path = to + n.path[len(from):]
		}
		n.mu.Unlock()
	}
	return ok
}

// describeTo writes one line of a list. It returns how much room that took,
// or 0 if there was not enough.
func (v *Drive) describeTo(b []byte, i link.Info, name string) int {
	u, err := windows.UTF16FromString(name)
	if err != nil {
		return 0
	}
	u = u[:len(u)-1]
	n := fileDescription + 2*len(u)
	if n > len(b) {
		return 0
	}
	clear(b[:n])
	*(*uint16)(unsafe.Pointer(&b[0])) = uint16(n)
	v.fill((*fileInfo)(unsafe.Pointer(&b[8])), i)
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(&b[fileDescription])), len(u)), u)
	return min(len(b), (n+7)&^7)
}

func (v *Drive) list(id uintptr, start bool, after string, b []byte) status {
	n := v.node(id)
	if n == nil || n.h != nil {
		return invalid
	}
	return v.later("list", func(ctx context.Context, _ *fileInfo) (int, status) {
		dir := n.where()
		defer v.timed("list", dir)()
		n.mu.Lock()
		again := start || n.ents == nil
		n.mu.Unlock()
		if again {
			ents, err := v.d.ReadDir(ctx, dir)
			if err != nil {
				return 0, v.code("list", dir, err)
			}
			ents = append([]wire.Entry(nil), ents...)
			sort.Slice(ents, func(i, j int) bool { return strings.ToLower(ents[i].Name) < strings.ToLower(ents[j].Name) })
			if dir != "/" {
				ents = append([]wire.Entry{{Name: ".", Dir: true}, {Name: "..", Dir: true}}, ents...)
			}
			n.mu.Lock()
			n.ents, n.at, n.last = ents, 0, ""
			n.mu.Unlock()
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		if !start && after != n.last {
			n.at = 0
			for k, e := range n.ents {
				if strings.EqualFold(shown(e.Name), after) {
					n.at = k + 1
				}
			}
		}
		used := 0
		for ; n.at < len(n.ents); n.at++ {
			e := n.ents[n.at]
			i := link.Info{Path: path.Join(dir, e.Name), Entry: e}
			name := shown(e.Name)
			took := v.describeTo(b[used:], i, name)
			if took == 0 {
				return used, ok // the driver asks again for the rest
			}
			used += took
			n.last = name
		}
		if used+2 <= len(b) {
			b[used], b[used+1] = 0, 0 // this was all
			used += 2
		}
		return used, ok
	})
}

func (v *Drive) find(id uintptr, name string, out unsafe.Pointer) status {
	n := v.node(id)
	if n == nil || n.h != nil {
		return invalid
	}
	ctx, cancel := v.soon(n.where())
	defer cancel()
	p := v.real(ctx, path.Join(n.where(), name))
	i, err := v.d.Stat(ctx, p)
	if err != nil {
		return v.code("find", p, err)
	}
	v.describeTo(unsafe.Slice((*byte)(out), fileDescription+2*256), i, shown(path.Base(i.Path)))
	return ok
}

// changed tells open windows what has changed without a program here having
// done it, so they are right without pressing F5.
func (v *Drive) changed(all []link.News) {
	v.mu.RLock()
	if v.closing {
		v.mu.RUnlock()
		return
	}
	v.late.Add(1)
	v.mu.RUnlock()
	defer v.late.Done()
	v.spread(all)
	v.staleMu.Lock()
	defer v.staleMu.Unlock()
	if v.stale == nil {
		v.stale = map[string]bool{}
		time.AfterFunc(time.Second, v.lookAgain)
	}
	for _, n := range all {
		v.stale[path.Dir(shownPath(n.Path))] = true
	}
}

// lookAgain makes File Explorer read the folders again that have changed.
// After the drive was away for a moment, it misses all that happens for some
// minutes. This reaches it anyway.
func (v *Drive) lookAgain() {
	v.staleMu.Lock()
	dirs := v.stale
	v.stale = map[string]bool{}
	v.staleMu.Unlock()
	for dir := range dirs {
		readAgain(v.letter + strings.ReplaceAll(dir, "/", `\`))
	}
	v.staleMu.Lock()
	defer v.staleMu.Unlock()
	if len(v.stale) == 0 {
		v.stale = nil
	} else {
		time.AfterFunc(time.Second, v.lookAgain)
	}
}

// renewing asks again now and then for the folders that are open in some
// window, so the box goes on telling us what happens in them.
func (v *Drive) renewing() {
	for {
		select {
		case <-v.ctx.Done():
			return
		case <-time.After(link.Renewal() + 5*time.Second):
		}
		dirs := map[string]bool{}
		v.mu.RLock()
		for _, n := range v.open {
			if n.h == nil {
				dirs[n.where()] = true
			}
		}
		v.mu.RUnlock()
		for dir := range dirs {
			v.d.Ask(v.ctx, dir)
		}
	}
}
