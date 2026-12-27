package direct

import (
	"cmp"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/sctp"
)

// ErrBroken says that the straight line did not bring an answer. Then the usual
// way is left.
var ErrBroken = errors.New("the straight line broke")

const (
	mostUnread = 8 << 20          // of one answer
	headTime   = 40 * time.Second // until it begins
)

// asker is the visitor's end of talk.
type asker struct {
	*sender
	mu   sync.Mutex
	last uint32
	all  map[uint32]*asked
	gone bool
}

// asked is one question and what has come of its answer.
type asked struct {
	q     *asker
	id    uint32
	since time.Time
	ctx   context.Context // until it ends, for whatever reason
	quit  context.CancelFunc

	mu   sync.Mutex
	news sync.Cond // for whatever is below
	head *answer
	rest [][]byte
	n    int
	err  error // io.EOF is a good end
}

// RoundTrip makes it a way for a http.Client.
func (q *asker) RoundTrip(r *http.Request) (*http.Response, error) {
	brings := false
	defer func() {
		if r.Body != nil && !brings {
			r.Body.Close()
		}
	}()
	x := &asked{q: q, since: time.Now()}
	x.ctx, x.quit = context.WithCancel(r.Context())
	x.news.L = &x.mu
	q.mu.Lock()
	if q.gone {
		q.mu.Unlock()
		x.quit()
		return nil, ErrBroken
	}
	q.last = q.last%(lastBit-2) + 1
	x.id = q.last
	q.all[x.id] = x
	q.mu.Unlock()

	h := make(map[string]string, len(r.Header))
	for k, v := range r.Header {
		if k != "Authorization" { // who has the line has shown the key
			h[k] = strings.Join(v, ", ")
		}
	}
	// Go does this on its own connections: the list of a long folder gets a lot
	// shorter.
	packed := r.Header.Get("Accept-Encoding") == "" && r.Header.Get("Range") == "" && r.Method != "HEAD"
	if packed {
		h["Accept-Encoding"] = "gzip"
	}
	ctx := r.Context()
	stop := context.AfterFunc(ctx, func() { x.end(ctx.Err()) })
	b, err := json.Marshal(question{ID: x.id, Method: r.Method, Path: r.URL.RequestURI(), Header: h, Size: max(0, r.ContentLength)})
	if err == nil {
		err = q.put(x.ctx, sctp.PayloadTypeWebRTCString, b)
	}
	if err != nil {
		stop()
		x.end(ErrBroken)
		return nil, cmp.Or(ctx.Err(), ErrBroken)
	}
	if brings = r.Body != nil && r.ContentLength > 0; brings {
		go x.bring(r)
	} else {
		defer time.AfterFunc(headTime, func() { x.end(ErrBroken) }).Stop()
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	for x.head == nil && x.err == nil {
		x.news.Wait()
	}
	if x.head == nil {
		stop()
		return nil, x.err
	}
	a := &http.Response{StatusCode: x.head.Status, Status: strconv.Itoa(x.head.Status) + " " + http.StatusText(x.head.Status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, ContentLength: -1, Body: &rest{x, stop}, Request: r}
	for k, v := range x.head.Header {
		a.Header.Set(k, v)
	}
	if n, err := strconv.ParseInt(a.Header.Get("Content-Length"), 10, 64); err == nil {
		a.ContentLength = n
	}
	if packed && a.Header.Get("Content-Encoding") == "gzip" {
		a.Header.Del("Content-Encoding")
		a.Header.Del("Content-Length")
		a.ContentLength, a.Uncompressed, a.Body = -1, true, &unpacked{ReadCloser: a.Body}
	}
	return a, nil
}

type unpacked struct {
	io.ReadCloser
	z *gzip.Reader
}

func (u *unpacked) Read(b []byte) (n int, err error) {
	if u.z == nil {
		if u.z, err = gzip.NewReader(u.ReadCloser); err != nil {
			return 0, err
		}
	}
	return u.z.Read(b)
}

// bring sends what belongs to a question. The answer can come before all of it
// is there; then nobody wants the rest.
func (x *asked) bring(r *http.Request) {
	defer r.Body.Close()
	b := make([]byte, 4+oneMessage)
	binary.BigEndian.PutUint32(b, x.id)
	for left := r.ContentLength; left > 0 && !x.over(); {
		n, err := io.ReadFull(r.Body, b[4:4+min(left, oneMessage)])
		if err != nil {
			x.end(err)
			return
		}
		if err := x.q.put(x.ctx, sctp.PayloadTypeWebRTCBinary, b[:4+n]); err != nil {
			x.end(ErrBroken)
			return
		}
		left -= int64(n)
	}
}

func (x *asked) over() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.err != nil || x.head != nil
}

// end is for all ends, also those that nobody has wanted.
func (x *asked) end(err error) {
	x.mu.Lock()
	first := x.err == nil
	if first {
		x.err = err
		x.news.Broadcast()
	}
	x.mu.Unlock()
	if !first {
		return
	}
	x.quit()
	x.q.mu.Lock()
	delete(x.q.all, x.id)
	gone := x.q.gone
	x.q.mu.Unlock()
	if err != io.EOF && !gone { // the box need not go on
		b, _ := json.Marshal(question{ID: x.id, Stop: true})
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			x.q.put(ctx, sctp.PayloadTypeWebRTCString, b)
		}()
	}
}

