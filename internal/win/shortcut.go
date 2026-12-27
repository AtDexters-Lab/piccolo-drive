//go:build windows

package win

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var pCreateInstance = windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")

// object is something that Windows gives us with a list of functions.
type object struct{ calls *[32]uintptr }

func (o *object) call(n int, args ...uintptr) error {
	r, _, _ := syscall.SyscallN(o.calls[n], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	if int32(r) < 0 {
		return fmt.Errorf("Windows answered %08x", uint32(r))
	}
	return nil
}

// Shortcut makes a link to a program, as in the Start menu.
func Shortcut(file, program, args, words string) error {
	runtime.LockOSThread() // what comes next counts for this thread only
	defer runtime.UnlockOSThread()
	windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED)
	defer windows.CoUninitialize()
	shellLink := windows.GUID{Data1: 0x00021401, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iShellLink := windows.GUID{Data1: 0x000214F9, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iFile := windows.GUID{Data1: 0x0000010B, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	var l, f *object
	if r, _, _ := pCreateInstance.Call(uintptr(unsafe.Pointer(&shellLink)), 0, 1, uintptr(unsafe.Pointer(&iShellLink)), uintptr(unsafe.Pointer(&l))); int32(r) < 0 {
		return fmt.Errorf("Windows answered %08x", uint32(r))
	}
	defer l.call(2)
	for _, x := range []struct {
		n int
		s string
	}{{20, program}, {11, args}, {7, words}} {
		if err := l.call(x.n, uintptr(unsafe.Pointer(utf(x.s)))); err != nil {
			return err
		}
	}
	if err := l.call(0, uintptr(unsafe.Pointer(&iFile)), uintptr(unsafe.Pointer(&f))); err != nil {
		return err
	}
	defer f.call(2)
	return f.call(6, uintptr(unsafe.Pointer(utf(file))), 1)
}
