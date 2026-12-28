//go:build windows

package winfs

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
)

// This file is how we talk to WinFsp, the driver that lets a program show a
// drive in Windows. The layouts are those of its public headers, winfsp.h and
// fsctl.h.

// status is what Windows calls an NTSTATUS.
type status uint32

const (
	ok              status = 0
	pending         status = 0x00000103
	bufferTooSmall  status = 0x80000005
	failed          status = 0xC0000001
	invalid         status = 0xC000000D
	endOfFile       status = 0xC0000011
	accessDenied    status = 0xC0000022
	notFound        status = 0xC0000034
	inUse           status = 0xC0000043 // "being used by another process"
	altered         status = 0xC0000098 // "externally altered so that the opened file is no longer valid"
	nameTaken       status = 0xC0000035
	nameTooLong     status = 0xC0000106
	pathNotFound    status = 0xC000003A
	diskFull        status = 0xC000007F
	isFolder        status = 0xC00000BA
	otherDevice     status = 0xC00000D4
	notEmpty        status = 0xC0000101
	cancelled       status = 0xC0000120
	ioError         status = 0xC0000185
	unreachable     status = 0xC000023C // "The network location cannot be reached"
	fileDescription        = 104        // bytes before the name of a file in a list
)

// fileInfo describes a file or folder.
type fileInfo struct {
	Attributes, ReparseTag                                  uint32
	AllocationSize, Size                                    uint64
	CreationTime, LastAccessTime, LastWriteTime, ChangeTime uint64
	Index                                                   uint64
	HardLinks, EaSize                                       uint32
}

// openInfo is what the driver hands to Create and Open: the description comes
// first, so a pointer to that is a pointer to all of it.
type openInfo struct {
	fileInfo
	Name     *uint16 // room for the whole path as it is really written
	NameSize uint16  // in bytes
}

type volumeInfo struct {
	Size, Free uint64
	LabelSize  uint16 // in bytes
	Label      [32]uint16
}

type volumeParams struct {
	Version, SectorSize, SectorsPerUnit, MaxName                      uint16
	Created                                                           uint64
	Serial                                                            uint32
	TransactTimeout, IrpTimeout, IrpCapacity, FileInfoTimeout         uint32
	Flags                                                             uint32
	Prefix                                                            [192]uint16
	FileSystem                                                        [16]uint16
	Valid                                                             uint32
	VolumeInfoTimeout, DirInfoTimeout, SecurityTimeout, StreamTimeout uint32
	EaTimeout, ControlCode                                            uint32
	_                                                                 uint32
	_                                                                 [2]uint64
}

const (
	casePreserved      = 1 << 1
	unicode            = 1 << 2
	accessLists        = 1 << 3
	cleanupWhenChanged = 1 << 10
	askForOneName      = 1 << 13
	forgetPages        = 1 << 14 // what somebody else changed must not come from an older look at the file
	contextPerOpening  = 1 << 16
	deleteWhileOpen    = 1 << 29
)

type response struct {
	Version, Size uint16
	Kind          uint32
	Hint          uint64
	Count, Status uint32
	Info          fileInfo // after writing
	_             [32]byte
}

// request is the start of what the driver asks. The part from Options on is
// only there when a file is opened.
type request struct {
	Version, Size uint16
	Kind          uint32
	Hint          uint64
	Options       uint32
	Attributes    uint32
	_             uint64
	Allocation    uint64
	Token         uint64
	Wanted        uint32
}

const (
	openKind  = 1
	writeKind = 6

	// in the upper part of the options
	onlyOpen = 1 // do not make a new file
	openOr   = 3 // make one if there is none; all others begin with an empty file
)

type operations struct {
	GetVolumeInfo, SetVolumeLabel, GetSecurityByName, Create, Open, Overwrite, Cleanup, Close, Read, Write, Flush,
	GetFileInfo, SetBasicInfo, SetFileSize, CanDelete, Rename, GetSecurity, SetSecurity, ReadDirectory,
	ResolveReparsePoints, GetReparsePoint, SetReparsePoint, DeleteReparsePoint, GetStreamInfo, GetDirInfoByName,
	Control, SetDelete, CreateEx, OverwriteEx, GetEa, SetEa, Obsolete, DispatcherStopped uintptr
	_ [31]uintptr
}

