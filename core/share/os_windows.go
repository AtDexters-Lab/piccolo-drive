package share

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

const (
	toRead  = os.O_RDONLY
	toWrite = os.O_RDWR
)

func isNotEmpty(err error) bool { return errors.Is(err, windows.ERROR_DIR_NOT_EMPTY) }
func isFull(err error) bool {
	return errors.Is(err, windows.ERROR_DISK_FULL) || errors.Is(err, windows.ERROR_HANDLE_DISK_FULL)
}

// diskSpace returns the disk's size and what is free on it.
func diskSpace(dir string) (size, free int64) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0
	}
	var f, t uint64
	if windows.GetDiskFreeSpaceEx(p, &f, &t, nil) != nil {
		return 0, 0
	}
	return int64(t), int64(f)
}

func openDir(root *os.Root, rel string) (*os.File, error) { return root.Open(rel) }

// full is the name of a file for Windows itself.
func full(root *os.Root, rel string) (*uint16, error) {
	p, err := filepath.Abs(filepath.Join(root.Name(), filepath.FromSlash(rel)))
	if err != nil {
		return nil, err
	}
	return windows.UTF16PtrFromString(`\\?\` + p)
}

// renameFree gives a file or folder another name, if that name is free.
func renameFree(root *os.Root, from, to string) error {
	a, err := full(root, from)
	if err != nil {
		return err
	}
	b, err := full(root, to)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(a, b, windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

// removeDir deletes an empty folder, and never a file.
func removeDir(root *os.Root, rel string) error {
	p, err := full(root, rel)
	if err != nil {
		return err
	}
	if err := windows.RemoveDirectory(p); err != nil {
		return &os.PathError{Op: "rmdir", Path: rel, Err: err}
	}
	return nil
}

// setModified sets the time of a file that is open for writing.
func setModified(f *os.File, t time.Time) error {
	ft := windows.NsecToFiletime(t.UnixNano())
	return windows.SetFileTime(windows.Handle(f.Fd()), nil, &ft, &ft)
}

// syncDisk makes the notes survive a power cut. NTFS on Windows keeps the order
// of renames by itself.
func syncDisk(_, log, _ *os.File) error { return log.Sync() }

func sharesParts(dir string) bool { return false }

func holdPlace(f *os.File, size int64) {}

func shareParts(dst, src *os.File, from, to int64) [2]int64 { return [2]int64{from, from} }

func startWriting(f *os.File) { f.Sync() }

// lock takes a file for this program, until it is closed.
func lock(f *os.File) error {
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
}
