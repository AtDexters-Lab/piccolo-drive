//go:build windows

package win

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// Tray is the icon next to the clock.
type Tray struct {
	icon   uintptr
	tip    string
	menu   func() []Item // what to offer right now
	open   func()        // for a click on the icon
	tapped func()        // for a click on the last message
	icons  map[int]uintptr
}

// Item is a line in a menu. One without Do is only read; an empty one is a
// line between others.
type Item struct {
	Text string
	Do   func()
	Main bool // what a click on the icon does
	Tick bool
}

type notifyIcon struct {
	Size        uint32
	Window      uintptr
	ID, Flags   uint32
	Message     uint32
	Icon        uintptr
	Tip         [128]uint16
	State, Mask uint32
	Info        [256]uint16
	Version     uint32
	Title       [64]uint16
	InfoFlags   uint32
	GUID        windows.GUID
	BalloonIcon uintptr
}

var theTray *Tray

// NewTray shows the icon.
func NewTray(icon int, tip string, open func(), menu func() []Item) *Tray {
	theTray = &Tray{tip: tip, open: open, menu: menu, icons: map[int]uintptr{}}
	theTray.icon = theTray.load(icon)
	theTray.add()
	return theTray
}

func (t *Tray) load(id int) uintptr {
	if t.icons[id] == 0 {
		t.icons[id] = Icon(id, 16)
	}
	return t.icons[id]
}

func (t *Tray) call(what uint32, n *notifyIcon) bool {
	n.Size, n.Window, n.ID = uint32(unsafe.Sizeof(*n)), main, 1
	r, _, _ := pNotifyIcon.Call(uintptr(what), uintptr(unsafe.Pointer(n)))
	return r != 0
}

func (t *Tray) add() {
	n := notifyIcon{Flags: 1 | 2 | 4 | 0x80, Message: wmTray, Icon: t.icon}
	put(n.Tip[:], t.tip)
	if t.call(0, &n) {
		t.call(4, &notifyIcon{Version: 4})
	}
}

// Set changes the icon and the words that show when the mouse is over it.
func (t *Tray) Set(icon int, tip string) {
	if h := t.load(icon); h != t.icon || tip != t.tip {
		t.icon, t.tip = h, tip
		n := notifyIcon{Flags: 2 | 4 | 0x80, Icon: h}
		put(n.Tip[:], tip)
		t.call(1, &n)
	}
}

// Say shows a short message. tapped runs if somebody clicks on it.
func (t *Tray) Say(title, text string, tapped func()) {
	t.tapped = tapped
	n := notifyIcon{Flags: 0x10, InfoFlags: 4 | 0x20, BalloonIcon: Icon(1, 32)}
	put(n.Title[:], title)
	put(n.Info[:], text)
	t.call(1, &n)
}

// Remove takes the icon away.
func (t *Tray) Remove() { t.call(2, &notifyIcon{}) }

func put(to []uint16, s string) {
	u, err := windows.UTF16FromString(s)
	if err != nil {
		return
	}
	if len(u) > len(to) {
		u = append(u[:len(to)-2], '…', 0)
	}
	copy(to, u)
}

// event is what somebody did with the icon, and where that is on the screen.
func (t *Tray) event(what uint32, x, y int16) {
	switch what {
	case 0x400, 0x401: // clicked, or chosen with the keyboard
		t.open()
	case 0x405: // somebody clicked on the message
		if t.tapped != nil {
			t.tapped()
		}
	case wmContext:
		t.show(uintptr(int(x)), uintptr(int(y)))
	}
}

func (t *Tray) show(x, y uintptr) {
	m, _, _ := pCreatePopupMenu.Call()
	defer pDestroyMenu.Call(m)
	all := t.menu()
	for i, x := range all {
		flags := uintptr(0)
		switch {
		case x.Text == "":
			flags = 0x800
		case x.Do == nil:
			flags = 0x1 | 0x2
		}
		if x.Tick {
			flags |= 0x8
		}
		pAppendMenu.Call(m, flags, uintptr(i+1), uintptr(unsafe.Pointer(utf(x.Text))))
		if x.Main {
			pSetMenuDefault.Call(m, uintptr(i+1), 0)
		}
	}
	pSetForeground.Call(main) // or the menu stays open when somebody clicks elsewhere
	// Above that place, and not behind the taskbar.
	r, _, _ := pTrackPopupMenu.Call(m, 0x100|0x2|0x20|0x10000, x, y, main, 0)
	pPostMessage.Call(main, 0, 0, 0)
	if i := int(int32(r)) - 1; i >= 0 && i < len(all) && all[i].Do != nil {
		all[i].Do()
	}
}
