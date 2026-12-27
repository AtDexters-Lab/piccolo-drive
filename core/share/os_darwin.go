package share

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// For Mac, iPhone and iPad. So far this has only been built, not run.

// Without O_NONBLOCK, opening a pipe would wait until somebody writes.
const (
	toRead  = os.O_RDONLY | unix.O_NONBLOCK
	toWrite = os.O_RDWR
)

func renameOnly(x int, from string, y int, to string) error {
	return unix.RenameatxNp(x, from, y, to, unix.RENAME_EXCL)
}

// setModified sets the time of a file that is open, whatever its name is by now.
func setModified(f *os.File, t time.Time) error {
	tv := unix.NsecToTimeval(t.UnixNano())
	return unix.Futimes(int(f.Fd()), []unix.Timeval{tv, tv})
}

// syncDisk makes everything that was written survive a power cut. The second
// step waits for the disk's own memory (Go asks for F_FULLFSYNC).
func syncDisk(_, _, still *os.File) error {
	if err := unix.Sync(); err != nil {
		return err
	}
	return still.Sync()
}

// APFS can only share whole files, not parts of them.
func sharesParts(dir string) bool { return false }

func holdPlace(f *os.File, size int64) {}

func shareParts(dst, src *os.File, from, to int64) [2]int64 { return [2]int64{from, from} }

// startWriting lets the disk begin with what was written to a file.
func startWriting(f *os.File) { unix.Fsync(int(f.Fd())) }
