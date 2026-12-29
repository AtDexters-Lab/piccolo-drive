package small

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/films"
	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Many films come to a disk without a small copy: from phones, from browsers, and from
// the owner. The box knows them, see package share. When nothing is left to do for the
// films that programs here have saved, we ask it for one of those, fetch that and make the
// copy. The box lets us only if this computer is in the same home as the disk.
//
// Fetching a film can take hours. So what has come of it stays on this computer, and we
// go on with it after a restart. It makes way when anybody else needs the room.

// ask is how long we wait before we ask the box once more for a film. After every atWork it
// hears that we are still at one. yield is how long we wait while others use the disk, and
// look is how often we see whether this computer has mains power. respite is how long it
// asks for nothing when a few films in a row have not worked, because perhaps something is
// wrong with it.
var ask, atWork, yield, look, respite = 5 * time.Minute, time.Minute, 5 * time.Second, 10 * time.Second, time.Hour // shorter in tests

// firm is how much of a film can be lost if this computer loses its power.
var firm int64 = 64 << 20 // less in tests

const (
	piece = 4 << 20            // is fetched at once
	keeps = 7 * 24 * time.Hour // a film goes if nothing more has come of it for so long
	fails = 3                  // films in a row
)

// Extra is a film that came without a small copy, and gets one from this computer.
type Extra struct {
	Path  string  // empty if there is none
	Loads bool    // it is still being fetched
	Part  float64 // how much of that is done, or of the copy
}

// lent is such a film as we have it from the box.
type lent struct {
	Path  string
	Film  wire.Entry
	Data  string      // the file in our folder that it comes into
	Have  int64       // so much of it is here
	tries int         // that got no further, one after the other
	file  *link.Spare // the same file
}

func note(dir string) string { return filepath.Join(dir, "film.json") }

// Tidy deletes what is of no use any more in dir, the folder of a queue. The queue does that
// itself, but there is none as long as the disk cannot be reached.
func Tidy(dir string) { begun(dir) }

// begun returns the film that our app was at when it ended, if there was one and it is
// still of use. It deletes everything else.
func begun(dir string) *lent {
	x := &lent{}
	if b, err := os.ReadFile(note(dir)); err != nil || json.Unmarshal(b, x) != nil || x.spoilt(dir) {
		x = nil
	}
	all, _ := os.ReadDir(dir)
	for _, e := range all {
		if name := filepath.Join(dir, e.Name()); x == nil || e.Name() != x.Data && name != note(dir) {
			os.Remove(name)
		}
	}
	return x
}

// spoilt reports whether less of a film is here than we have noted, or whether nothing more
// has come of it for a long time.
func (x *lent) spoilt(dir string) bool {
	is, err := os.Stat(filepath.Join(dir, x.Data))
	return err != nil || !is.Mode().IsRegular() || is.Size() < x.Have || time.Since(is.ModTime()) > keeps
}

func (x *lent) gone() bool {
	select {
	case <-x.file.Gone():
		return true
	default:
		return false
	}
}

// take begins with a film that the box has named.
func (q *Queue) take(l wire.Landed) error {
	f, err := os.CreateTemp(q.dir, "film-*.data")
	if err != nil {
		return err
	}
	q.lent = &lent{Path: l.Path, Film: l.Entry, Data: filepath.Base(f.Name()), file: q.d.C.Spare(f.Name(), 0)}
	return f.Close()
}

// drop forgets the film that we are at.
func (q *Queue) drop() {
	if q.lent != nil {
		os.Remove(note(q.dir))
		q.lent.file.Drop()
		q.lent = nil
	}
}

// check forgets a film that has made way, or that is not going to come to an end.
func (q *Queue) check() {
	if x := q.lent; x != nil && (x.gone() || x.spoilt(q.dir)) {
		q.drop()
	}
}

// pairs reports whether the box answers, and knows of small copies.
func (q *Queue) pairs() bool { return q.d.T.Live() && q.d.T.Hello().Pairs }

func sleep(ctx context.Context, t time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(t):
	}
}

// help makes small copies of films that came without one, until ctx ends.
func (q *Queue) help(ctx context.Context) {
	said := ""
	for ctx.Err() == nil {
		wait, err := q.one(ctx)
		if err != nil && ctx.Err() == nil && err.Error() != said {
			said = err.Error()
			log.Printf("a film that came without a small copy has to wait: %s", said)
		}
		sleep(ctx, wait)
	}
}

