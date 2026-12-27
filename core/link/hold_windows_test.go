package link

import (
	"syscall"
	"testing"
)

// hold opens files and lets nobody else do that, as a virus scanner may.
func hold(t *testing.T, names ...string) (free func()) {
	t.Helper()
	if len(names) == 0 {
		t.Fatal("there is nothing to hold")
	}
	var all []syscall.Handle
	for _, x := range names {
		p, err := syscall.UTF16PtrFromString(x)
		if err != nil {
			t.Fatal(err)
		}
		h, err := syscall.CreateFile(p, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, h)
	}
	return func() {
		for _, h := range all {
			syscall.CloseHandle(h)
		}
	}
}
