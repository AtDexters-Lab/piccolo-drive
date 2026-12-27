// driveprobe measures a drive the way programs use it.
//
//	driveprobe read FILE [MB]         read from the start
//	driveprobe seek FILE COUNT        jump around, reading 1 MB each time
//	driveprobe play FILE MBIT SECONDS read like a film player
//	driveprobe write FILE MB          write a new file
//	driveprobe sum FILE               checksum
//	driveprobe list DIR
//	driveprobe rights DIR FILE        try what must not work on the owner's FILE
package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"
)

func check(err error) {
	if err != nil {
		fmt.Println("failed:", describe(err))
		os.Exit(1)
	}
}

func describe(err error) string {
	var n syscall.Errno
	if errors.As(err, &n) {
		return fmt.Sprintf("%v [%d]", err, uint32(n))
	}
	return err.Error()
}

func num(i int, or int64) int64 {
	if len(os.Args) <= i {
		return or
	}
	n, err := strconv.ParseFloat(os.Args[i], 64)
	check(err)
	return int64(n)
}

func ms(d time.Duration) string { return fmt.Sprintf("%.1f ms", float64(d.Microseconds())/1000) }

func main() {
	if len(os.Args) < 3 {
		fmt.Println("what?")
		os.Exit(2)
	}
	what, name := os.Args[1], os.Args[2]
	start := time.Now()
	switch what {
	case "read":
		f, err := os.Open(name)
		check(err)
		opened := time.Since(start)
		most := num(3, 1<<40) << 20
		b := make([]byte, 1<<20)
		var n int64
		var first, longest time.Duration
		for n < most {
			t := time.Now()
			k, err := f.Read(b)
			longest = max(longest, time.Since(t))
			if n == 0 {
				first = time.Since(start)
			}
			n += int64(k)
			if err == io.EOF {
				break
			}
			check(err)
		}
		d := time.Since(start)
		fmt.Printf("open %s, first MB after %s, longest wait %s, %.1f MB in %.2f s = %.0f Mbit/s\n", ms(opened), ms(first), ms(longest), float64(n)/1e6, d.Seconds(), float64(n)*8/1e6/d.Seconds())
	case "seek":
		f, err := os.Open(name)
		check(err)
		size, err := f.Seek(0, io.SeekEnd)
		check(err)
		b := make([]byte, 1<<20)
		var all []time.Duration
		for range num(3, 10) {
			t := time.Now()
			_, err := f.ReadAt(b, rand.Int64N(max(1, size-int64(len(b)))))
			check(err)
			all = append(all, time.Since(t))
			time.Sleep(300 * time.Millisecond)
		}
		slices.Sort(all)
		fmt.Printf("jump: shortest %s, middle %s, longest %s\n", ms(all[0]), ms(all[len(all)/2]), ms(all[len(all)-1]))
	case "play":
		f, err := os.Open(name)
		check(err)
		rate := float64(num(3, 100)) * 1e6 / 8 // bytes per second
		long := time.Duration(num(4, 20)) * time.Second
		b := make([]byte, 1<<20)
		var first time.Duration
		var n int64
		var stalls int
		var stalled time.Duration
		buffer := 0.5 // seconds a player keeps ready
		_, err = io.ReadFull(f, b)
		check(err)
		n = int64(len(b))
		first = time.Since(start)
		clock := time.Now()
		for time.Since(clock) < long {
			due := clock.Add(time.Duration((float64(n)/rate - buffer) * float64(time.Second)))
			time.Sleep(time.Until(due))
			k, err := f.Read(b)
			if err == io.EOF {
				break
			}
			check(err)
			// When this part should have been on the screen.
			if late := time.Since(clock) - time.Duration(float64(n)/rate*float64(time.Second)); late > 0 {
				stalls++
				stalled += late
				clock = clock.Add(late)
			}
			n += int64(k)
		}
		fmt.Printf("first MB after %s, played %.1f s, stopped %d times for %.2f s\n", ms(first), time.Since(clock).Seconds(), stalls, stalled.Seconds())
	case "write":
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
		check(err)
		b := make([]byte, 1<<20)
		r := rand.NewChaCha8([32]byte{1})
		for range num(3, 1) {
			r.Read(b)
			_, err := f.Write(b)
			check(err)
		}
		check(f.Close())
		d := time.Since(start)
		fmt.Printf("wrote %d MB in %.2f s\n", num(3, 1), d.Seconds())
	case "sum":
		f, err := os.Open(name)
		check(err)
		h := sha256.New()
		n, err := io.Copy(h, f)
		check(err)
		fmt.Printf("%x %d\n", h.Sum(nil), n)
	case "list":
		l, err := os.ReadDir(name)
		check(err)
		for _, e := range l {
			i, err := e.Info()
			check(err)
			fmt.Printf("%-11s %14d  %s  %s\n", i.Mode(), i.Size(), i.ModTime().Format("2006-01-02 15:04"), e.Name())
		}
		fmt.Printf("%d entries in %s\n", len(l), ms(time.Since(start)))
	case "rights":
		file := filepath.Join(name, os.Args[3])
		say := func(what string, err error) {
			if err == nil {
				fmt.Printf("%-34s WORKED\n", what)
				return
			}
			fmt.Printf("%-34s refused: %s\n", what, describe(err))
		}
		_, err := os.OpenFile(file, os.O_RDWR, 0)
		say("open the owner's file to change it", err)
		say("delete it", os.Remove(file))
		say("rename it", os.Rename(file, file+".new"))
		say("empty it", os.Truncate(file, 0))
		tmp := filepath.Join(name, "driveprobe.tmp")
		check(os.WriteFile(tmp, []byte("mine"), 0o666))
		say("replace it with another file", os.Rename(tmp, file))
		say("delete the owner's folder", os.Remove(name))
		say("rename the owner's folder", os.Rename(name, name+" new"))
		say("change my own file", os.WriteFile(tmp, []byte("mine too"), 0o666))
		say("rename my own file", os.Rename(tmp, tmp+"2"))
		say("delete my own file", os.Remove(tmp+"2"))
		sub := filepath.Join(name, "driveprobe folder")
		say("make a folder", os.Mkdir(sub, 0o777))
		say("put a file in it", os.WriteFile(filepath.Join(sub, "a.txt"), []byte("a"), 0o666))
		say("delete the full folder", os.Remove(sub))
		say("rename the folder", os.Rename(sub, sub+" 2"))
		say("delete the file in it", os.Remove(filepath.Join(sub+" 2", "a.txt")))
		say("delete the empty folder", os.Remove(sub+" 2"))
	}
}
