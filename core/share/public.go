package share

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/direct"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Public is for a link that everybody can have, such as one on a website. All
// visitors together get a part of the line, and an even smaller one while a
// program that goes first is at work. Whoever is inside is never refused
// anything because of these limits, it only takes longer.
type Public struct {
	limits

	mu    sync.Mutex
	all   map[string]*taker
	queue []*waiter
	going bool      // somebody is letting the queue through
	turn  int64     // of the last one that went out
	next  time.Time // when the line has room for another one

	// The program that goes first was at work when we looked. So long after it everybody
	// gets less, and after more than two times nobody new comes in.
	seen        [3]time.Time
	until, shut time.Time

	relayed bucket // for everybody together
}

// limits are above what somebody does who looks around: the film on our
// demonstration disk has 81 MB and needs 2.5 Mbit/s.
type limits struct {
	speed, slow float64       // bytes a second, for all together
	works       float64       // so much of a processor means that somebody works there
	every       time.Duration // how often to look for that
	rest        time.Duration // how long nobody comes in after it
	most        int           // visitors at a time
	whole       int64         // the largest file somebody can download
	each        bucket        // what goes through our relays for one visitor
}

const (
	still    = 20 * time.Second // who has got nothing for so long does not count
	aLot     = 1 << 20          // less than that is only a look at the page, or news
	aFilm    = 100e6
	words    = 50e6 // so much of what we say ourselves goes through a relay when nothing is left
	onePiece = 32 << 10
)

func NewPublic() *Public {
	return &Public{
		limits: limits{speed: 20e6 / 8, slow: 3e6 / 8, works: .05, every: 2 * time.Second, rest: 20 * time.Second, most: 8, whole: 200e6, each: bucket{most: 1e9, day: 500e6}},
		all:    map[string]*taker{},
		// No day has more than 10 GB, and whoever copies all day long does not take it from the others.
		relayed: bucket{most: 5e9, day: 5e9},
	}
}

// Behind slows visitors down while another program is at work, until ctx ends.
// file is where the system counts its time, a cpu.stat.
func (p *Public) Behind(ctx context.Context, file string) error {
	was, err := timeOf(file)
	if err != nil {
		return err
	}
	go func() {
		at := time.Now()
		for t := time.NewTicker(p.every); ; {
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			is, err := timeOf(file)
			now := time.Now()
			// While the program is not there, it is not at work. When it comes back, it counts from the beginning.
			if err == nil && (is-was).Seconds() > p.works*now.Sub(at).Seconds() {
				p.mu.Lock()
				p.until = now.Add(p.rest)
				// Every 5 minutes it signs something for our server, which takes the TV box a second. Nobody works then.
				p.seen = [3]time.Time{p.seen[1], p.seen[2], now}
				if now.Sub(p.seen[0]) < p.rest {
					p.shut = p.until
				}
				p.mu.Unlock()
			}
			was, at = is, now
		}
	}()
	return nil
}

func timeOf(file string) (time.Duration, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, err
	}
	var n int64 // on the TV box an int is full after 36 minutes
	if _, err := fmt.Sscanf(string(b), "usage_usec %d", &n); err != nil {
		return 0, fmt.Errorf("%s is not a cpu.stat: %w", file, err)
	}
	return time.Duration(n) * time.Microsecond, nil
}

// bucket is what may be sent at once. It fills up again evenly, by so much a day.
type bucket struct {
	most, day, gone float64
	at              time.Time
}

func (b *bucket) left(now time.Time) float64 {
	b.gone = max(0, b.gone-b.day*now.Sub(b.at).Hours()/24)
	b.at = now
	return b.most - b.gone
}

// take returns how long n more bytes have to wait: until no more than so many are missing.
func (b *bucket) take(n int, missing float64, now time.Time) time.Duration {
	left := b.left(now) - float64(n)
	b.gone += float64(n)
	return time.Duration(max(0, -left-missing) / b.day * 24 * float64(time.Hour))
}

// taker is a visitor who is being sent something: a computer that says which
// one it is, or a connection.
type taker struct {
	open    int
	got     int64 // without a break
	last    time.Time
	turn    int64
	relayed bucket
}

func (p *Public) enter(who person, r *http.Request) (v *taker, leave func()) {
	key := cmp.Or(who.device, direct.Visitor(r.Context()))
	if g, ok := r.Context().Value(guestKey{}).(*guest); ok && key == "" {
		key = fmt.Sprint(g.number)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for k, x := range p.all {
		if x.open == 0 && now.Sub(x.last) > still && x.relayed.left(now) == p.each.most {
			delete(p.all, k)
		}
	}
	if v = p.all[key]; v == nil {
		v = &taker{relayed: p.each}
		p.all[key] = v
	}
	v.open++
	return v, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		v.open--
	}
}

// Why nobody new is let in.
const (
	whyFull = "full"
	whyBusy = "busy" // somebody works on the disk
)

func (p *Public) why() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now, n := time.Now(), 0
	if now.Before(p.shut) {
		return whyBusy
	}
	for _, v := range p.all {
		if v.got > aLot && now.Sub(v.last) < still {
			n++
		}
	}
	if n >= p.most || p.relayed.left(now) < aFilm*float64(n+1) { // there has to be enough for those who are inside, too
		return whyFull
	}
	return ""
}