// came takes a part of the answer. If nobody reads it, the whole line waits.
func (x *asked) came(b []byte) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for x.n > mostUnread && x.err == nil {
		x.news.Wait()
	}
	if x.err == nil && len(b) > 0 {
		x.rest = append(x.rest, append([]byte(nil), b...))
		x.n += len(b)
		x.news.Broadcast()
	}
}

// listen takes the answers until the line ends.
func (q *asker) listen() {
	b := make([]byte, mostMessage)
	for {
		n, kind, err := q.s.ReadSCTP(b)
		if err != nil {
			break
		}
		switch kind {
		case sctp.PayloadTypeWebRTCString:
			var a answer
			if json.Unmarshal(b[:n], &a) != nil {
				continue
			}
			if x := q.asked(a.ID); x == nil {
			} else if a.Broken {
				x.end(ErrBroken)
			} else {
				x.mu.Lock()
				x.head = &a
				x.news.Broadcast()
				x.mu.Unlock()
			}
		case sctp.PayloadTypeWebRTCBinary:
			if n < 4 {
				continue
			}
			id := binary.BigEndian.Uint32(b)
			if x := q.asked(id &^ lastBit); x != nil {
				x.came(b[4:n])
				if id&lastBit != 0 {
					x.end(io.EOF)
				}
			}
		}
	}
	q.mu.Lock()
	q.gone = true
	q.mu.Unlock()
	q.fail()
}

func (q *asker) asked(id uint32) *asked {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.all[id]
}

// fail ends all questions that are open, so that they can go the usual way.
func (q *asker) fail() {
	q.mu.Lock()
	all := make([]*asked, 0, len(q.all))
	for _, x := range q.all {
		all = append(all, x)
	}
	q.mu.Unlock()
	for _, x := range all {
		x.end(ErrBroken)
	}
}

// busy says whether somebody is waiting for an answer that should come soon.
func (q *asker) busy() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, x := range q.all {
		if time.Since(x.since) < 10*time.Second {
			return true
		}
	}
	return false
}

// rest is the content of an answer.
type rest struct {
	x    *asked
	stop func() bool
}

func (r *rest) Read(p []byte) (int, error) {
	x := r.x
	x.mu.Lock()
	defer x.mu.Unlock()
	for len(x.rest) == 0 && x.err == nil {
		x.news.Wait()
	}
	if len(x.rest) == 0 {
		return 0, x.err
	}
	n := copy(p, x.rest[0])
	if x.rest[0] = x.rest[0][n:]; len(x.rest[0]) == 0 {
		x.rest = x.rest[1:]
	}
	x.n -= n
	x.news.Broadcast()
	return n, nil
}

func (r *rest) Close() error {
	r.stop()
	r.x.end(io.ErrClosedPipe)
	r.x.mu.Lock()
	defer r.x.mu.Unlock()
	r.x.rest, r.x.n = nil, 0
	return nil
}
