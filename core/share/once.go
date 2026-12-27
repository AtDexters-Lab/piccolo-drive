package share

import (
	"net/http"
	"sync"
	"time"
)

// answers remembers what was answered to each change for a while. A computer
// that did not get an answer asks again under the same name and gets the same
// answer, so nothing happens twice.
type answers struct {
	mu   sync.Mutex
	by   map[string]*answer
	next time.Time // when to look for old ones again
}

type answer struct {
	done chan struct{}
	at   time.Time // when it was complete
	lost bool      // there is no answer, because the box is being switched off
	code int
	head http.Header
	body []byte
}

const keepAnswers = 2 * time.Minute

func (a *answer) Header() http.Header  { return a.head }
func (a *answer) WriteHeader(code int) { a.code = code }
func (a *answer) Write(b []byte) (int, error) {
	a.body = append(a.body, b...)
	return len(b), nil
}

func (as *answers) once(name string, w http.ResponseWriter, r *http.Request, do func(w http.ResponseWriter)) {
	as.mu.Lock()
	a := as.by[name]
	if a == nil {
		a = &answer{done: make(chan struct{}), code: http.StatusOK, head: http.Header{}, lost: true}
		if as.by == nil {
			as.by = map[string]*answer{}
		}
		as.by[name] = a
		as.forgetLocked()
		as.mu.Unlock()
		func() {
			defer func() {
				as.mu.Lock()
				a.at = time.Now()
				close(a.done)
				as.mu.Unlock()
			}()
			do(a)
			a.lost = false
		}()
	} else {
		as.mu.Unlock()
		select {
		case <-a.done:
		case <-r.Context().Done():
			panic(http.ErrAbortHandler) // an empty answer would mean success
		}
	}
	if a.lost {
		panic(http.ErrAbortHandler)
	}
	reply(w, a.code, a.head, a.body)
}

func (as *answers) forgetLocked() {
	now := time.Now()
	if now.Before(as.next) {
		return
	}
	as.next = now.Add(keepAnswers / 4)
	for n, x := range as.by {
		if !x.at.IsZero() && now.Sub(x.at) > keepAnswers {
			delete(as.by, n)
		}
	}
}