// waiter is a part of an answer that waits for its turn.
type waiter struct {
	turn int64
	n    int
	out  chan struct{}
}

// pay counts n more bytes that go through our relays, because those cost money. If
// too much has gone already, content waits until there is enough again.
func (p *Public) pay(ctx context.Context, v *taker, n int, content bool) error {
	missing := float64(words)
	if content {
		missing = 0
	}
	p.mu.Lock()
	now := time.Now()
	d := max(p.relayed.take(n, missing, now), v.relayed.take(n, missing, now))
	p.mu.Unlock()
	if d == 0 {
		return nil
	}
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.relayed.gone -= float64(n)
	v.relayed.gone -= float64(n)
	return ctx.Err()
}

// wait returns when n more bytes may go to a visitor. Whoever has had least is
// next, however many files somebody else reads at the same time.
func (p *Public) wait(ctx context.Context, v *taker, n int) error {
	p.mu.Lock()
	now := time.Now()
	if now.Sub(v.last) >= still {
		v.got = 0
	}
	v.got += int64(n)
	v.last = now
	v.turn = max(v.turn, p.turn) + int64(n)
	x := &waiter{v.turn, n, make(chan struct{})}
	p.queue = append(p.queue, x)
	if !p.going {
		p.going = true
		go p.let()
	}
	p.mu.Unlock()
	select {
	case <-x.out:
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		p.queue = slices.DeleteFunc(p.queue, func(y *waiter) bool { return y == x })
		p.mu.Unlock()
		return ctx.Err()
	}
}

func (p *Public) let() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.queue) > 0 {
		now := time.Now()
		if d := p.next.Sub(now); d > 0 {
			p.mu.Unlock()
			time.Sleep(d)
			p.mu.Lock()
			continue
		}
		i := 0
		for k, x := range p.queue {
			if x.turn < p.queue[i].turn {
				i = k
			}
		}
		x, speed := p.queue[i], p.speed
		if now.Before(p.until) {
			speed = p.slow
		}
		p.queue = slices.Delete(p.queue, i, i+1)
		p.turn = x.turn - int64(x.n)
		if early := now.Add(-20 * time.Millisecond); p.next.Before(early) { // so much may be made up for
			p.next = early
		}
		p.next = p.next.Add(time.Duration(float64(x.n) / speed * float64(time.Second)))
		close(x.out)
	}
	p.going = false
}

// slowly is what an answer to a visitor goes through.
type slowly struct {
	http.ResponseWriter
	p              *Public
	v              *taker
	ctx            context.Context
	relay, content bool
}

// limited returns it for one of them, and what is to be called at the end.
func (p *Public) limited(who person, w http.ResponseWriter, r *http.Request) (http.ResponseWriter, func()) {
	if p == nil {
		return w, func() {}
	}
	v, leave := p.enter(who, r)
	return &slowly{w, p, v, r.Context(), far(r), content.MatchString(r.URL.Path)}, leave
}

// content is not what we say ourselves, such as that there are too many visitors.
var content = regexp.MustCompile(`^/(v1/file$|f/|look/|card\.jpg$)`)

func (x *slowly) Unwrap() http.ResponseWriter { return x.ResponseWriter }
func (x *slowly) Flush()                      { http.NewResponseController(x.ResponseWriter).Flush() }

func (x *slowly) Write(b []byte) (n int, err error) {
	for n < len(b) && err == nil {
		some := b[n:min(len(b), n+onePiece)]
		if x.relay {
			err = x.p.pay(x.ctx, x.v, len(some), x.content)
		}
		if err == nil {
			err = x.p.wait(x.ctx, x.v, len(some))
		}
		if err == nil {
			stillWriting(x.ResponseWriter)
			k := 0
			k, err = x.ResponseWriter.Write(some)
			n += k
		}
	}
	return n, err
}

// getOpen says whether somebody new is let in, so that a website shows the link
// only then. With the file closed the owner keeps it off the website, and the
// link works all the same.
func (s *Server) getOpen(who person, w http.ResponseWriter, r *http.Request) error {
	why := s.Public.why()
	if _, err := s.root.Stat(own + "/closed"); err == nil {
		why = "closed"
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	send(w, r, 200, struct {
		Open bool   `json:"open"`
		Why  string `json:"why,omitempty"`
	}{why == "", why})
	return nil
}

// getTold notes whether a film plays in a browser without a worker, such as the
// one inside Instagram on an iPhone (page/pieces.js). We cannot try them all, so
// this is how we hear of it. It does not say who the visitor is.
func (s *Server) getTold(who person, w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	if s.Public == nil || !endings.MatchString(q.Get("how")) {
		return refuse(wire.Bad, "nobody asks for that")
	}
	where := "elsewhere"
	if q.Get("inside") == "1" {
		where = "inside an app on an iPhone"
	}
	log.Printf("a film in a browser without a worker, %s: %s", where, q.Get("how"))
	send(w, r, http.StatusOK, struct{}{})
	return nil
}

var endings = regexp.MustCompile(`^(plays|line|gone|big|kind|old|refused|stuck|broken)$`)
