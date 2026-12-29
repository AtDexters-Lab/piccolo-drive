// Package link is the part that runs on somebody's computer. It makes a disk
// behind a link look like a disk that is right here: folders open at once,
// files are fetched piece by piece as programs read them, and what is saved
// goes out in the background.
package link

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/direct"
	"github.com/AtDexters-Lab/piccolo-drive/core/films"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Refused is an answer from the box that says no. Any other error means the
// box could not be reached.
type Refused struct{ wire.Problem }

func (e *Refused) Error() string { return e.Code + ": " + e.Text }

// Is reports whether the box refused with this code.
func Is(err error, code string) bool {
	var r *Refused
	return errors.As(err, &r) && r.Code == code
}

var (
	// ErrLink says that something is not a whole link.
	ErrLink = errors.New("this is not a complete Piccolo link")
	// ErrOtherBox says that the link belongs to another box than the one that
	// answers there.
	ErrOtherBox = errors.New("this is not the box the link belongs to")
)

// Remote talks to one disk behind one link.
type Remote struct {
	base   string
	token  string
	name   string
	device string
	hc     *http.Client
	line   *direct.Line // which hc uses
	usual  *http.Client // always the usual way
	heard  atomic.Int64 // counts the answers
}

// Dial prepares a link such as https://host/d/token#key. It does not connect
// yet.
func Dial(link, name, device string) (*Remote, error) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return nil, ErrLink
	}
	token, ok := strings.CutPrefix(u.Path, "/d/")
	if !ok || token == "" || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return nil, ErrLink
	}
	tc := &tls.Config{ServerName: u.Hostname(), ClientSessionCache: tls.NewLRUClientSessionCache(32)}
	if u.Fragment != "" && !strings.HasPrefix(u.Fragment, "/") { // with / it is a folder: they copied it from a browser
		// The link says which key the disk has. Then it does not matter who
		// vouches for it, or whether somebody's clock is wrong.
		want, err := base64.RawURLEncoding.DecodeString(u.Fragment)
		if err != nil || len(want) != sha256.Size {
			return nil, ErrLink
		}
		tc.InsecureSkipVerify = true
		tc.VerifyConnection = func(cs tls.ConnectionState) error {
			if got := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo); !bytes.Equal(got[:], want) {
				return ErrOtherBox
			}
			return nil
		}
	}
	d := &net.Dialer{Timeout: 8 * time.Second, KeepAlive: 15 * time.Second}
	t := &http.Transport{
		DialContext:           d.DialContext,
		TLSClientConfig:       tc,
		TLSHandshakeTimeout:   10 * time.Second,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{}, // one connection per read
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       100 * time.Second,
		ResponseHeaderTimeout: 40 * time.Second,
		ReadBufferSize:        64 << 10,
		WriteBufferSize:       64 << 10,
	}
	r := &Remote{base: u.Scheme + "://" + u.Host, token: token, name: name, device: device, usual: &http.Client{Transport: t}}
	r.line = direct.NewLine(t, r.say)
	r.hc = &http.Client{Transport: r.line}
	return r, nil
}

// say tells the box how to find us, and brings back how to find the box.
func (r *Remote) say(ctx context.Context, id, offer string, part direct.Part) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	q := url.Values{}
	if part != direct.Usual {
		q.Set("box", string(part))
	}
	req, err := r.request(ctx, "PUT", "/v1/direct/"+id, q, strings.NewReader(offer))
	if err != nil {
		return "", err
	}
	var s wire.Straight
	err = answered(r.usual.Do, req, &s)
	return s.Answer, err
}

// Ask finds out which disk is behind a link.
func Ask(ctx context.Context, link, name, device string) (h wire.Hello, err error) {
	r, err := Dial(link, name, device)
	if err != nil {
		return h, err
	}
	defer r.hc.CloseIdleConnections()
	return r.Hello(ctx)
}

