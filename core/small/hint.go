package small

import (
	"path"
	"strings"
	"sync"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/films"
)

// Hint notices when an editing program lets somebody wait for films although it has
// small copies of them, because it is not set to use them.
//
// It goes by what the program opens and reads. When a film is added to a project, the
// program opens its small copy. If it is set to use small copies, it looks into it at
// once, and needs the film itself only to make the finished one. If it is not, it reads
// only the beginning or the end of the small copy, to know what it is.
//
// Somebody who only looks at a film before adding it gets the film itself in any case.
// The program opens no small copy then, and does nothing else while the film plays: if
// it is added meanwhile, the program looks into the small copy only afterwards. All this
// was measured with DaVinci Resolve 21.2.
type Hint struct {
	say func(film string)

	mu       sync.Mutex
	programs map[int]*program
}

// program is an editing program that runs.
type program struct {
	open int       // how many films and small copies
	shut time.Time // when it closed the last one

	// In this project:
	has   map[string]bool      // films of which it has opened the small copy
	looks map[string]time.Time // when somebody last looked at a film without adding it
	uses  bool                 // small copies

	told bool // that it does not use them, and it has used none since

	since, until time.Time     // somebody waits since then, and this is counted until then
	waited       time.Duration // in this time
}

// Somebody is held up when limit out of span was spent on waiting for films. What
// comes within short does not disturb anybody.
const span, limit, short = 10 * time.Second, 5 * time.Second, 100 * time.Millisecond

// A program that has nothing open for longer than this has changed the project. Resolve
// took 240 ms for that at least, and has nothing open for up to 45 ms at other times.
const change = 150 * time.Millisecond

// Somebody who looks at a film has stopped when nothing of it was read for this long.
// While it plays and people wait for it, Resolve reads on within 200 ms.
const rest = 2 * time.Second

// NewHint begins to look out. say is called with one of the films that somebody waits
// for: once, and again only if the program has used small copies in between.
func NewHint(say func(film string)) *Hint {
	return &Hint{say: say, programs: map[int]*program{}}
}

// Use is a film or a small copy that a program has open.
type Use struct {
	h     *Hint
	by    *program
	film  string // where the film is, also for a small copy
	small bool
	size  int64
}

// Open has to hear of every file that an editing program opens. id tells one that
// runs from the others. It returns nil for anything but films and small copies.
func (h *Hint) Open(id int, p string, size int64) *Use {
	u := &Use{h: h, film: p, size: size}
	if !films.Wanted(p) {
		dir := path.Dir(p)
		if !strings.EqualFold(path.Base(dir), films.Folder) || !films.Kind(p) {
			return nil
		}
		u.film, u.small = path.Join(path.Dir(dir), path.Base(p)), true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if u.by = h.programs[id]; u.by == nil {
		u.by = &program{}
		h.programs[id] = u.by
	}
	if u.by.open == 0 && time.Since(u.by.shut) > change {
		u.by.has, u.by.looks, u.by.uses = map[string]bool{}, map[string]time.Time{}, false
	}
	u.by.open++
	if u.small {
		u.by.has[strings.ToLower(films.Stem(u.film))] = true
	}
	return u
}

// Close says that the program has closed it.
func (u *Use) Close() {
	u.h.mu.Lock()
	defer u.h.mu.Unlock()
	u.by.open--
	u.by.shut = time.Now()
}

// Read says that the program got something from there for which it has waited since
// began.
func (u *Use) Read(began time.Time, off int64) {
	if edge := u.size / 20; off < edge || off > u.size-edge {
		return // there it says what kind of film this is, and where its pictures are
	}
	now, by := time.Now(), u.by
	u.h.mu.Lock()
	defer u.h.mu.Unlock()
	if u.small {
		by.uses, by.told = true, false
		return
	}
	if by.uses || by.told {
		return
	}
	film := strings.ToLower(films.Stem(u.film))
	if !by.has[film] || began.Sub(by.looks[film]) < rest {
		by.looks[film] = now
		return
	}
	if now.Sub(began) < short {
		return
	}
	if began.Sub(by.since) > span {
		by.since, by.until, by.waited = began, began, 0
	}
	if began.Before(by.until) {
		began = by.until // programs read several parts at the same time, but people wait only once
	}
	if now.After(began) {
		by.waited += now.Sub(began)
		by.until = now
	}
	if by.waited >= limit {
		by.since, by.told = time.Time{}, true
		go u.h.say(u.film)
	}
}