// The layouts have to be exactly these, or the driver reads nonsense.
var (
	_ = [1]int{}[unsafe.Sizeof(fileInfo{})-72]
	_ = [1]int{}[unsafe.Offsetof(openInfo{}.Name)-72]
	_ = [1]int{}[unsafe.Sizeof(volumeInfo{})-88]
	_ = [1]int{}[unsafe.Sizeof(volumeParams{})-504]
	_ = [1]int{}[unsafe.Sizeof(response{})-128]
	_ = [1]int{}[unsafe.Offsetof(request{}.Wanted)-48]
	_ = [1]int{}[unsafe.Sizeof(operations{})-64*8]
)

type library struct {
	create, remove, letter, start, stop, guard, answer, context, process, notifyBegin, notify, notifyEnd, trace, traceTo *windows.Proc
}

var load = sync.OnceValues(func() (*library, error) {
	name := Driver()
	if name == "" {
		return nil, errors.New("the drive software is not installed")
	}
	dll, err := windows.LoadDLL(name)
	if err != nil {
		return nil, err
	}
	l := &library{}
	for n, p := range map[string]**windows.Proc{
		"FspFileSystemCreate": &l.create, "FspFileSystemDelete": &l.remove, "FspFileSystemSetMountPoint": &l.letter,
		"FspFileSystemStartDispatcher": &l.start, "FspFileSystemStopDispatcher": &l.stop,
		"FspFileSystemSetOperationGuardF": &l.guard, "FspFileSystemSendResponse": &l.answer,
		"FspFileSystemGetOperationContext": &l.context, "FspFileSystemOperationProcessIdF": &l.process,
		"FspFileSystemNotifyBegin": &l.notifyBegin, "FspFileSystemNotify": &l.notify, "FspFileSystemNotifyEnd": &l.notifyEnd,
		"FspFileSystemSetDebugLogF": &l.trace, "FspDebugLogSetHandle": &l.traceTo,
	} {
		if *p, err = dll.FindProc(n); err != nil {
			return nil, err
		}
	}
	return l, nil
})

// Driver finds the program that makes drives possible. It returns "" if it is
// not installed.
func Driver() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\WinFsp`, registry.QUERY_VALUE|registry.WOW64_32KEY)
	if err != nil {
		return ""
	}
	defer k.Close()
	dir, _, err := k.GetStringValue("InstallDir")
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "bin", "winfsp-x64.dll")
}

// Global reports whether a drive can appear for the whole computer. Our
// installer allows it. Without that only programs with the person's normal
// rights see the drive, and it has no recycle bin.
func Global() bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\WinFsp`, registry.QUERY_VALUE|registry.WOW64_32KEY)
	if err != nil {
		return false
	}
	defer k.Close()
	n, _, err := k.GetIntegerValue("MountUseMountmgrFromFSD")
	return err == nil && n == 1
}

// pointer makes a pointer of a number that came from the driver.
func pointer(p uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&p)) }

// asked returns the request the driver is waiting for on this thread.
func (l *library) asked() *request {
	c, _, _ := l.context.Call()
	if c == 0 {
		return nil
	}
	return *(**request)(pointer(c))
}

// drives are those of this program, by the number the driver knows them by.
var drives sync.Map

// call runs one operation and keeps a mistake in it from ending the program.
func call(fs uintptr, what string, f func(v *Drive) status) (s uintptr) {
	x, there := drives.Load(fs)
	if !there {
		return uintptr(cancelled)
	}
	v := x.(*Drive)
	defer func() {
		if r := recover(); r != nil {
			v.wrong(what, r)
			s = uintptr(failed)
		}
	}()
	return uintptr(f(v))
}

