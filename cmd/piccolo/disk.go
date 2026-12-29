//go:build windows

package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/small"
	"github.com/AtDexters-Lab/piccolo-drive/internal/winfs"
	"github.com/AtDexters-Lab/piccolo-drive/internal/words"
)

// disk is one disk that this computer uses. It has its folder in the drive
// from the start, also when it cannot be reached yet.
type disk struct {
	id     string
	link   string
	name   string // of the person here
	device string
	place  *link.Place
	news   func()           // something changed; it is called from anywhere
	told   func(link.Event) // somebody else did something to a file from here
	films  bool             // whether it makes proxies when it starts

	stop     context.CancelFunc
	done     chan struct{}
	unwanted bool // somebody has disconnected it

	mu    sync.Mutex
	state words.Disk
	away  time.Time // since when the box has not answered
	small *small.Queue
}

func (x *disk) status() words.Disk {
	x.mu.Lock()
	defer x.mu.Unlock()
	s := x.state
	s.Name = x.place.Name()
	if x.small != nil {
		s.Small = x.small.Status()
	}
	return s
}

// proxies switches the making of small copies on or off.
func (x *disk) proxies(on bool) {
	x.mu.Lock()
	x.films = on
	q := x.small
	x.mu.Unlock()
	if q != nil {
		q.Set(on)
	}
}

func (x *disk) seen(not []small.Not) {
	x.mu.Lock()
	q := x.small
	x.mu.Unlock()
	if q != nil {
		q.Seen(not)
	}
}

func (x *disk) start() {
	ctx, stop := context.WithCancel(context.Background())
	x.stop, x.done = stop, make(chan struct{})
	go func() {
		defer close(x.done)
		x.run(ctx)
	}()
}

// end stops using the disk. What has not been sent stays on this computer.
func (x *disk) end() {
	x.stop()
	<-x.done
}

// forget deletes what this computer has kept of a disk, except for files that
// have not been sent yet.
func (x *disk) forget() {
	if x.id == "" {
		return
	}
	dir := filepath.Join(home(), "disks", x.id)
	all := []string{dir}
	if unsent(x.id) > 0 {
		all = []string{filepath.Join(dir, "parts"), proxiesIn(x.id)}
	}
	for _, dir := range all {
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("%s stays: %v", dir, err)
		}
	}
}

func (x *disk) change(f func(s *words.Disk)) {
	x.mu.Lock()
	f(&x.state)
	x.mu.Unlock()
	x.news()
}

func (x *disk) run(ctx context.Context) {
	var d *link.Disk
	for pause := time.Second; ; pause = min(2*pause, 20*time.Second) {
		if x.id != "" {
			small.Tidy(proxiesIn(x.id)) // the disk may not be there for a long time
		}
		var err error
		if d, err = link.Connect(x.link, x.name, x.device, filepath.Join(home(), "disks"), room()); err == nil {
			break
		}
		log.Printf("%s: %v", x.place.Name(), words.Hide(err))
		x.change(func(s *words.Disk) { s.Err = err })
		if words.Hopeless(err) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
	defer d.Close()
	d.O.Watch(x.told)
	x.place.Rename(d.T.Hello().Disk)
	x.place.Set(d)
	defer x.place.Set(nil)
	defer x.makeProxies(ctx, d)()
	log.Printf("%s is connected", x.place.Name())
	x.change(func(s *words.Disk) { s.Ready, s.Live, s.Err = true, true, nil })
	tick := time.NewTicker(400 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		now, live := d.O.Sending(), d.T.Live()
		if live {
			x.away = time.Time{}
		} else if x.away.IsZero() {
			x.away = time.Now()
		}
		live = live || time.Since(x.away) < 5*time.Second // a short break is nothing to talk about
		if s := x.status(); live != s.Live || now.Files != s.Files || now.Left != s.Left || now.Trouble != s.Trouble {
			x.change(func(s *words.Disk) { s.Live, s.Sending = live, now })
		}
	}
}

// makeProxies makes small copies of the films that programs here save, and of others on
// the disk that have none, until ctx ends. The function it returns waits for that.
func (x *disk) makeProxies(ctx context.Context, d *link.Disk) (wait func()) {
	dir := proxiesIn(d.T.Hello().DiskID)
	if _, err := os.Stat(ffmpegAt()); err != nil {
		log.Printf("no proxies: %v", err)
		d.StayNone() // films that waited for one
		os.RemoveAll(dir)
		return func() {}
	}
	q := small.Open(d, ffmpegAt(), dir, x.news)
	q.Power = winfs.Mains
	x.mu.Lock()
	x.small = q
	on := x.films
	x.mu.Unlock()
	if !on {
		q.Set(false)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		q.Run(ctx)
	}()
	return func() { <-done }
}

// proxiesIn is where small copies of films on a disk are made.
func proxiesIn(id string) string { return filepath.Join(home(), "disks", id, "small") }

// room is how much of this computer may be used.
func room() link.Options {
	keep := int64(20 << 30)
	if free := winfs.Free(home()); free > 0 {
		keep = min(keep, free/4)
	}
	return link.Options{Keep: keep, Free: func() int64 { return winfs.Free(home()) }}
}

// drive is the drive in File Explorer, with a folder for each disk.
type drive struct {
	*winfs.Drive
	letter string
}

func (d *drive) path(p string) string {
	return d.letter + windowsPath(p)
}

func mount(s *link.Shelf, wanted string, o winfs.Options) (*drive, error) {
	letter := freeLetter(wanted)
	o.Letter, o.Label, o.Log = letter, "Piccolo", log.Printf
	v, err := winfs.Mount(s, o)
	if err != nil {
		return nil, err
	}
	log.Printf("the drive is %s", letter)
	showIcon(letter, true)
	return &drive{v, letter}, nil
}

func (d *drive) end() {
	d.Unmount()
	showIcon(d.letter, false)
}
