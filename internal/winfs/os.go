//go:build windows

package winfs

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

func full(err error) bool {
	return errors.Is(err, link.ErrFull) || errors.Is(err, windows.ERROR_DISK_FULL) || errors.Is(err, windows.ERROR_HANDLE_DISK_FULL)
}

// Free returns how much room there is on the disk that holds dir.
func Free(dir string) int64 {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0
	}
	var mine, size, all uint64
	if windows.GetDiskFreeSpaceEx(p, &mine, &size, &all) != nil {
		return 0
	}
	return int64(mine)
}

var powerStatus = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetSystemPowerStatus")

// Mains reports whether this computer has mains power, or no battery at all.
func Mains() bool {
	var s struct {
		mains, battery, percent, saver byte
		left, full                     uint32
	}
	ok, _, _ := powerStatus.Call(uintptr(unsafe.Pointer(&s)))
	return ok != 0 && s.mains != 0
}

var changeNotify = windows.NewLazySystemDLL("shell32.dll").NewProc("SHChangeNotify")

// readAgain makes File Explorer read a folder again, if some window shows it.
func readAgain(dir string) {
	if p, err := windows.UTF16PtrFromString(dir); err == nil {
		changeNotify.Call(0x1000, 0x3005, uintptr(unsafe.Pointer(p)), 0)
	}
}

// processes remembers which programs are only looking around: previews, the
// search index, virus scanners and everything else that runs as a service.
// What they open does not count as opened by a person.
type processes struct {
	mu sync.Mutex
	m  map[int]seen
}

type seen struct {
	name  string // its file
	class int
	at    time.Time
}

var looking = map[string]bool{
	"explorer.exe": true, "dllhost.exe": true, "prevhost.exe": true, "searchindexer.exe": true, "searchprotocolhost.exe": true,
	"searchfilterhost.exe": true, "runtimebroker.exe": true,
	"backgroundtaskhost.exe": true, "sihost.exe": true,
}

// scanning are virus scanners, and so is every service that is not in the list
// above.
var scanning = map[string]bool{"msmpeng.exe": true, "mssense.exe": true, "smartscreen.exe": true, "system": true}

func (ps *processes) look(pid int) seen {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if s, ok := ps.m[pid]; ok && time.Since(s.at) < 20*time.Second {
		return s
	}
	s := seen{Program(pid), wire.Waiting, time.Now()}
	session, name := uint32(0), strings.ToLower(s.name)
	service := pid > 0 && windows.ProcessIdToSessionId(uint32(pid), &session) == nil && session == 0
	if looking[name] {
		s.class = wire.Background
	} else if service || scanning[name] {
		s.class = link.Scan
	}
	if ps.m == nil || len(ps.m) > 500 {
		ps.m = map[int]seen{}
	}
	ps.m[pid] = s
	return s
}

// Program returns the file name of a running program.
func Program(pid int) string {
	if pid <= 0 {
		return ""
	}
	if pid == 4 {
		return "System"
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	b := make([]uint16, 1024)
	n := uint32(len(b))
	if windows.QueryFullProcessImageName(h, 0, &b[0], &n) != nil {
		return ""
	}
	return filepath.Base(windows.UTF16ToString(b[:n]))
}
