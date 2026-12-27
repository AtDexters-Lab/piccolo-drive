//go:build windows

// piccolo-drive shows somebody's disk in a drive on this computer. It is a
// program for tests, without windows of its own.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/internal/winfs"
)

func main() {
	addr := flag.String("link", "", "the link to the disk")
	me := flag.String("name", "", "your name")
	letter := flag.String("letter", "P:", "drive letter")
	home := flag.String("home", "", "folder for what is kept on this computer")
	device := flag.String("device", "", "name of this computer")
	room := flag.Int64("room", 10, "GB that parts of files may use here")
	stop := flag.String("stop", "", "stop when this file appears")
	slow := flag.Duration("slow", 0, "log what takes longer than this")
	trace := flag.String("trace", "", "file where the driver writes down every request")
	flag.Parse()
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	d, err := link.Connect(*addr, *me, *device, *home, link.Options{Keep: *room << 30, Free: func() int64 { return winfs.Free(*home) }})
	if err != nil {
		log.Fatal(err)
	}
	s := &link.Shelf{}
	place := s.Add(d.T.Hello().Disk)
	place.Set(d)
	v, err := winfs.Mount(s, winfs.Options{Letter: *letter, Label: "Piccolo", Log: log.Printf, Slow: *slow, Trace: *trace})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("%s is ready: %s", *letter, d.T.Hello().Disk)
	end := make(chan os.Signal, 1)
	signal.Notify(end, os.Interrupt)
	tick := time.NewTicker(500 * time.Millisecond)
	last := ""
	for run := true; run; {
		select {
		case <-end:
			run = false
		case <-v.Ended():
			run = false
		case <-tick.C:
			if *stop != "" {
				if _, err := os.Stat(*stop); err == nil {
					os.Remove(*stop)
					run = false
				}
			}
			s, c := d.O.Sending(), d.C.Stats()
			if x := fmt.Sprintf("sending %d files, %d MB left; from the box %d MB, from here %d MB; line %.0f Mbit/s, answer %v", s.Files, s.Left>>20, c.Net>>20, (c.Memory+c.Disk)>>20, c.Rate*8/1e6, c.First.Round(time.Millisecond)); x != last {
				last = x
				log.Print(x)
			}
		}
	}
	v.Unmount()
	place.Set(nil)
	d.Close()
	log.Print("ended")
}