// one goes on with a film, or asks for the next one. It says when to do that again.
func (q *Queue) one(ctx context.Context) (wait time.Duration, err error) {
	q.check()
	if l := q.lent; l != nil && l.tries >= often {
		// It does not work here, and the box must not name it to this computer again.
		if err := q.d.R.GiveBack(ctx, l.Film.Ver); err != nil {
			return again, err
		}
		q.drop()
		return yield, nil
	}
	if d := time.Until(q.rests); d > 0 {
		return d, nil
	} else if !q.pairs() || !q.Power() {
		return again, nil
	}
	if q.lent == nil {
		l, err := q.d.R.Lacking(ctx, q.d.Left()/2)
		if err == nil && l.Path != "" {
			err = q.take(l)
		}
		if err != nil || l.Path == "" {
			return ask, err
		}
	}
	l := q.lent
	if err := q.still(ctx, l); link.Is(err, wire.Gone) {
		q.drop() // it has a small copy by now, or needs none
		return yield, nil
	} else if err != nil {
		return again, err
	}
	c, stop := context.WithCancel(ctx)
	looked := make(chan struct{})
	go func() {
		defer close(looked)
		for c.Err() == nil {
			if !q.Power() {
				stop()
			}
			select {
			case <-c.Done():
			case <-l.file.Gone():
				stop()
			case <-time.After(look):
			}
		}
	}()
	defer func() { stop(); <-looked }()
	x := &film{path: l.Path, lent: l, loads: true, stop: stop}
	q.show(x)
	defer q.show(nil)
	if err = q.fetch(c, x); err == nil {
		err = q.supply(c, x)
	}
	switch {
	case err == nil:
		q.drop()
		return 0, nil
	case c.Err() != nil:
		return again, nil
	case link.Is(err, wire.Far): // this computer was taken elsewhere
		return ask, err
	}
	if l.tries++; l.tries >= often && errors.Is(err, link.ErrFull) {
		q.drop() // there is nothing wrong with it
		return ask, err
	} else if l.tries >= often {
		log.Printf("this computer cannot make a small copy of %s: %v", l.Path, err)
		if q.failed++; q.failed >= fails {
			q.rests = time.Now().Add(respite)
		}
		return 0, nil
	} else if final(err) {
		return yield, nil // the box knows where it is now, or that it needs none any more
	}
	return again, err
}

// show is for the status: x is the film that we are at, or nil.
func (q *Queue) show(x *film) {
	q.mu.Lock()
	q.extra = x
	q.mu.Unlock()
	q.news()
}

// still tells the box that we are at work on a film, and hears where that is now.
func (q *Queue) still(ctx context.Context, x *lent) error {
	l, err := q.d.R.StillLacking(ctx, x.Path, x.Film.Ver)
	if err == nil {
		x.Path, x.Film = l.Path, l.Entry
	}
	return err
}

// fetch brings what is missing of a film to this computer.
func (q *Queue) fetch(ctx context.Context, x *film) error {
	l := x.lent
	f, err := os.OpenFile(filepath.Join(q.dir, l.Data), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	noted, told := l.Have, time.Now()
	for l.Have < l.Film.Size {
		q.step(x, float64(l.Have)/float64(l.Film.Size))
		if time.Since(told) > atWork {
			if _, err := q.find(ctx, x); err != nil {
				return err
			}
			told = time.Now()
		}
		if !q.d.Fits(piece) {
			return link.ErrFull
		}
		n, err := q.load(ctx, l, f)
		if n > 0 {
			l.Have, l.tries = l.Have+n, 0
			l.file.Grow(n)
		}
		if link.Is(err, wire.Busy) {
			sleep(ctx, yield)
		} else if err != nil {
			return err
		}
		if l.Have-noted >= firm || l.Have == l.Film.Size {
			if err := q.remember(l, f); err != nil {
				return err
			}
			noted = l.Have
		}
	}
	return nil
}

// load brings the next piece of a film.
func (q *Queue) load(ctx context.Context, x *lent, to io.WriterAt) (n int64, err error) {
	end := min(x.Have+piece, x.Film.Size)
	r, ver, err := q.d.R.Read(ctx, x.Path, x.Film.Ver, x.Have, end, wire.Spare)
	if err != nil {
		return 0, err
	}
	defer r.Close()
	if ver != x.Film.Ver {
		return 0, errChanged
	}
	return io.CopyN(io.NewOffsetWriter(to, x.Have), r, end-x.Have)
}

// remember notes how much of a film is here, once it is certainly on this computer's disk.
func (q *Queue) remember(x *lent, f *os.File) error {
	b, err := json.Marshal(x)
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		return err
	}
	n, err := os.Create(note(q.dir) + ".new")
	if err != nil {
		return err
	}
	if _, err = n.Write(b); err == nil {
		err = n.Sync()
	}
	if e := n.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(note(q.dir)+".new", note(q.dir))
	}
	return err
}

// supply makes the small copy of a film that is here now, and puts it on the disk.
func (q *Queue) supply(ctx context.Context, x *film) error {
	l := x.lent
	f, err := os.Open(filepath.Join(q.dir, l.Data))
	if err != nil {
		return err
	}
	defer f.Close()
	q.mu.Lock()
	x.loads, x.part = false, 0
	q.mu.Unlock()
	q.news()
	_, is, err := q.finish(ctx, x, f, link.Info{Path: l.Path, Entry: l.Film})
	if no := why(err); no != "" {
		if err = q.d.R.NoCopy(ctx, films.Of(l.Film), no); err != nil {
			return err
		}
	} else if err != nil {
		if is == cannot && ctx.Err() == nil && !errors.Is(err, link.ErrFull) {
			l.tries = often // it is not going to work the next time
		}
		return err
	}
	q.failed = 0
	q.Seen([]Not{{Path: l.Path}}) // it may have been a film of ours that had to do without
	return nil
}
