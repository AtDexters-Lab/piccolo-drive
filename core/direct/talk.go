package direct

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/sctp"
)

// A visitor asks the same things on a straight line as through the relay, many
// at a time on one channel. page/direct.js and ask.go are the other end.
//
// The visitor sends a question as text: {"i":7,"m":"PUT","p":"v1/new/…","h":{…},"n":1048576}.
// The path begins below the link, and n is the size of what comes with it. That
// follows in binary messages, each with the number of the question in front, in
// four bytes. {"i":7,"x":true} means that nobody waits for the answer any more,
// and {"only":true} that the visitor has taken this line, and none of the others
// it may have tried with.
//
// We answer with {"i":7,"s":200,"h":{…}} and then binary messages like the
// visitor's. The last one has the highest bit set in its number. {"i":7,"e":true}
// says that the rest will not come.
type question struct {
	ID     uint32            `json:"i"`
	Method string            `json:"m,omitempty"`
	Path   string            `json:"p,omitempty"`
	Header map[string]string `json:"h,omitempty"`
	Size   int64             `json:"n,omitempty"`
	Stop   bool              `json:"x,omitempty"`
	Only   bool              `json:"only,omitempty"`
}

type answer struct {
	ID     uint32            `json:"i"`
	Status int               `json:"s,omitempty"`
	Header map[string]string `json:"h,omitempty"`
	Broken bool              `json:"e,omitempty"`
}

const (
	mostQuestions = 64      // at a time
	mostBringing  = 16      // of them that come with content
	mostContent   = 8 << 20 // of one of these
	oneMessage    = 32 << 10
	lastBit       = 1 << 31
	stuck         = time.Minute
)

type talker struct {
	*sender
	ctx   context.Context
	serve http.Handler

	mu       sync.Mutex
	all      map[uint32]*exchange
	bringing int
}

// exchange is one question and its answer.
type exchange struct {
	stop context.CancelFunc
	more chan []byte // what comes with the question
	left int64
}

// talk answers until the visitor goes away.
func talk(ctx context.Context, a *sctp.Association, s *sctp.Stream, serve http.Handler, only func()) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t := &talker{sender: newSender(a, s), ctx: ctx, serve: serve, all: map[uint32]*exchange{}}
	b := make([]byte, mostMessage)
	for {
		n, kind, err := s.ReadSCTP(b)
		if err != nil {
			return
		}
		switch kind {
		case sctp.PayloadTypeWebRTCString:
			var q question
			switch err := json.Unmarshal(b[:n], &q); {
			case err != nil:
			case q.Only:
				only()
			default:
				t.asked(q)
			}
		case sctp.PayloadTypeWebRTCBinary:
			if n > 4 {
				t.brought(binary.BigEndian.Uint32(b), b[4:n])
			}
		}
	}
}

func (t *talker) asked(q question) {
	t.mu.Lock()
	x := t.all[q.ID]
	if q.Stop || x != nil {
		t.mu.Unlock()
		if x != nil {
			x.stop()
		}
		return
	}
	if len(t.all) >= mostQuestions || q.Size > 0 && t.bringing >= mostBringing || q.Size < 0 || q.Size > mostContent || q.ID >= lastBit {
		t.mu.Unlock()
		go t.tell(answer{ID: q.ID, Broken: true})
		return
	}
	ctx, stop := context.WithCancel(t.ctx)
	x = &exchange{stop: stop, left: q.Size}
	if q.Size > 0 {
		x.more = make(chan []byte, 16)
		t.bringing++
	}
	t.all[q.ID] = x
	t.mu.Unlock()
	go t.answer(ctx, q, x)
}

// brought takes content that belongs to a question. If its answer is there
// already, nobody wants it any more.
func (t *talker) brought(id uint32, b []byte) {
	t.mu.Lock()
	x := t.all[id]
	t.mu.Unlock()
	if x == nil || x.more == nil || x.left <= 0 {
		return
	}
	b = b[:min(int64(len(b)), x.left)]
	x.left -= int64(len(b))
	select {
	case x.more <- append([]byte(nil), b...):
	case <-t.ctx.Done():
	case <-time.After(stuck):
		x.stop()
	}
	if x.left == 0 {
		close(x.more)
	}
}

func (t *talker) forget(id uint32, x *exchange) {
	x.stop()
	t.mu.Lock()
	delete(t.all, id)
	if x.more != nil {
		t.bringing--
	}
	t.mu.Unlock()
	if x.more != nil { // so that brought does not wait for us
		for {
			select {
			case _, ok := <-x.more:
				if ok {
					continue
				}
			default:
			}
			return
		}
	}
}