func (r *Remote) request(ctx context.Context, method, path string, q url.Values, body io.Reader) (*http.Request, error) {
	u := r.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set(wire.HeaderName, url.PathEscape(r.name))
	req.Header.Set(wire.HeaderDevice, r.device)
	return req, nil
}

func refusal(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	p := wire.Problem{}
	if json.Unmarshal(b, &p) != nil || p.Code == "" {
		return fmt.Errorf("the box answered %s", resp.Status)
	}
	return &Refused{p}
}

// ask sends a short request and reads a short answer.
func (r *Remote) ask(ctx context.Context, wait time.Duration, method, path string, q url.Values, out any) error {
	return r.askOnce(ctx, wait, "", method, path, q, out)
}

// change asks the box to change something. When the answer gets lost it asks
// again, for a while. The box knows the request by its name and does it once. If
// it has been started again meanwhile, it can still tell that this one is not new.
func (r *Remote) change(ctx context.Context, path string, q url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, Patience)
	defer cancel()
	once := newID()
	for pause := 100 * time.Millisecond; ; pause = min(2*pause, 2*time.Second) {
		err := r.askOnce(ctx, askWait, once, "POST", path, q, out)
		var no *Refused
		if err == nil || errors.As(err, &no) {
			return err
		}
		q.Set("again", "1")
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return err
		}
	}
}

func (r *Remote) askOnce(ctx context.Context, wait time.Duration, once, method, path string, q url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	req, err := r.request(ctx, method, path, q, nil)
	if err != nil {
		return err
	}
	if once != "" {
		req.Header.Set(wire.HeaderOnce, once)
	}
	return answered(r.do, req, out)
}

func (r *Remote) do(req *http.Request) (*http.Response, error) {
	resp, err := r.hc.Do(req)
	if err == nil {
		r.heard.Add(1)
	}
	return resp, err
}

// rest waits before something is tried again. It ends early, and says so, once
// anything else has got through, because then the line is there again.
func (r *Remote) rest(ctx context.Context, pause time.Duration) bool {
	for heard, end := r.heard.Load(), time.Now().Add(pause); time.Now().Before(end); {
		select {
		case <-time.After(min(500*time.Millisecond, time.Until(end))):
		case <-ctx.Done():
			return false
		}
		if r.heard.Load() != heard {
			return true
		}
	}
	return false
}

func answered(do func(*http.Request) (*http.Response, error), req *http.Request, out any) error {
	resp, err := do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return refusal(resp)
	}
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

const askWait = 12 * time.Second

func (r *Remote) Hello(ctx context.Context) (h wire.Hello, err error) {
	err = r.ask(ctx, askWait, "GET", "/v1/hello", nil, &h)
	return
}

// Dir lists a folder, or the folders right inside it.
func (r *Remote) Dir(ctx context.Context, p string, inside bool) (l []wire.Listing, err error) {
	q := url.Values{"p": {p}}
	if inside {
		q.Set("deep", "1")
	}
	err = r.ask(ctx, 25*time.Second, "GET", "/v1/dir", q, &l)
	return
}

func (r *Remote) Stat(ctx context.Context, p string) (e wire.Entry, err error) {
	err = r.ask(ctx, askWait, "GET", "/v1/stat", url.Values{"p": {p}}, &e)
	return
}

func (r *Remote) Changes(ctx context.Context, epoch string, since uint64) (c wire.Changes, err error) {
	err = r.ask(ctx, 40*time.Second, "GET", "/v1/changes", url.Values{"epoch": {epoch}, "since": {strconv.FormatUint(since, 10)}}, &c)
	return
}

func (r *Remote) Mkdir(ctx context.Context, p string) (e wire.Entry, err error) {
	err = r.change(ctx, "/v1/mkdir", url.Values{"p": {p}}, &e)
	return
}

// Back makes a folder again that somebody has removed or renamed while a file was on its
// way there. The box may remove it when that file finds its place elsewhere.
func (r *Remote) Back(ctx context.Context, p string) error {
	return r.change(ctx, "/v1/mkdir", url.Values{"p": {p}, "back": {"1"}}, nil)
}

