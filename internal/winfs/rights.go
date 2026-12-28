//go:build windows

package winfs

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// What a program may do with a file, in the words of Windows.
const (
	readData        = 0x1
	writeData       = 0x2 // in a folder: add a file
	appendData      = 0x4 // in a folder: add a folder
	writeMore       = 0x10
	execute         = 0x20
	deleteChild     = 0x40
	writeAttributes = 0x100
	deleteIt        = 0x10000
	writeRights     = 0x40000
	writeOwner      = 0x80000
	whatIsAllowed   = 0x2000000
)

// harm is what nobody may do with what belongs to the owner of the disk.
func harm(dir bool) uint32 {
	if dir {
		return writeMore | deleteChild | writeAttributes | deleteIt | writeRights | writeOwner
	}
	return writeData | appendData | writeMore | writeAttributes | deleteIt | writeRights | writeOwner
}

// rights are the access lists Windows gets to see. They make programs behave
// right, for instance save a copy instead of trying to save over a file. What
// protects the owner's files is the box itself.
type rights struct {
	top, file, folder, mine, bin []byte
}

func newRights() (r rights, err error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return r, err
	}
	me := u.User.Sid.String()
	list := func(owner, flags, may string) []byte {
		if err != nil {
			return nil
		}
		var sd *windows.SECURITY_DESCRIPTOR
		if sd, err = windows.SecurityDescriptorFromString(fmt.Sprintf("O:%sG:%sD:P(A;%[3]s;%[4]s;;;SY)(A;%[3]s;%[4]s;;;BA)(A;%[3]s;%[4]s;;;%[5]s)", owner, owner, flags, may, me)); err != nil {
			return nil
		}
		return append([]byte(nil), unsafe.Slice((*byte)(unsafe.Pointer(sd)), sd.Length())...)
	}
	// "Creator owner" is what Windows says whose permission is needed.
	r.top = list("CO", "", "0x1200a9")        // look
	r.file = list("CO", "", "0x1200a9")       // read
	r.folder = list("CO", "OICI", "0x1200af") // read, and add something
	r.mine = list(me, "OICI", "FA")           // everything
	r.bin = r.mine                            // Windows wants exactly these, or it does without a bin
	return r, err
}

func (r *rights) of(i link.Info) []byte {
	switch {
	case i.Path == "/":
		return r.top
	case wire.InBin(i.Path):
		return r.bin
	case i.Mine():
		return r.mine
	case i.Dir:
		return r.folder
	}
	return r.file
}

// give copies an access list to where the driver wants it.
func give(b []byte, list unsafe.Pointer, size *uintptr) status {
	if size == nil {
		return ok
	}
	room := *size
	*size = uintptr(len(b))
	if room < uintptr(len(b)) {
		return bufferTooSmall
	}
	if list != nil {
		copy(unsafe.Slice((*byte)(list), len(b)), b)
	}
	return ok
}