func (t *talker) answer(ctx context.Context, q question, x *exchange) {
	w := &reply{t: t, ctx: ctx, id: q.ID, h: http.Header{}}
	defer t.forget(q.ID, x)
	defer func() {
		if e := recover(); e != nil {
			if e != http.ErrAbortHandler {
				log.Printf("%s: %v\n%s", q.Method, e, debug.Stack())
			}
			w.err = errBroken
		}
		w.end()
	}()
	u, err := url.ParseRequestURI("/" + strings.TrimPrefix(q.Path, "/"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	r := (&http.Request{Method: q.Method, URL: u, RequestURI: u.RequestURI(), Host: "direct", RemoteAddr: "direct", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, Body: http.NoBody, ContentLength: q.Size}).WithContext(ctx)
	for k, v := range q.Header {
		r.Header.Set(k, v)
	}
	if x.more != nil {
		r.Body = &content{ctx: ctx, more: x.more}
	}
	t.serve.ServeHTTP(w, r)
}

// content is what comes with a question.
type content struct {
	ctx  context.Context
	more chan []byte
	rest []byte
}

func (c *content) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		select {
		case b, ok := <-c.more:
			if !ok {
				return 0, io.EOF
			}
			c.rest = b
		case <-c.ctx.Done():
			return 0, io.ErrUnexpectedEOF
		case <-time.After(stuck):
			return 0, io.ErrUnexpectedEOF
		}
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

func (c *content) Close() error { return nil }

var errBroken = errors.New("the rest does not come")

// reply is the way back.
type reply struct {
	t    *talker
	ctx  context.Context
	id   uint32
	h    http.Header
	said bool
	size int64  // of the content, or -1 if nobody said
	n    int64  // of it is written
	buf  []byte // four bytes for the number, and content
	err  error
}

func (w *reply) Header() http.Header { return w.h }

func (w *reply) WriteHeader(code int) {
	if w.said || code < 200 {
		return
	}
	w.said = true
	w.size = -1
	if n, err := strconv.ParseInt(w.h.Get("Content-Length"), 10, 64); err == nil {
		w.size = n
	}
	h := make(map[string]string, len(w.h))
	for k, v := range w.h {
		h[k] = strings.Join(v, ", ")
	}
	w.err = w.t.tell(answer{ID: w.id, Status: code, Header: h})
}

func (w *reply) Write(p []byte) (int, error) {
	if !w.said {
		w.WriteHeader(http.StatusOK)
	}
	n := 0
	for len(p) > 0 {
		if w.err == nil {
			w.err = w.ctx.Err()
		}
		if w.err != nil {
			return n, w.err
		}
		if len(w.buf) == 0 {
			w.buf = append(make([]byte, 0, 4+oneMessage), 0, 0, 0, 0)
		}
		k := min(len(p), cap(w.buf)-len(w.buf))
		w.buf = append(w.buf, p[:k]...)
		p, n, w.n = p[k:], n+k, w.n+int64(k)
		if len(w.buf) == cap(w.buf) {
			w.send(false)
		}
	}
	return n, w.err
}

// Flush sends what is there, for answers that come bit by bit.
func (w *reply) Flush() {
	if !w.said {
		w.WriteHeader(http.StatusOK)
	}
	if len(w.buf) > 4 {
		w.send(false)
	}
}

func (w *reply) send(last bool) {
	if len(w.buf) == 0 {
		w.buf = make([]byte, 4)
	}
	id := w.id
	if last {
		id |= lastBit
	}
	binary.BigEndian.PutUint32(w.buf, id)
	if err := w.t.put(w.ctx, sctp.PayloadTypeWebRTCBinary, w.buf); err != nil {
		w.err = err
	}
	w.buf = w.buf[:0]
}

func (w *reply) end() {
	if w.err == nil && w.ctx.Err() == nil && !w.said {
		w.WriteHeader(http.StatusOK)
	}
	if w.err == nil && w.ctx.Err() == nil && (w.size < 0 || w.size == w.n) { // less would look like all of it
		w.buf = append(w.buf, make([]byte, max(0, 4-len(w.buf)))...)
		w.send(true)
		return
	}
	if w.t.ctx.Err() == nil {
		w.t.tell(answer{ID: w.id, Broken: true})
	}
}

func (t *talker) tell(a answer) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return t.put(t.ctx, sctp.PayloadTypeWebRTCString, b)
}

// sender is what both ends send with.
type sender struct {
	a   *sctp.Association
	s   *sctp.Stream
	out chan struct{} // is full while somebody sends; the others wait in line
	low chan struct{}
}

func newSender(a *sctp.Association, s *sctp.Stream) *sender {
	t := &sender{a: a, s: s, out: make(chan struct{}, 1), low: make(chan struct{}, 1)}
	s.OnBufferedAmountLow(func() {
		select {
		case t.low <- struct{}{}:
		default:
		}
	})
	return t
}

// put sends one message as soon as there is room. More than the line can carry
// at once would only let the others wait. When ctx ends, it gives up at once.
func (t *sender) put(ctx context.Context, kind sctp.PayloadProtocolIdentifier, b []byte) error {
	since := time.Now()
	select {
	case t.out <- struct{}{}:
		defer func() { <-t.out }()
	case <-ctx.Done():
		return ctx.Err()
	}
	for ctx.Err() == nil {
		room := uint64(max(t.a.CWND(), 64<<10) + 64<<10)
		if t.s.BufferedAmount() <= room {
			_, err := t.s.WriteSCTP(b, kind)
			return err
		}
		t.s.SetBufferedAmountLowThreshold(room)
		select {
		case <-t.low:
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
			if time.Since(since) > stuck {
				return errBroken
			}
		}
	}
	return ctx.Err()
}