// Remove deletes the versions of a file that are named in ver, or an empty
// folder. quiet is explained at Moving.
func (r *Remote) Remove(ctx context.Context, p, ver string, dir, quiet bool) error {
	q := url.Values{"p": {p}, "v": {ver}}
	set(q, "dir", dir)
	set(q, "quiet", quiet)
	return r.change(ctx, "/v1/remove", q, nil)
}

// MakeWay deletes a file because our app has a newer one for its place. It is not that
// somebody does not want it any more.
func (r *Remote) MakeWay(ctx context.Context, p, ver string) error {
	return r.change(ctx, "/v1/remove", url.Values{"p": {p}, "v": {ver}, "newer": {"1"}}, nil)
}

func set(q url.Values, key string, v bool) {
	if v {
		q.Set(key, "1")
	}
}

// SetTime changes when an added file was last modified.
func (r *Remote) SetTime(ctx context.Context, p, ver string, ms int64) (e wire.Entry, err error) {
	err = r.change(ctx, "/v1/time", url.Values{"p": {p}, "v": {ver}, "mtime": {strconv.FormatInt(ms, 10)}}, &e)
	return
}

// Moving describes a rename.
type Moving struct {
	From, To string
	Seen     string // the versions known here of what moves
	Over     string // and of what it replaces
	Replace  bool
	Only     bool // a version that is not in Seen stays where it is
	Quiet    bool // a program does this, so a new file will be there in a moment
}

func (r *Remote) Move(ctx context.Context, m Moving) (e wire.Entry, err error) {
	q := url.Values{"p": {m.From}, "to": {m.To}, "v": {m.Seen}, "over": {m.Over}}
	set(q, "replace", m.Replace)
	set(q, "only", m.Only)
	set(q, "quiet", m.Quiet)
	err = r.change(ctx, "/v1/move", q, &e)
	return
}

// New announces a file that is about to be sent.
func (r *Remote) New(ctx context.Context, id, p string, size, mtime int64, replace bool, base, from string) (u wire.Upload, err error) {
	q := url.Values{"id": {id}, "p": {p}, "size": {strconv.FormatInt(size, 10)}, "mtime": {strconv.FormatInt(mtime, 10)}}
	if replace {
		q.Set("replace", "1")
	}
	if base != "" {
		q.Set("base", base)
	}
	if from != "" {
		q.Set("from", from)
	}
	err = r.ask(ctx, askWait, "POST", "/v1/new", q, &u)
	return
}

// Arrived asks which parts of an upload the box already has.
// Nothing with a lower number than n can change that any more.
func (r *Remote) Arrived(ctx context.Context, id string, n int64) (a wire.Arrived, err error) {
	err = r.ask(ctx, askWait, "GET", "/v1/new/"+id, url.Values{"n": {strconv.FormatInt(n, 10)}}, &a)
	return
}

// Done says that all parts were sent. Where nothing was sent, the first keep
// bytes come from the older version base. The box may need a while to write a
// large file to a slow disk.
func (r *Remote) Done(ctx context.Context, id string, n int64, p string, size, mtime, have, keep int64, base string) (l wire.Landed, err error) {
	q := url.Values{"p": {p}, "n": {strconv.FormatInt(n, 10)}, "size": {strconv.FormatInt(size, 10)}, "mtime": {strconv.FormatInt(mtime, 10)}, "have": {strconv.FormatInt(have, 10)}, "keep": {strconv.FormatInt(keep, 10)}, "from": {base}}
	err = r.ask(ctx, 38*time.Second, "POST", "/v1/new/"+id+"/done", q, &l)
	return
}

func (r *Remote) Abandon(ctx context.Context, id string, unfinished bool) error {
	p := "/v1/new/" + id
	if unfinished {
		p += "?unfinished=1"
	}
	return r.ask(ctx, askWait, "DELETE", p, nil, nil)
}

