package share

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base32"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Whoever opens the link in a browser gets the disk as a file explorer. The
// page asks for the same things as our app does. It shows the key in the
// address, because a film or a picture on a page cannot carry it in any other
// way, and no other site can know it.

//go:embed page
var pageFiles embed.FS

// asset is a part of the page that is the same for every disk.
type asset struct {
	kind         string
	plain, small []byte
}

// assets returns them all, and the folder in the address that they have. It has
// another name in every version, so browsers can keep them for good.
var assets = sync.OnceValues(func() (map[string]asset, string) {
	kinds := map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml", ".png": "image/png", ".woff2": "font/woff2", ".html": "text/html; charset=utf-8", ".txt": "text/plain; charset=utf-8"}
	all, h := map[string]asset{}, sha256.New()
	files, err := pageFiles.ReadDir("page")
	if err != nil {
		panic(err)
	}
	for _, f := range files {
		b, err := pageFiles.ReadFile("page/" + f.Name())
		if err != nil {
			panic(err)
		}
		h.Write(b)
		a := asset{kind: kinds[path.Ext(f.Name())], plain: b}
		if strings.Contains(a.kind, "utf-8") || strings.Contains(a.kind, "svg") {
			var z bytes.Buffer
			w, _ := gzip.NewWriterLevel(&z, gzip.BestCompression)
			w.Write(b)
			w.Close()
			a.small = z.Bytes()
		}
		all[f.Name()] = a
	}
	return all, "/a/" + strings.ToLower(base32.StdEncoding.EncodeToString(h.Sum(nil)[:5]))
})

func getAsset(w http.ResponseWriter, r *http.Request) {
	all, at := assets()
	a, ok := all[r.PathValue("file")]
	if !ok || strings.HasPrefix(a.kind, "text/html") {
		sorry(w, r)
		return
	}
	h := guarded(w)
	h.Set("Content-Type", a.kind)
	h.Set("Vary", "Accept-Encoding")
	if h.Set("Cache-Control", "no-store"); path.Dir(r.URL.Path) == at {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	b := a.plain
	if a.small != nil && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		h.Set("Content-Encoding", "gzip")
		b = a.small
	}
	reply(w, http.StatusOK, nil, b)
}

// guarded sets what every answer to a browser has.
func guarded(w http.ResponseWriter) http.Header {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer") // the address is the key
	h.Set("X-Robots-Tag", "noindex, nofollow")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	return h
}

func guardedPage(w http.ResponseWriter) {
	h := guarded(w)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "private, no-cache")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self' blob: data:; media-src 'self' blob:; connect-src 'self'; worker-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
}

// sorry is for everybody without the right link.
func sorry(w http.ResponseWriter, r *http.Request) {
	excuse(w, http.StatusNotFound, "This link does not work any more", "Perhaps a part of it got lost on the way. Copy all of it from the message, or ask the person who sent it for a new one.")
}

func excuse(w http.ResponseWriter, code int, title, text string) {
	all, at := assets()
	guardedPage(w)
	reply(w, code, nil, []byte(strings.NewReplacer("{{a}}", at, "{{title}}", title, "{{text}}", text).Replace(string(all["sorry.html"].plain))))
}

// byLink answers everything below /d/ and the key.
func (s *Server) byLink(inner http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, rest := r.PathValue("key"), r.PathValue("rest")
		if subtle.ConstantTimeCompare([]byte(key), []byte(s.token)) != 1 {
			sorry(w, r)
			return
		}
		guarded(w)
		u := *r.URL
		u.Path, u.RawPath = "/"+rest, ""
		if rest == "" {
			u.Path = "/page"
		}
		in := r.WithContext(r.Context())
		in.URL, in.Header = &u, r.Header.Clone()
		in.Header.Set("Authorization", "Bearer "+key)
		inner.ServeHTTP(w, in)
	}
}

// opening is what the page knows from the beginning, so it need not ask before
// it can show something.
type opening struct {
	wire.Hello
	Key   string  `json:"key,omitempty"`   // how our app recognises the disk
	App   string  `json:"app,omitempty"`   // where it can be had
	Whole int64   `json:"whole,omitempty"` // the largest file that can be downloaded, if there is a limit
	Start string  `json:"start"`           // the folder it begins with
	First string  `json:"first,omitempty"`
	Dirs  []sight `json:"dirs"`
}

