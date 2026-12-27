package link

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// Scan is the class of virus scanners and other services. Some program usually
// waits until they have looked at the first parts of a file, so these are
// urgent. But that nobody has seen the file yet, and that they may go on to
// read all of it, matters too.
const Scan = 3

// Reader is one open file. It watches how the program reads and fetches what
// probably comes next.
type Reader struct {
	c     *Cache
	class int // Waiting for a program, Background for something like a preview, or Scan

	mu      sync.Mutex
	f       *File
	ends    bool // the end of the file was asked for
	got     int64
	streams []*stream
}

// stream is one place in the file a program reads forward from. A video player
// often has two: one for the picture and one for the sound.
type stream struct {
	next  int64 // where the next read starts if it continues
	run   int64 // how much was read in a row
	ahead int64 // first part we have not asked for
	used  time.Time
	dead  atomic.Bool
}

func (c *Cache) Open(f *File, class int) *Reader { return &Reader{c: c, f: f, class: class} }

// File returns what is being read.
func (r *Reader) File() *File {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.f
}

// Exchange continues with a longer or newer version of the file.
func (r *Reader) Exchange(f *File) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f.Ver != r.f.Ver {
		for _, s := range r.streams {
			s.dead.Store(true)
		}
		r.streams, r.ends = nil, false
	}
	r.f = f
}

// Close forgets everything this reader guessed.
func (r *Reader) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.streams {
		s.dead.Store(true)
	}
	r.streams = nil
}

func (r *Reader) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	r.mu.Lock()
	f := r.f
	if off < 0 || off >= f.Size {
		r.mu.Unlock()
		return 0, io.EOF
	}
	n := min(int64(len(p)), f.Size-off)
	last := (off + n - 1) / blockSize
	s := r.pick(off)
	class := r.class
	switch {
	case class == Scan && r.got < 4<<20:
		class = wire.Waiting
	case class == Scan:
		class = wire.Background
	case class == wire.Background && s.run > 8<<20:
		class = wire.Ahead // this is a copy, not a look
	}
	r.got += n
	// Ask for all of this read at once, then for what comes after it.
	if last > off/blockSize {
		r.c.Ahead(f, off/blockSize, last+1, class, nil)
	}
	if off < blockSize && !r.ends && f.Size > 4<<20 && r.class == wire.Waiting {
		// Films keep their index at the end, so whoever reads the beginning
		// usually jumps there next.
		r.ends = true
		end := (f.Size - 1) / blockSize
		r.c.Ahead(f, end-3, end+1, wire.Ahead, nil)
	}
	s.run += n
	s.next = max(s.next, off+n)
	s.used = time.Now()
	from, to := max(s.ahead, last+1), last+1
	if window := r.window(s.run); window > 0 {
		to = (off + n + window + blockSize - 1) / blockSize
		if to-from < window/blockSize/4 && from > last+1 {
			to = from // enough is on its way
		}
	}
	if to > from {
		s.ahead = to
	}
	r.mu.Unlock()
	if to > from {
		r.c.Ahead(f, from, to, max(wire.Ahead, class), s)
	}
	return r.c.read(ctx, f, p[:n], off, class)
}

func (r *Reader) window(run int64) int64 {
	if run < 96<<10 {
		return 0 // one small read says nothing yet
	}
	r.c.mu.Lock()
	rate := r.c.meter.rate
	r.c.mu.Unlock()
	most := min(64<<20, max(8<<20, int64(rate*5)))
	return min(most, max(1<<20, run*2))
}

func (r *Reader) pick(off int64) *stream {
	for _, s := range r.streams {
		if off >= s.next-4*blockSize && off <= s.next+8*blockSize {
			return s
		}
	}
	s := &stream{next: off}
	if len(r.streams) < 4 {
		r.streams = append(r.streams, s)
		return s
	}
	old := 0
	for i, x := range r.streams {
		if x.used.Before(r.streams[old].used) {
			old = i
		}
	}
	r.streams[old].dead.Store(true)
	r.streams[old] = s
	return s
}
