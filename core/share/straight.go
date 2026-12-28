package share

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/AtDexters-Lab/piccolo-drive/core/direct"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// The relay is there so that people and the box find each other. What they
// send each other then goes straight from one to the other, when their networks
// allow it. page/direct.js and page/sw.js are the browser's part of it, and
// direct.Line is our app's.

const mostOffer = 64 << 10

// putDirect takes what a visitor says about where it can be reached, and says
// where the box can be reached. box is what the box shall do for that.
func (s *Server) putDirect(who person, w http.ResponseWriter, r *http.Request) error {
	if s.Direct == nil {
		return refuse(wire.NotFound, "there is only the usual way")
	}
	id := r.PathValue("id")
	if len(id) < 16 || len(id) > 64 {
		return refuse(wire.Bad, "which line is this?")
	}
	stillReading(w)
	b, err := io.ReadAll(io.LimitReader(r.Body, mostOffer+1))
	if err != nil || len(b) > mostOffer {
		return refuse(wire.Bad, "this is not an offer")
	}
	part := direct.Part(r.URL.Query().Get("box"))
	if part != direct.Usual && part != direct.Opens && part != direct.Tries {
		return refuse(wire.Bad, "the box cannot do that")
	}
	answer, err := s.Direct.Offer(r.Context(), id, s.called(who), string(b), part)
	if errors.Is(err, direct.ErrFull) {
		return refuse(wire.Busy, "%v", err)
	} else if err != nil {
		return refuse(wire.Bad, "%v", err)
	}
	send(w, r, http.StatusOK, wire.Straight{Answer: answer})
	return nil
}

// Straight answers those who have come straight to the box. They have shown
// the key before, with their offer.
func (s *Server) Straight() http.Handler {
	inner := s.inner()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+s.token)
		inner.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), straightKey{}, true)))
	})
}

type straightKey struct{}

// lookup returns what a visitor needs to find a straight way. Who is in the
// same network has one already.
func (s *Server) lookup(r *http.Request) []string {
	if s.Direct == nil || !far(r) && r.Context().Value(straightKey{}) == nil {
		return nil
	}
	return s.Direct.Lookup()
}

// getWorker sends the part of the page that films and downloads ask for their
// content. The browser lets it work for the whole link only if we say so.
func (s *Server) getWorker(who person, w http.ResponseWriter, r *http.Request) error {
	all, _ := assets()
	h := guarded(w)
	h.Set("Content-Type", all["sw.js"].kind)
	h.Set("Cache-Control", "no-cache")
	h.Set("Service-Worker-Allowed", "/d/"+s.token)
	h.Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'")
	reply(w, http.StatusOK, nil, all["sw.js"].plain)
	return nil
}
