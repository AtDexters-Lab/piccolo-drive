package share

import (
	"cmp"
	"context"
	"net/http"
	"net/netip"
	"path"
	"slices"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/direct"
	"github.com/AtDexters-Lab/piccolo-drive/core/films"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// The box is too weak to make small copies of films. It knows which films have none, so
// our app asks it for one when its computer has nothing else to do. That computer reads the
// whole film, makes the copy, and puts it on the disk as if a program had saved it.
//
// It has to be in the same home as the disk, because films would fill up everybody's
// internet line. And nobody waits for such a copy, so whoever uses the disk goes first.

// loan is a film that a computer is making a small copy of.
type loan struct {
	until time.Time
	bad   []string // computers where something has gone wrong with it; they do not get it again
}

// loanTime is how long nobody else gets it. Our app says every minute that it is still at
// work.
const loanTime = 3 * time.Minute

// KeepFree is left for what people save, or a tenth of a smaller disk. Only tests change it.
var KeepFree int64 = 50 << 30

// whys are why a film is to have no small copy, as our app says it.
var whys = []string{"light", "unknown", "clear"}

// postFilm is for computers that make small copies. It names a film that needs one and
// has at most so many bytes. With v, it says where this film is now, or that it needs
// none any more, and with bad, the computer gives it back. With none, a computer says that
// films with this content are to have no small copy.
func (s *Server) postFilm(who person, w http.ResponseWriter, r *http.Request) error {
	if x, why := arg(r, "none"), arg(r, "why"); x != "" {
		id, ok := films.Parse(x)
		if !ok || !slices.Contains(whys, why) {
			return refuse(wire.Bad, "no small copy of %q because of %q", x, why)
		}
		s.pairs.never(film{Entry: wire.Entry{Size: id.Size, MTime: id.MTime}}, why)
		s.saveNone()
		send(w, r, 200, struct{}{})
		return nil
	}
	var f film
	ok, ver := false, arg(r, "v")
	if arg(r, "bad") != "" {
		s.pairs.giveBack(who.device, ver)
	} else if ver != "" {
		rel, err := s.locate(who, arg(r, "p"))
		if err != nil {
			return err
		}
		if f, ok = s.lent(rel, ver); !ok {
			return refuse(wire.Gone, "%s needs no small copy", outside(rel))
		}
	} else if near(r) {
		f, ok = s.lend(r.Context(), who.device, atoi(arg(r, "room"), 0))
	}
	if !ok {
		send(w, r, 200, wire.Landed{})
		return nil
	}
	send(w, r, 200, wire.Landed{Entry: f.Entry, Place: who.sees(f.at)})
	return nil
}

// near reports whether a request comes from a computer in the same home, and nobody's
// internet line has brought it.
func near(r *http.Request) bool {
	if direct.AtHome(r.Context()) {
		return true
	}
	a, err := netip.ParseAddrPort(r.RemoteAddr)
	ip := a.Addr().Unmap()
	return err == nil && !far(r) && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast())
}

// lend picks a film for a computer that has room for so many bytes. What was added last
// comes first, because somebody is working with that.
func (s *Server) lend(ctx context.Context, to string, room int64) (f film, ok bool) {
	if size, free := space(s.dir); free < min(size/10, KeepFree) {
		return f, false
	}
	var all []film
	p := &s.pairs
	p.mu.Lock()
	for _, in := range p.lacking {
		for _, f := range in {
			if p.heavy[f.Ver] && p.whyLocked(f) == "" && f.Size <= room && time.Since(time.UnixMilli(f.came)) > Pace.Own && p.loans[f.Ver].free(to) {
				all = append(all, f)
			}
		}
	}
	p.mu.Unlock()
	slices.SortFunc(all, func(a, b film) int {
		return cmp.Or(cmp.Compare(b.came, a.came), cmp.Compare(b.MTime, a.MTime), cmp.Compare(a.at, b.at))
	})
	for _, f := range all[:min(len(all), 20)] { // mostly the first one still needs it
		s.gate.step(wire.Spare)
		if ctx.Err() != nil {
			break
		}
		if now, ok := s.filmAt(f.at); !ok || now.Ver != f.Ver || !s.needs(now) {
			p.skip(f)
		} else if p.lendTo(to, f.Ver) {
			return now, true
		}
	}
	return f, false
}

// skip forgets that a film needs a small copy, so that others get their turn when somebody
// asks again. If it does need one, it is back as soon as something changes in its folder,
// or tomorrow.
func (p *pairs) skip(f film) {
	p.mu.Lock()
	defer p.mu.Unlock()
	dir := path.Dir(f.at)
	p.lacking[dir] = slices.DeleteFunc(p.lacking[dir], func(x film) bool { return x.Ver == f.Ver })
}

// lent is for a computer that is at work on a film. ok is false if that needs no small
// copy any more. After a break, somebody else can have got it, too. Then both make a copy,
// and the first one counts.
func (s *Server) lent(rel, ver string) (f film, ok bool) {
	s.shape.RLock() // while a folder moves, it would seem to have gone
	defer s.shape.RUnlock()
	if at := s.notes.find(wire.UploadOf(ver)); at != "" {
		rel = at // somebody may have moved it
	}
	if f, ok = s.filmAt(rel); !ok || f.Ver != ver || !s.needs(f) {
		return f, false
	}
	s.pairs.mu.Lock()
	defer s.pairs.mu.Unlock()
	s.pairs.keepLocked(ver)
	return f, true
}

func (x loan) free(to string) bool {
	return time.Now().After(x.until) && !slices.Contains(x.bad, to)
}

// lendTo returns false if somebody else has just got the film.
func (p *pairs) lendTo(to, ver string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.loans[ver].free(to) {
		return false
	}
	p.keepLocked(ver)
	return true
}

func (p *pairs) keepLocked(ver string) {
	x := p.loans[ver]
	x.until = time.Now().Add(loanTime)
	p.loans[ver] = x
}

func (p *pairs) giveBack(from, ver string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if x, ok := p.loans[ver]; ok && !slices.Contains(x.bad, from) {
		p.loans[ver] = loan{bad: append(x.bad, from)}
	}
}

// needs looks once more whether a film is to get a small copy now. See pair, which does
// this for a whole folder.
func (s *Server) needs(f film) bool {
	if len(s.arrivals.allAt(f.at)) > 0 || s.pairs.why(f) != "" {
		return false
	}
	_, all, full := s.copiesFor(f.at)
	old := false
	for _, c := range all {
		if c.shows(f) {
			return false
		}
		old = old || s.nearly(c, f)
	}
	return !full && (old || len(all) == 0) // otherwise its place is taken
}
