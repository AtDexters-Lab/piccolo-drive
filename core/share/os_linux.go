package share

import (
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// toRead and toWrite open a file. O_LARGEFILE is for boxes with a 32-bit system:
// there Go sets it everywhere except in os.Root, and files over 2 GB would not
// open. Without O_NONBLOCK, opening a pipe would wait until somebody writes.
const (
	toRead  = os.O_RDONLY | unix.O_NONBLOCK | unix.O_LARGEFILE
	toWrite = os.O_RDWR | unix.O_LARGEFILE
)

func renameOnly(x int, from string, y int, to string) error {
	return unix.Renameat2(x, from, y, to, unix.RENAME_NOREPLACE)
}

// setModified sets the time of a file that is open, whatever its name is by now.
func setModified(f *os.File, t time.Time) error {
	ts := unix.NsecToTimespec(t.UnixNano())
	return unix.UtimesNanoAt(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(int(f.Fd())), []unix.Timespec{ts, ts}, 0)
}

// syncDisk makes everything that was written survive a power cut. Syncing
// single files is not enough: on NTFS and FAT disks a file that was synced and
// then renamed can still be lost. The second step is for the disk's own memory,
// which the first one does not empty on these disks. It goes through a file
// nobody writes to. With the notes themselves, a line that says something has
// happened could be safe before it really has: Btrfs keeps a file that is
// synced alone, and forgets the renames before it.
func syncDisk(top, _, still *os.File) error {
	if err := unix.Syncfs(int(top.Fd())); err != nil {
		return err
	}
	return still.Sync()
}

// sharesParts reports whether files on this disk can have parts in common.
func sharesParts(dir string) bool {
	var st unix.Statfs_t
	return unix.Statfs(dir, &st) == nil && uint32(st.Type) == unix.BTRFS_SUPER_MAGIC // it is negative on 32-bit systems
}

// holdPlace sets room aside for a file that is going to arrive bit by bit, so
// it lies on the disk in one piece. Other disks see to that by themselves;
// Btrfs would scatter it.
func holdPlace(f *os.File, size int64) {
	unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_KEEP_SIZE, 0, size)
}

// shareParts makes [from,to) of one file the same as in another one without
// copying it, where the disk can do that (Btrfs, XFS): that takes no time and
// no room, however long it is. It returns the part for which it worked.
func shareParts(dst, src *os.File, from, to int64) [2]int64 {
	const block = 4 << 10
	a, b := (from+block-1)/block*block, to/block*block
	if b <= a || unix.IoctlFileCloneRange(int(dst.Fd()), &unix.FileCloneRange{Src_fd: int64(src.Fd()), Src_offset: uint64(a), Src_length: uint64(b - a), Dest_offset: uint64(a)}) != nil {
		return [2]int64{from, from}
	}
	return [2]int64{a, b}
}

// startWriting lets the disk begin with what was written to a file, so that
// syncing it later does not take long.
func startWriting(f *os.File) { unix.SyncFileRange(int(f.Fd()), 0, 0, unix.SYNC_FILE_RANGE_WRITE) }