func (s *Server) opening(who person, r *http.Request) opening {
	o := opening{Hello: s.greeting(r), Key: s.Key, App: s.App, Start: "/"}
	if s.Public != nil {
		o.Whole = s.Public.whole
	}
	top, err := s.list(who, ".")
	if err != nil {
		return o // the page asks again
	}
	all := []wire.Listing{top}
	begin := top
	var only []wire.Entry
	for _, e := range top.Entries {
		if !e.Hidden {
			only = append(only, e)
		}
	}
	if len(only) == 1 && only[0].Dir { // the disk is about one thing
		if l, err := s.list(who, only[0].Name); err == nil {
			begin = l
			all = append(all, l)
		}
	}
	o.Start = begin.Path
	if s.first() {
		o.First = "/" + s.First
	}
	o.Dirs = s.sights(append(all, s.inside(who, begin)...))
	return o
}

// first says whether there is something to see for somebody new.
func (s *Server) first() bool {
	fi, err := s.root.Stat(s.First)
	return err == nil && fi.Mode().IsRegular()
}

var goodHost = regexp.MustCompile(`^[A-Za-z0-9.:-]{1,253}$`)

// getPage sends the page. The first part goes out before the disk is asked:
// it may be asleep, and until it answers the browser can fetch the rest.
func (s *Server) getPage(who person, w http.ResponseWriter, r *http.Request) error {
	switch s.Public.why() {
	case whyFull:
		excuse(w, http.StatusServiceUnavailable, "This disk has too many visitors right now", "Please try again later.")
		return nil
	case whyBusy:
		excuse(w, http.StatusServiceUnavailable, "Somebody is working on this disk right now", "Visitors can look at it again afterwards. Please try again in a few minutes.")
		return nil
	}
	all, at := assets()
	card, title, about := "", s.name, "Open it to browse the folders and play the films."
	if s.first() {
		title, about = strings.TrimSuffix(path.Base(s.First), path.Ext(s.First)), "Watch it, then open the disk yourself."
	}
	if goodHost.MatchString(r.Host) {
		if _, err := s.root.Stat(cardFile); err == nil {
			card = `<meta property="og:image" content="https://` + r.Host + "/d/" + s.token + `/card.jpg">` + "\n" + `<meta name="twitter:card" content="summary_large_image">`
		}
	}
	fill := strings.NewReplacer("{{a}}", at, "{{name}}", html.EscapeString(s.name), "{{title}}", html.EscapeString(title), "{{about}}", about, "{{card}}", card)
	before, after, _ := strings.Cut(string(all["page.html"].plain), "{{data}}")
	guardedPage(w)
	h := w.Header()
	h.Set("Vary", "Accept-Encoding")
	flush := http.NewResponseController(w).Flush
	var out io.Writer = w
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		h.Set("Content-Encoding", "gzip")
		z, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		defer z.Close()
		out, flush = z, func() error { z.Flush(); return http.NewResponseController(w).Flush() }
	}
	stillWriting(w)
	io.WriteString(out, fill.Replace(before))
	if r.Method == http.MethodHead {
		return nil
	}
	flush()
	b, err := json.Marshal(s.opening(who, r)) // it writes < as \u003c
	if err != nil {
		b = []byte("null")
	}
	stillWriting(w)
	out.Write(b)
	io.WriteString(out, fill.Replace(after))
	return nil
}

const cardFile = looksDir + "/card.jpg"

func (s *Server) getCard(who person, w http.ResponseWriter, r *http.Request) error {
	s.sendWhole(w, r, cardFile)
	return nil
}

// find looks for files and folders by a part of their name, everywhere on the
// disk, for a moment.
func (s *Server) getFind(who person, w http.ResponseWriter, r *http.Request) error {
	const most, long = 200, 4 * time.Second
	want := strings.ToLower(strings.TrimSpace(arg(r, "q")))
	if len(want) < 1 || len(want) > 200 {
		return refuse(wire.Bad, "what?")
	}
	ctx, cancel := context.WithTimeout(r.Context(), long)
	defer cancel()
	var hits []wire.Listing
	n := 0
	for next := []string{"."}; len(next) > 0 && n < most && ctx.Err() == nil; next = next[1:] {
		l, err := s.list(who, next[0])
		if err != nil {
			continue
		}
		hit := wire.Listing{Path: l.Path}
		for _, e := range l.Entries {
			if e.Hidden {
				continue
			}
			if e.Dir {
				next = append(next, path.Join(next[0], e.Name))
			}
			if n < most && strings.Contains(strings.ToLower(e.Name), want) {
				hit.Entries = append(hit.Entries, e)
				n++
			}
		}
		if len(hit.Entries) > 0 {
			hits = append(hits, hit)
		}
	}
	send(w, r, 200, s.sights(hits))
	return nil
}
