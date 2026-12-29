package small

import (
	"context"
	"encoding/json"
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
// go on with it after a restart. It makes way when others need the room: as much as it
// takes has to be free as well.

// ask is how long we wait before we ask the box once more for a film. After every atWork it
// hears that we are still at one. yield is how long we wait while others use the disk, and
// look is how often we see whether this computer can still go on. respite is how long it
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
	Have  int64 // so much of it is here
	tries int   // that got no further, one after the other
}

func (q *Queue) fetched() string { return filepath.Join(q.dir, "film.data") }
func (q *Queue) note() string    { return filepath.Join(q.dir, "film.json") }

// begun returns the film that we were at when our app ended, if there was one.
func (q *Queue) begun() *lent {
	x := &lent{}
	if b, err := os.ReadFile(q.note()); err == nil && json.Unmarshal(b, x) == nil {
		return x
	}
	os.Remove(q.fetched())
	return nil
}

// drop forgets the film that we are at.
func (q *Queue) drop() {
	if q.lent != nil {
		q.lent = nil
		os.Remove(q.note())
		os.Remove(q.fetched())
	}
}

// check gives up a film if there is no longer enough room for it, or if it is not going
// to come to an end.
func (q *Queue) check() {
	x := q.lent
	if x == nil {
		return
	}
	is, err := os.Stat(q.fetched())
	if q.d.Left() < x.Film.Size || err == nil && (is.Size() < x.Have || time.Since(is.ModTime()) > keeps) || err != nil && x.Have > 0 {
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
		q.check()
		wait, err := q.one(ctx)
		if err != nil && ctx.Err() == nil && err.Error() != said {
			said = err.Error()
			log.Printf("a film that came without a small copy has to wait: %s", said)
		}
		for end := time.Now().Add(wait); ctx.Err() == nil && time.Now().Before(end); q.check() {
			sleep(ctx, min(look, time.Until(end)))
		}
	}
}

// one goes on with a film, or asks for the next one. It says when to do that again.
func (q *Queue) one(ctx context.Context) (wait time.Duration, err error) {
	if d := time.Until(q.rests); d > 0 {
		return d, nil
	} else if !q.pairs() || !q.Power() {
		return again, nil
	}
	if q.lent == nil {
		l, err := q.d.R.Lacking(ctx, q.d.Left()/2)
		if err != nil || l.Path == "" {
			return ask, err
		}
		q.lent = &lent{Path: l.Path, Film: l.Entry}
	}
	l := q.lent
	if err := q.still(ctx, l); final(err) {
		q.drop() // it has a small copy by now, or needs none
		return yield, nil
	} else if err != nil {
		return again, err
	}
	c, stop := context.WithCancel(ctx)
	looked, size := make(chan struct{}), l.Film.Size
	go func() {
		defer close(looked)
		for c.Err() == nil {
			if !q.Power() || q.d.Left() < size {
				stop()
			}
			sleep(c, look)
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
	if l.tries++; l.tries >= often {
		log.Printf("this computer cannot make a small copy of %s: %v", l.Path, err)
		if q.failed++; q.failed >= fails {
			q.rests = time.Now().Add(respite)
		}
		q.d.R.GiveBack(ctx, l.Film.Ver)
		q.drop()
		return yield, nil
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
	l, how := x.lent, os.O_CREATE|os.O_WRONLY
	if l.Have == 0 {
		how |= os.O_TRUNC
	}
	f, err := os.OpenFile(q.fetched(), how, 0o600)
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
		n, err := q.load(ctx, l, f)
		if n > 0 {
			l.Have, l.tries = l.Have+n, 0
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
	n, err := os.Create(q.note() + ".new")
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
		err = os.Rename(q.note()+".new", q.note())
	}
	return err
}

// supply makes the small copy of a film that is here now, and puts it on the disk.
func (q *Queue) supply(ctx context.Context, x *film) error {
	l := x.lent
	f, err := os.Open(q.fetched())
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
		if is == cannot {
			l.tries = often // it is not going to work the next time
		}
		return err
	}
	q.failed = 0
	q.Seen([]Not{{Path: l.Path}}) // it may have been a film of ours that had to do without
	return nil
}
