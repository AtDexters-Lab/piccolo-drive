package small

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// enough is how much a film may need a second and still go without a small
	// copy: that would hardly be smaller.
	enough = 12e6
	most   = 8e6 // what the picture of a small copy needs a second, at most
)

// Light reports whether a film needs no small copy.
func (f *Film) Light() bool { return f.Bits <= enough }

// fit is the size of the small copy: at most Full HD, lying or standing.
func (f *Film) fit() (w, h int) {
	long, short := float64(max(f.Width, f.Height)), float64(min(f.Width, f.Height))
	k := min(1, 1920/long, 1080/short)
	even := func(n int) int { return max(2, 2*int(math.Round(float64(n)*k/2))) }
	return even(f.Width), even(f.Height)
}

// threads is how many parts of the processor may work on one film. More of them
// need more memory, and people are working on this computer.
func (f *Film) threads() string {
	n := min(6, max(2, runtime.NumCPU()/2))
	if f.Width*f.Height > 4096*2304 {
		n = min(n, 3)
	}
	return strconv.Itoa(n)
}

// heard are the kinds of sound that our program can read.
var heard = regexp.MustCompile(`^(aac|ac3|mp[23]|flac|alac|opus|vorbis|pcm_\w+)$`)

// sound says what to do with the sound tracks. Those that nobody can read are
// left out, as the second one of new iPhones.
func (f *Film) sound() (args []string, err error) {
	n := 0
	for i, kind := range f.Sounds {
		if !heard.MatchString(kind) {
			continue
		}
		how := "pcm_s16le"
		if kind == "aac" {
			how = "copy"
		}
		args = append(args, "-map", fmt.Sprintf("0:a:%d", i), fmt.Sprintf("-c:a:%d", n), how)
		n++
	}
	if n == 0 && len(f.Sounds) > 0 {
		return nil, fmt.Errorf("%w: its sound is %q", ErrUnknown, f.Sounds)
	}
	return args, nil
}

// Make writes the small copy of a film to a file on this computer. It has the
// same pictures at the same times, the same timecode and all sound tracks:
// DaVinci Resolve takes only copies with the right timecode, and plays their
// sound in place of the original's. step hears how far it is, from 0 to 1.
func Make(ctx context.Context, tool string, f *Film, from *os.File, to, comment string, step func(part float64)) error {
	if f.Clear {
		return ErrClear
	}
	sound, err := f.sound()
	if err != nil {
		return err
	}
	w, h := f.fit()
	args := []string{"-hide_banner", "-nostats", "-loglevel", "error", "-progress", "pipe:1", "-y",
		"-threads", f.threads(), "-i", "fd:", "-map", "0:V:0",
		"-vf", fmt.Sprintf("scale=%d:%d:flags=bicubic,format=yuv420p", w, h), "-fps_mode", "passthrough", "-enc_time_base:v", "demux",
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "21", "-maxrate", strconv.Itoa(most), "-bufsize", strconv.Itoa(most),
		// Whoever jumps in a film waits for half a second of it, not for ten.
		"-g", strconv.Itoa(max(1, int(math.Round(f.Rate/2)))), "-bf", "2", "-threads:v", f.threads(),
		"-metadata", "comment=" + comment, "-movflags", "+faststart", "-f", "mov"}
	args = append(args, sound...)
	if f.Timecode != "" {
		args = append(args, "-timecode", f.Timecode)
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	cmd := exec.CommandContext(ctx, tool, append(args, "file:"+to)...)
	var said bytes.Buffer
	cmd.Stdin, cmd.Stderr = from, &capped{&said, 64 << 10}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	quietly(cmd)
	if _, err = from.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err = start(cmd); err != nil {
		return err
	}
	var far atomic.Int64
	go func() {
		// While this computer sleeps, nothing gets any further. So this counts the
		// times that it looks, and those are as many as minutes without sleep.
		look := time.NewTicker(minute)
		defer look.Stop()
		for was, same := int64(0), 0; same < stuck; {
			select {
			case <-ctx.Done():
				return
			case <-look.C:
			}
			if now := far.Load(); now > was {
				was, same = now, 0
			} else {
				same++
			}
		}
		stop(errStuck)
	}()
	for l := bufio.NewScanner(out); l.Scan(); {
		if s, ok := strings.CutPrefix(l.Text(), "out_time_us="); ok {
			if us, err := strconv.ParseInt(s, 10, 64); err == nil && us > far.Load() {
				far.Store(us)
				step(min(1, float64(us)/1e6/f.Length.Seconds()))
			}
		}
	}
	if err = cmd.Wait(); ctx.Err() != nil {
		return context.Cause(ctx)
	} else if err != nil {
		lines := strings.Split(strings.TrimSpace(said.String()), "\n")
		return fmt.Errorf("%v: %s", err, lines[len(lines)-1])
	}
	// It carries on over damaged places, so see whether all of it is there.
	made, err := os.Open(to)
	if err != nil {
		return err
	}
	defer made.Close()
	is, err := Look(ctx, tool, made)
	if err != nil {
		return err
	}
	if d := (is.Length - f.Length).Abs(); d > 250*time.Millisecond+f.Length/200 {
		return fmt.Errorf("%w: %v of %v", errShort, is.Length, f.Length)
	}
	return nil
}

var (
	errShort = errors.New("the small copy is not as long as the film")
	errStuck = errors.New("it does not get any further")
)

// stuck is how many minutes our program may work without getting any further.
// That can be long if other programs need all of the processor.
const stuck = 15

var minute = time.Minute // shorter in tests

// run starts a program and waits for it.
func run(cmd *exec.Cmd) error {
	if err := start(cmd); err != nil {
		return err
	}
	return cmd.Wait()
}

// capped keeps the first part of what is written to it.
type capped struct {
	w    io.Writer
	left int
}

func (c *capped) Write(p []byte) (int, error) {
	n := min(len(p), c.left)
	c.left -= n
	if _, err := c.w.Write(p[:n]); err != nil {
		return 0, err
	}
	return len(p), nil
}
