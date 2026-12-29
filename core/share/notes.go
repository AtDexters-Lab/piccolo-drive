package share

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// notes remembers what was added through a link. Everything else on the disk
// belongs to the owner and can only be read.
//
// The disk and the notes about it cannot change in one step. So the notes say
// first what is about to happen and afterwards that it has. If the power goes
// in between, the disk itself shows what became of it.
//
// They are lines in a file that only gets longer. From time to time all that
// still counts goes into a new file. The older one is deleted when the new one
// is safe, so at every moment there is one that is complete.
type notes struct {
	root  *os.Root
	top   *os.File // the disk itself
	still *os.File // a file nobody writes to

	// pen is held by whoever writes, and that waits for the disk. mu is held
	// only for a moment, so nobody who wants to know something has to wait.
	pen   sync.Mutex
	log   atomic.Pointer[os.File]
	was   *os.File // the file before that one
	gen   int      // the number of the newest file
	last  int64    // the number of the newest change
	lines int      // written since the file was new
	torn  bool     // its last line may be incomplete
	owed  []byte   // lines the full disk did not take; they go before the next one

	mu   sync.Mutex
	m    map[string]note   // by path on the disk, no leading slash
	at   map[string]string // where an upload is now, by its name
	off  map[string]int64  // uploads that are over, and when that was in seconds
	soon map[int64]change  // what is happening right now
}

type note struct {
	By   string `json:"by"`
	At   int64  `json:"at"`
	Dir  bool   `json:"dir,omitempty"`
	Ver  string `json:"ver,omitempty"`
	Size int64  `json:"size,omitempty"`
	MT   int64  `json:"mt,omitempty"` // as the disk stored it, in nanoseconds
	// Was names the uploads that this file was before, if programs have only changed
	// parts of it since: the first one, and then the newest.
	Was []string `json:"was,omitempty"`
}

const mostWas = 16

// fits reports whether a file or folder is the one a note is about. If the
// owner has replaced or changed it since, it is not.
func (x note) fits(fi fs.FileInfo) bool {
	if x.Dir {
		return fi.IsDir()
	}
	return fi.Mode().IsRegular() && x.Size == fi.Size() && x.MT == fi.ModTime().UnixNano()
}

// change is one step on the disk: what is at To goes aside, and From takes its
// place. Without From, To is a file or folder that goes, or if there is a note,
// a new folder or a file that gets another time.
type change struct {
	From  string `json:"from,omitempty"`
	To    string `json:"to"`
	Aside string `json:"aside,omitempty"`
	Note  *note  `json:"note,omitempty"` // about what is at To then, if that is new
}

// goes reports whether something only goes away.
func (c change) goes() bool { return c.From == "" && c.Note == nil }

type notesLine struct {
	Set  string  `json:"set,omitempty"` // the note for this path
	Note *note   `json:"note,omitempty"`
	Off  string  `json:"off,omitempty"` // this upload is over
	At   int64   `json:"at,omitempty"`
	Soon *change `json:"soon,omitempty"` // change No is about to happen
	No   int64   `json:"no,omitempty"`
	Did  int64   `json:"did,omitempty"` // that change has happened, and perhaps with another note
	Not  int64   `json:"not,omitempty"` // it has not
	All  int     `json:"all,omitempty"` // this is line number All, and with it the file is complete
}

const (
	notesFile = own + "/added-%d.log"
	foldAfter = 4000
	keepEnded = 2 * keepArriving
	mostEnded = 50_000
)

