//go:build !windows

package share

import (
	"errors"
	"os"
	"path"
	"syscall"

	"golang.org/x/sys/unix"
)

func isNotEmpty(err error) bool { return errors.Is(err, syscall.ENOTEMPTY) }
func isFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// diskSpace returns the disk's size and what is free on it.
func diskSpace(dir string) (size, free int64) {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0, 0
	}
	return int64(st.Blocks) * int64(st.Bsize), int64(st.Bavail) * int64(st.Bsize)
}

// openDir opens a folder, and nothing else.
func openDir(root *os.Root, rel string) (*os.File, error) {
	return root.OpenFile(rel, os.O_RDONLY|unix.O_DIRECTORY, 0)
}

// renameFree gives a file or folder another name, if that name is free.
func renameFree(root *os.Root, from, to string) error {
	a, err := openDir(root, path.Dir(from))
	if err != nil {
		return err
	}
	defer a.Close()
	b, err := openDir(root, path.Dir(to))
	if err != nil {
		return err
	}
	defer b.Close()
	x, y := int(a.Fd()), int(b.Fd())
	err = renameOnly(x, path.Base(from), y, path.Base(to))
	if err == unix.EINVAL || err == unix.ENOSYS || err == unix.EOPNOTSUPP || err == unix.ENOTSUP {
		// This kind of disk cannot look and rename in one step.
		if _, e := root.Lstat(to); e == nil {
			err = unix.EEXIST
		} else {
			err = unix.Renameat(x, path.Base(from), y, path.Base(to))
		}
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

// removeDir deletes an empty folder, and never a file.
func removeDir(root *os.Root, rel string) error {
	d, err := openDir(root, path.Dir(rel))
	if err != nil {
		return err
	}
	defer d.Close()
	if err := unix.Unlinkat(int(d.Fd()), path.Base(rel), unix.AT_REMOVEDIR); err != nil {
		return &os.PathError{Op: "rmdir", Path: rel, Err: err}
	}
	return nil
}

// lock takes a file for this program, until it is closed.
func lock(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) }
