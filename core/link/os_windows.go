package link

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// sparse tells Windows not to fill what was never written with zeros. Without
// it, changing something at the end of a huge file would write all of it. But
// nothing can be read from a sparse file while Windows makes it safe on the
// disk, which can take long, so only those that need it are sparse.
func sparse(f *os.File) {
	var n uint32
	windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &n, nil)
}

// openLoosely opens a file to read it, without standing in anybody's way: others
// can delete it meanwhile.
func openLoosely(name string) (*os.File, error) {
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(n, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(h), name), nil
}

var regCreateKeyEx = windows.NewLazySystemDLL("advapi32.dll").NewProc("RegCreateKeyExW")

// runID names the time since somebody has signed in here. Windows never writes
// a volatile key to the disk, so it is gone after a power cut and a restart.
func runID() string {
	const volatile = 1
	name, _ := windows.UTF16PtrFromString(`Software\Piccolo Drive running`)
	var k registry.Key
	if bad, _, _ := regCreateKeyEx.Call(uintptr(registry.CURRENT_USER), uintptr(unsafe.Pointer(name)), 0, 0, volatile,
		registry.QUERY_VALUE|registry.SET_VALUE, 0, uintptr(unsafe.Pointer(&k)), 0); bad != 0 {
		return ""
	}
	defer k.Close()
	if id, _, err := k.GetStringValue("id"); err == nil {
		return id
	}
	id := newID()
	if k.SetStringValue("id", id) != nil {
		return ""
	}
	return id
}