// table lists what the driver may call. Windows never takes these back, so
// there is one table for all drives.
var table = sync.OnceValue(func() *operations {
	cb := func(f any) uintptr { return windows.NewCallback(f) }
	return &operations{
		GetVolumeInfo: cb(func(fs uintptr, out *volumeInfo) uintptr {
			return call(fs, "space", func(v *Drive) status { return v.volume(out) })
		}),
		GetSecurityByName: cb(func(fs uintptr, name *uint16, attr *uint32, list unsafe.Pointer, size *uintptr) uintptr {
			return call(fs, "rights", func(v *Drive) status { return v.rightsOf(pathOf(name), attr, list, size) })
		}),
		Create: cb(func(fs uintptr, name *uint16, options, granted, attr uint32, list unsafe.Pointer, room uint64, ctx *uintptr, out *openInfo) uintptr {
			return call(fs, "create", func(v *Drive) status { return v.create(pathOf(name), options, ctx, out) })
		}),
		Open: cb(func(fs uintptr, name *uint16, options, granted uint32, ctx *uintptr, out *openInfo) uintptr {
			return call(fs, "open", func(v *Drive) status { return v.openFile(pathOf(name), granted, ctx, out) })
		}),
		Overwrite: cb(func(fs, ctx uintptr, attr uint32, replace uint8, room uint64, out *fileInfo) uintptr {
			return call(fs, "empty", func(v *Drive) status { return v.resize(ctx, 0, out) })
		}),
		Cleanup: cb(func(fs, ctx uintptr, name *uint16, flags uint32) uintptr {
			return call(fs, "delete", func(v *Drive) status {
				if flags&1 != 0 && name != nil {
					v.remove(ctx, pathOf(name))
				}
				return ok
			})
		}),
		Close: cb(func(fs, ctx uintptr) uintptr {
			return call(fs, "close", func(v *Drive) status { v.close(ctx); return ok })
		}),
		Read: cb(func(fs, ctx uintptr, buf *byte, off uint64, n uint32, got *uint32) uintptr {
			return call(fs, "read", func(v *Drive) status { return v.read(ctx, unsafe.Slice(buf, n), int64(off)) })
		}),
		Write: cb(func(fs, ctx uintptr, buf *byte, off uint64, n uint32, atEnd, within uint8, got *uint32, out *fileInfo) uintptr {
			return call(fs, "write", func(v *Drive) status {
				return v.write(ctx, unsafe.Slice(buf, n), int64(off), atEnd != 0, within != 0, got, out)
			})
		}),
		Flush: cb(func(fs, ctx uintptr, out *fileInfo) uintptr {
			return call(fs, "save", func(v *Drive) status { return v.flush(ctx, out) })
		}),
		GetFileInfo: cb(func(fs, ctx uintptr, out *fileInfo) uintptr {
			return call(fs, "look at", func(v *Drive) status { return v.describe(ctx, out) })
		}),
		SetBasicInfo: cb(func(fs, ctx uintptr, attr uint32, created, accessed, written, changed uint64, out *fileInfo) uintptr {
			return call(fs, "set time of", func(v *Drive) status { return v.setTime(ctx, written, out) })
		}),
		SetFileSize: cb(func(fs, ctx uintptr, size uint64, onlyRoom uint8, out *fileInfo) uintptr {
			return call(fs, "resize", func(v *Drive) status {
				if onlyRoom != 0 {
					return v.reserve(ctx, int64(size), out)
				}
				return v.resize(ctx, int64(size), out)
			})
		}),
		CanDelete: cb(func(fs, ctx uintptr, name *uint16) uintptr {
			return call(fs, "may delete", func(v *Drive) status { return v.mayDelete(ctx) })
		}),
		Rename: cb(func(fs, ctx uintptr, from, to *uint16, replace uint8) uintptr {
			return call(fs, "rename", func(v *Drive) status { return v.rename(ctx, pathOf(from), pathOf(to), replace != 0) })
		}),
		GetSecurity: cb(func(fs, ctx uintptr, list unsafe.Pointer, size *uintptr) uintptr {
			return call(fs, "rights", func(v *Drive) status { return v.rightsOfOpen(ctx, list, size) })
		}),
		SetSecurity: cb(func(fs, ctx uintptr, what uint32, list unsafe.Pointer) uintptr {
			return call(fs, "set rights of", func(v *Drive) status { return v.setRights(ctx) })
		}),
		ReadDirectory: cb(func(fs, ctx uintptr, pattern, after *uint16, buf *byte, n uint32, got *uint32) uintptr {
			return call(fs, "list", func(v *Drive) status {
				start := after == nil
				return v.list(ctx, start, text(after), unsafe.Slice(buf, n))
			})
		}),
		GetDirInfoByName: cb(func(fs, ctx uintptr, name *uint16, out unsafe.Pointer) uintptr {
			return call(fs, "find", func(v *Drive) status { return v.find(ctx, text(name), out) })
		}),
		DispatcherStopped: cb(func(fs uintptr, normally uint8) uintptr {
			return call(fs, "stop", func(v *Drive) status {
				if normally == 0 {
					go v.Unmount()
				}
				return ok
			})
		}),
	}
})

func text(p *uint16) string {
	if p == nil {
		return ""
	}
	return windows.UTF16PtrToString(p)
}

