package link

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// memory is the file where the outbox writes down what programs here know of
// the files on the box. They go on running while the app is updated, so that
// has to outlive the app. After this computer has been started again it is
// worth nothing, because they have been started again as well.
//
// The first line says for which run of the computer it is. Each of the others
// says what is known of one place from there on.
type memory struct {
	mu    sync.Mutex // held while it is being written; taken before the outbox's
	f     *os.File   // nil if nothing is to be written
	lines int
}

type known struct {
	Run   string `json:"run,omitempty"`
	Place string `json:"p,omitempty"`
	Seen  *File  `json:"f,omitempty"`
	Side  *File  `json:"s,omitempty"`
}

// learnLocked is called when seen or sides has changed at a place.
func (o *Outbox) learnLocked(k string) { o.learnt[k] = true }

func (o *Outbox) recall() {
	if o.run == "" {
		return
	}
	name := filepath.Join(filepath.Dir(o.dir), "seen")
	f, err := patiently(time.Now().Add(2*time.Second), func() (*os.File, error) { return os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o600) })
	if err != nil {
		return
	}
	o.memory.f, o.forgot = f, true
	b, _ := os.ReadFile(name)
	for i, line := range bytes.Split(b, []byte("\n")) {
		var x known
		if json.Unmarshal(line, &x) != nil && i > 0 { // the app was stopped while it wrote this
			continue
		}
		if i == 0 {
			if x.Run != o.run {
				return
			}
			continue
		}
		if delete(o.seen, x.Place); x.Seen != nil {
			o.seen[x.Place] = x.Seen
		}
		if delete(o.sides, x.Place); x.Side != nil {
			o.sides[x.Place] = &side{File: *x.Side}
		}
	}
}

// remember writes down what programs have learnt by now. After that it
// outlives the app.
func (o *Outbox) remember() {
	m := &o.memory
	m.mu.Lock()
	defer m.mu.Unlock()
	o.mu.Lock()
	if m.f == nil || len(o.learnt) == 0 && !o.forgot {
		o.mu.Unlock()
		return
	}
	all := o.forgot || m.lines > 10000+2*len(o.seen)
	if all {
		for k := range o.seen {
			o.learnLocked(k)
		}
		for k := range o.sides {
			o.learnLocked(k)
		}
	}
	lines := []known{}
	if all {
		lines = append(lines, known{Run: o.run})
	}
	for k := range o.learnt {
		x := known{Place: k, Seen: o.seen[k]}
		if s := o.sides[k]; s != nil && s.until.IsZero() {
			f := s.File
			x.Side = &f
		}
		lines = append(lines, x)
	}
	clear(o.learnt)
	o.forgot = false
	o.mu.Unlock()
	var b bytes.Buffer
	to := json.NewEncoder(&b)
	for _, x := range lines {
		to.Encode(x)
	}
	var err error
	if all {
		m.lines = 0
		if err = m.f.Truncate(0); err == nil {
			_, err = m.f.Seek(0, 0)
		}
	}
	if err == nil {
		_, err = m.f.Write(b.Bytes())
	}
	m.lines += len(lines)
	if err != nil {
		o.mu.Lock()
		o.forgot = true // so all of it is written the next time
		o.mu.Unlock()
	}
}

// remembers keeps on disk what a crash of the app would take away otherwise:
// what programs have learnt, and where they have changed a file in place.
func (o *Outbox) remembers() {
	defer o.wg.Done()
	for {
		select {
		case <-o.ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
		o.remember()
		o.mu.Lock()
		all := slices.Collect(maps.Values(o.drafts))
		o.mu.Unlock()
		for _, d := range all {
			d.jot()
		}
	}
}

// jot writes down where programs have changed a file in place, if that is not
// written down yet. Of others the data file says it, once there is a note; see
// left. The first note waits until the program has finished, because without
// one a half document does not take the place of the whole one after a crash.
func (d *Draft) jot() {
	d.mu.Lock()
	missing := d.jotted < d.edits && (d.keep > 0 || d.stale || d.numbers == 0 && d.writers == 0)
	d.mu.Unlock()
	if missing {
		d.note(passing)
	}
}