// Lacking asks for a film that has no small copy and has at most so many bytes. Its path
// is empty if there is none, or if this computer is not in the same home as the disk.
func (r *Remote) Lacking(ctx context.Context, room int64) (l wire.Landed, err error) {
	err = r.ask(ctx, askWait, "POST", "/v1/film", url.Values{"room": {strconv.FormatInt(room, 10)}}, &l)
	return
}

// StillLacking says that this computer is at work on such a film, and returns where that
// is now. It has gone if it needs no small copy any more.
func (r *Remote) StillLacking(ctx context.Context, p, ver string) (l wire.Landed, err error) {
	err = r.ask(ctx, askWait, "POST", "/v1/film", url.Values{"p": {p}, "v": {ver}}, &l)
	return
}

// GiveBack says that this computer could not make a small copy of such a film.
func (r *Remote) GiveBack(ctx context.Context, ver string) error {
	return r.ask(ctx, askWait, "POST", "/v1/film", url.Values{"v": {ver}, "bad": {"1"}}, nil)
}

// NoCopy says that films with this content are to have no small copy, and why.
func (r *Remote) NoCopy(ctx context.Context, content films.ID, why string) error {
	return r.ask(ctx, askWait, "POST", "/v1/film", url.Values{"none": {content.String()}, "why": {why}}, nil)
}

// patience cancels a transfer when nothing has moved for a while.
type patience struct {
	io.Reader
	t    *time.Timer
	wait time.Duration
}

func (p *patience) Read(b []byte) (int, error) {
	n, err := p.Reader.Read(b)
	p.t.Reset(p.wait)
	return n, err
}

// Send uploads one part of a file. size is how long the file is now, or -1 while
// a program still adds to it. holes says that something before the part comes
// later or never, so the box need not wait for that.
func (r *Remote) Send(ctx context.Context, id string, n, at, size int64, holes bool, part *io.SectionReader) (u wire.Upload, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t := time.AfterFunc(30*time.Second, cancel)
	defer t.Stop()
	q := url.Values{"n": {strconv.FormatInt(n, 10)}, "at": {strconv.FormatInt(at, 10)}, "size": {strconv.FormatInt(size, 10)}}
	if holes {
		q.Set("holes", "1")
	}
	req, err := r.request(ctx, "PUT", "/v1/new/"+id, q, &patience{part, t, 30 * time.Second})
	if err != nil {
		return u, err
	}
	req.ContentLength = part.Size()
	resp, err := r.do(req)
	if err != nil {
		return u, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return u, refusal(resp)
	}
	return u, json.NewDecoder(resp.Body).Decode(&u)
}

// body is a running read. It gives up when the line goes quiet.
type body struct {
	io.Reader
	c      io.Closer
	t      *time.Timer
	cancel context.CancelFunc
}

func (b *body) Close() error {
	b.t.Stop()
	err := b.c.Close()
	b.cancel()
	return err
}

// Read fetches the bytes [from,to) of a file. It returns which version they
// are from: a file that is still arriving can be a newer one than ver.
func (r *Remote) Read(ctx context.Context, p, ver string, from, to int64, class int) (_ io.ReadCloser, now string, _ error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := r.request(ctx, "GET", "/v1/file", url.Values{"p": {p}, "v": {ver}}, nil)
	if err != nil {
		cancel()
		return nil, "", err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to-1))
	req.Header.Set(wire.HeaderClass, strconv.Itoa(class))
	resp, err := r.do(req)
	if err != nil {
		cancel()
		return nil, "", err
	}
	if resp.StatusCode != http.StatusPartialContent {
		err := refusal(resp)
		resp.Body.Close()
		cancel()
		return nil, "", err
	}
	const quiet = 25 * time.Second
	t := time.AfterFunc(quiet, cancel)
	return &body{&patience{resp.Body, t, quiet}, resp.Body, t, cancel}, strings.Trim(resp.Header.Get("ETag"), `"`), nil
}