// pathOf makes "/a/b" of `\a\b`.
func pathOf(p *uint16) string { return strings.ReplaceAll(text(p), `\`, "/") }

// attach makes the drive appear.
func (v *Drive) attach(p volumeParams, trace string) error {
	l, err := load()
	if err != nil {
		return err
	}
	v.lib = l
	p.Version = uint16(unsafe.Sizeof(p))
	device, _ := windows.UTF16PtrFromString("WinFsp.Disk")
	if r, _, _ := l.create.Call(uintptr(unsafe.Pointer(device)), uintptr(unsafe.Pointer(&p)), uintptr(unsafe.Pointer(table())), uintptr(unsafe.Pointer(&v.fs))); int32(r) < 0 {
		return fmt.Errorf("the drive could not be made (%x)", uint32(r))
	}
	drives.Store(v.fs, v)
	// By default the driver's library lets everything that opens, deletes or
	// renames wait for each other. We can do these at the same time.
	l.guard.Call(v.fs, 0, 0)
	if trace != "" {
		name, err := windows.UTF16PtrFromString(trace)
		if err != nil {
			return err
		}
		h, err := windows.CreateFile(name, windows.FILE_APPEND_DATA, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			return err
		}
		l.traceTo.Call(uintptr(h))
		l.trace.Call(v.fs, 0xffffffff)
	}
	at := v.letter
	if Global() {
		at = `\\.\` + at // for every program, also those that run as administrator
	}
	name, err := windows.UTF16PtrFromString(at)
	if err != nil {
		return err
	}
	if r, _, _ := l.letter.Call(v.fs, uintptr(unsafe.Pointer(name))); int32(r) < 0 {
		v.detach()
		return fmt.Errorf("%s could not be used (%x)", v.letter, uint32(r))
	}
	// A program may open as many files at once as there are processors, and each of
	// them can take a while.
	if r, _, _ := l.start.Call(v.fs, uintptr(32+runtime.NumCPU())); int32(r) < 0 {
		v.detach()
		return fmt.Errorf("the drive did not start (%x)", uint32(r))
	}
	v.started = true
	return nil
}

// detach takes the drive away. Nothing may be waiting for an answer any more:
// the memory the driver wants its answers in ends with the drive.
func (v *Drive) detach() {
	if v.started {
		v.lib.stop.Call(v.fs)
	}
	v.lib.remove.Call(v.fs)
	drives.Delete(v.fs)
}

// send gives the driver the answer to a request it was told to wait for.
func (v *Drive) send(kind uint32, hint uint64, n int, s status, i *fileInfo) {
	r := response{Kind: kind, Hint: hint, Count: uint32(n), Status: uint32(s)}
	if i != nil {
		r.Info = *i
	}
	r.Size = uint16(unsafe.Sizeof(r))
	v.lib.answer.Call(v.fs, uintptr(unsafe.Pointer(&r)))
}

const (
	fileName  = 0x1
	folder    = 0x2
	size      = 0x8
	written   = 0x10
	added     = 1
	removed   = 2
	different = 3
)

// spread tells Windows about changes that did not come from a program here.
func (v *Drive) spread(all []link.News) {
	for some := range slices.Chunk(all, 1000) {
		var b []byte
		for _, n := range some {
			name, err := windows.UTF16FromString(strings.ReplaceAll(shownPath(n.Path), "/", `\`))
			if err != nil {
				continue
			}
			what, action := uint32(fileName), uint32(added)
			if n.Dir {
				what = folder
			}
			switch n.What {
			case link.Went:
				action = removed
			case link.Differs:
				what, action = size|written, different
			}
			name = name[:len(name)-1]
			long := 12 + 2*len(name)
			at := len(b)
			b = append(b, make([]byte, (long+7)&^7)...)
			*(*uint16)(unsafe.Pointer(&b[at])) = uint16(long)
			*(*uint32)(unsafe.Pointer(&b[at+4])) = what
			*(*uint32)(unsafe.Pointer(&b[at+8])) = action
			copy(unsafe.Slice((*uint16)(unsafe.Pointer(&b[at+12])), len(name)), name)
		}
		if len(b) == 0 {
			continue
		}
		r, _, _ := v.lib.notifyBegin.Call(v.fs, 10000)
		if int32(r) >= 0 {
			r, _, _ = v.lib.notify.Call(v.fs, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
			v.lib.notifyEnd.Call(v.fs)
		}
		if int32(r) < 0 {
			v.log("Windows did not take %d changes (%x)", len(some), uint32(r))
		}
	}
}