// openNotes never refuses to start because of what it finds. Whatever cannot
// be read belongs to the owner.
func openNotes(root *os.Root, top, still *os.File) (*notes, error) {
	n := &notes{root: root, top: top, still: still, m: map[string]note{}, at: map[string]string{}, off: map[string]int64{}, soon: map[int64]change{}}
	d, err := openDir(root, own)
	if err != nil {
		return nil, err
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return nil, err
	}
	var gens []int
	for _, x := range names {
		var g int
		if _, err := fmt.Sscanf(x, "added-%d.log", &g); err == nil && own+"/"+x == fmt.Sprintf(notesFile, g) {
			gens = append(gens, g)
		}
	}
	if len(gens) == 0 {
		return n, nil
	}
	slices.Sort(gens)
	n.gen = gens[len(gens)-1]
	use := n.gen
	var all []notesLine
	for complete := false; !complete && len(gens) > 0; gens = gens[:len(gens)-1] {
		// A file that is not complete was being written when the power went.
		// If all are damaged, whatever can be read still counts.
		var x []notesLine
		if x, complete = n.read(gens[len(gens)-1]); complete {
			use, all = gens[len(gens)-1], nil
		}
		all = append(x, all...)
	}
	n.replay(all)
	n.torn = true
	f, err := root.OpenFile(fmt.Sprintf(notesFile, use), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	n.log.Store(f)
	return n, nil
}

func (n *notes) read(gen int) (all []notesLine, complete bool) {
	name := fmt.Sprintf(notesFile, gen)
	f, err := n.root.OpenFile(name, toRead, 0)
	if err != nil {
		log.Printf("%s: %v", name, err)
		return nil, false
	}
	defer f.Close()
	in := bufio.NewReaderSize(f, 64<<10)
	for bad := 0; ; {
		b, err := in.ReadBytes('\n')
		if len(b) > 1 {
			var x notesLine
			if json.Unmarshal(b, &x) == nil {
				all = append(all, x)
				complete = complete || x.All == len(all)
			} else {
				bad++ // the power went while it was written
			}
		}
		if err != nil {
			if err != io.EOF || bad > 0 {
				log.Printf("%s: %d lines, %d of them unreadable (%v)", name, len(all)+bad, bad, err)
			}
			return all, complete
		}
	}
}

func (n *notes) replay(all []notesLine) {
	over := map[int64]bool{} // a line can be there twice, if the disk was full in between
	for _, x := range all {
		n.last = max(n.last, x.No)
		switch {
		case x.Set != "" && x.Note != nil:
			n.put(x.Set, *x.Note)
		case x.Off != "":
			n.off[x.Off] = x.At
		case x.Soon != nil:
			if !over[x.No] {
				n.soon[x.No] = *x.Soon
			}
		case x.Did != 0:
			if c, ok := n.soon[x.Did]; ok {
				if x.Note != nil {
					c.Note = x.Note
				}
				n.apply(c)
			}
			delete(n.soon, x.Did)
			over[x.Did] = true
		case x.Not != 0:
			delete(n.soon, x.Not)
			over[x.Not] = true
		}
	}
}

func (n *notes) put(rel string, x note) {
	n.cut(rel)
	n.m[rel] = x
	if id := wire.UploadOf(x.Ver); id != "" {
		n.at[id] = rel
	}
}

func (n *notes) cut(rel string) {
	if id := wire.UploadOf(n.m[rel].Ver); n.at[id] == rel {
		delete(n.at, id)
	}
	delete(n.m, rel)
}

func (n *notes) apply(c change) {
	was, known := n.m[c.To]
	n.cut(c.To)
	switch {
	case c.Note != nil:
		n.put(c.To, *c.Note)
		if c.From != "" { // an upload is complete
			n.off[wire.UploadOf(c.Note.Ver)] = c.Note.At / 1000
		}
	case c.From != "":
		x, one := n.m[c.From]
		if one && !x.Dir {
			n.cut(c.From)
			n.put(c.To, x)
			return
		}
		n.cutBelow(c.To)
		moved := map[string]note{}
		for k, x := range n.m {
			if k == c.From || strings.HasPrefix(k, c.From+"/") {
				moved[c.To+k[len(c.From):]] = x
				n.cut(k)
			}
		}
		for k, x := range moved {
			n.put(k, x)
		}
	case !known || was.Dir: // nothing can be left in a folder that has gone
		n.cutBelow(c.To)
	}
}

func (n *notes) cutBelow(dir string) {
	for k := range n.m {
		if strings.HasPrefix(k, dir+"/") {
			n.cut(k)
		}
	}
}

// fold starts a new file with all that still counts.
func (n *notes) fold() error {
	n.pen.Lock()
	defer n.pen.Unlock()
	return n.foldLocked()
}

func (n *notes) foldLocked() (err error) {
	var all bytes.Buffer
	out, lines := json.NewEncoder(&all), 1
	add := func(x notesLine) { out.Encode(x); lines++ }
	n.mu.Lock()
	n.forgetLocked()
	for rel, x := range n.m {
		add(notesLine{Set: rel, Note: &x})
	}
	for id, at := range n.off {
		add(notesLine{Off: id, At: at})
	}
	for no, c := range n.soon {
		add(notesLine{Soon: &c, No: no})
	}
	n.mu.Unlock()
	out.Encode(notesLine{All: lines, No: n.last})

	name := fmt.Sprintf(notesFile, n.gen+1)
	f, err := n.root.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(all.Bytes()); err == nil {
		err = syncDisk(n.top, f, n.still)
	}
	if err != nil {
		f.Close()
		n.root.Remove(name)
		return err
	}
	if n.was != nil {
		n.was.Close()
	}
	n.was = n.log.Swap(f) // somebody may be syncing it right now
	n.gen++
	n.lines, n.torn, n.owed = 0, false, n.owed[:0]
	n.sweep()
	return nil
}

// forgetLocked drops the names of uploads that ended long ago.
func (n *notes) forgetLocked() {
	oldest := time.Now().Add(-keepEnded).Unix()
	if len(n.off) > mostEnded {
		all := slices.Sorted(maps.Values(n.off))
		oldest = max(oldest, all[len(all)-mostEnded])
	}
	maps.DeleteFunc(n.off, func(_ string, at int64) bool { return at < oldest })
}

// sweep deletes the files before this one.
func (n *notes) sweep() {
	d, err := openDir(n.root, own)
	if err != nil {
		return
	}
	defer d.Close()
	names, _ := d.Readdirnames(-1)
	for _, x := range names {
		if strings.HasPrefix(x, "added") && own+"/"+x != fmt.Sprintf(notesFile, n.gen) {
			n.root.Remove(own + "/" + x)
		}
	}
}

func (n *notes) write(x notesLine) error {
	n.pen.Lock()
	defer n.pen.Unlock()
	return n.writeLocked(x)
}

func (n *notes) writeLocked(x notesLine) error {
	b, err := json.Marshal(x)
	if err != nil {
		return err
	}
	n.owed = append(append(n.owed, b...), '\n')
	out := n.owed
	if n.torn {
		out = append([]byte{'\n'}, out...)
	}
	_, err = n.log.Load().Write(out)
	n.torn = err != nil
	if err == nil {
		n.owed = n.owed[:0]
	}
	n.lines++
	return err
}

// begin says what is about to happen. If that cannot be written down, it must
// not happen.
func (n *notes) begin(c change) (no int64, err error) {
	n.pen.Lock()
	defer n.pen.Unlock()
	n.mu.Lock()
	most := max(foldAfter, len(n.m)+len(n.off))
	n.mu.Unlock()
	if n.log.Load() == nil || n.lines > most {
		if err := n.foldLocked(); n.log.Load() == nil {
			return 0, err
		} else if err != nil {
			log.Printf("the notes stay in the older file: %v", err)
			n.lines = 0 // try again later
		}
	}
	n.last++
	owed := len(n.owed)
	if err := n.writeLocked(notesLine{Soon: &c, No: n.last}); err != nil && !(c.goes() && isFull(err)) {
		n.owed = n.owed[:owed]
		return 0, err
	}
	n.mu.Lock()
	n.soon[n.last] = c
	n.mu.Unlock()
	return n.last, nil
}

// end says whether it has happened. now is what is there, if that was not
// known exactly before. Whoever asks from now on gets the new answer.
func (n *notes) end(no int64, happened bool, now *note) {
	n.mu.Lock()
	c, ok := n.soon[no]
	delete(n.soon, no)
	x := notesLine{Not: no}
	if happened {
		if x = (notesLine{Did: no, Note: now}); now != nil {
			c.Note = now
		}
		if ok {
			n.apply(c)
		}
	}
	n.mu.Unlock()
	if err := n.write(x); err != nil {
		// That it began is written down, so the next start finds out how it ended.
		log.Printf("the notes about %s are not complete: %v", c.To, err)
	}
}

// open lists what was happening when the program ended.
func (n *notes) open() (nos []int64, all map[int64]change) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Sorted(maps.Keys(n.soon)), maps.Clone(n.soon)
}

// over records that an upload is over: complete, given up, or deleted by
// somebody. A late request must not start it again, and a computer that was
// switched off has to hear of it.
func (n *notes) over(id string) {
	now := time.Now().Unix()
	n.mu.Lock()
	_, known := n.off[id]
	if !known {
		n.off[id] = now
	}
	n.mu.Unlock()
	if known {
		return
	}
	if err := n.write(notesLine{Off: id, At: now}); err != nil {
		log.Printf("the end of upload %s could not be noted: %v", id, err)
	}
}

func (n *notes) isOver(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.off[id]
	return ok
}

func (n *notes) close() error {
	n.pen.Lock()
	defer n.pen.Unlock()
	err := n.foldLocked()
	n.was.Close()
	return errors.Join(err, n.log.Load().Close())
}

// get returns the note for a file or folder, unless the owner has replaced
// the file directly on the disk since; then it is the owner's.
func (n *notes) get(rel string, fi fs.FileInfo) (note, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	x, ok := n.m[rel]
	if !ok || !x.fits(fi) { // the note stays: fi may simply be older than it
		return note{}, false
	}
	return x, true
}

// about returns the note for a path, whatever is there now.
func (n *notes) about(rel string) (note, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	x, ok := n.m[rel]
	return x, ok
}

// strike takes those uploads out of ids of which there is a file, or one that was it at
// first.
func (n *notes) strike(ids map[string]bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id := range ids {
		if n.at[id] != "" {
			delete(ids, id)
		}
	}
	for _, x := range n.m {
		if len(x.Was) > 0 {
			delete(ids, x.Was[0])
		}
	}
}

// find returns where an upload is now that is complete, or "".
func (n *notes) find(id string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.at[id]
}
