//go:build windows

package win

import (
	"encoding/binary"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	pGetDC     = user32.NewProc("GetDC")
	pReleaseDC = user32.NewProc("ReleaseDC")
	pDrawText  = user32.NewProc("DrawTextW")
	pSelect    = gdi32.NewProc("SelectObject")
	pStock     = gdi32.NewProc("GetStockObject")

	pGetWindow  = user32.NewProc("GetWindow")
	pWindowRect = user32.NewProc("GetWindowRect")
)

// Page is what a card shows: one thing to do, with a few words about it.
type Page struct {
	Heading, Text string
	Fields        []Field
	Button        string
	Shield        bool // Windows will ask for permission
	Do            func(values []string)
}

// Field is something to fill in.
type Field struct{ Label, Value, Hint string }

// Card is a small window with one page.
type Card struct {
	window    uintptr
	page      Page
	note      string // below the fields
	bad, busy bool
	doing     string // on the button while it is busy
	closed    func()
	edits     []uintptr
	small     map[uintptr]uint32 // texts that are not black
	button    uintptr
	fonts     [3]uintptr
}

const (
	cardWidth = 440
	margin    = 24
	black     = 0x201c1a // as Windows writes colours: blue, green, red
	grey      = 0x606060
	red       = 0x1c2bc4
)

type font struct {
	Height, Width, Escapement, Orientation, Weight                   int32
	Italic, Underline, StrikeOut, CharSet, Out, Clip, Quality, Pitch uint8
	Face                                                             [32]uint16
}

// NewCard opens a card. closed runs when somebody closes it.
func NewCard(title string, p Page, closed func()) *Card {
	registerCard()
	c := &Card{page: p, closed: closed}
	d := dpi(0)
	const style = 0x00C80000 | 0x02000000 // caption, system menu, no flicker
	c.window, _, _ = pCreateWindow.Call(0, uintptr(unsafe.Pointer(utf("PiccoloCard"))), uintptr(unsafe.Pointer(utf(title))), style, 0, 0, 100*d/96, 100*d/96, 0, 0, instance(), 0)
	windowsOf[c.window] = c.event
	c.build()
	c.middle()
	pShowWindow.Call(c.window, 5)
	pSetForeground.Call(c.window)
	c.focus()
	front = c.window
	return c
}

var registerCard = func() func() {
	done := false
	return func() {
		if !done {
			done = true
			register("PiccoloCard", 0)
		}
	}
}()

// Show brings the card to the front.
func (c *Card) Show() { pShowWindow.Call(c.window, 9); pSetForeground.Call(c.window) }

// Turn shows another page.
func (c *Card) Turn(p Page) {
	c.page, c.note, c.bad, c.busy = p, "", false, false
	c.build()
	c.focus()
}

// Values returns what was typed.
func (c *Card) Values() (all []string) {
	for _, e := range c.edits {
		all = append(all, textOf(e))
	}
	return all
}

// Busy says what is going on. Nothing can be changed until Turn or Trouble.
func (c *Card) Busy(button, note string) {
	c.keep()
	c.busy, c.bad, c.doing, c.note = true, false, button, note
	c.build()
}

// Trouble says what went wrong and lets somebody try again.
func (c *Card) Trouble(note string) {
	c.keep()
	c.busy, c.bad, c.note = false, true, note
	c.build()
	c.focus()
}

// Close closes the card without asking.
func (c *Card) Close() {
	c.closed = nil
	if c.window != 0 {
		pDestroyWindow.Call(c.window)
	}
}

func (c *Card) keep() {
	for i, v := range c.Values() {
		c.page.Fields[i].Value = v
	}
}

func (c *Card) focus() {
	for i, e := range c.edits {
		if c.page.Fields[i].Value == "" {
			pSetFocus.Call(e)
			return
		}
	}
	if c.bad && len(c.edits) > 0 { // to put in something else
		pSetFocus.Call(c.edits[0])
		return
	}
	pSetFocus.Call(c.button)
}

func (c *Card) event(kind uint32, w, l uintptr) (uintptr, bool) {
	switch kind {
	case wmClose:
		pDestroyWindow.Call(c.window)
		return 0, true
	case wmDestroy:
		delete(windowsOf, c.window)
		if front == c.window {
			front = 0
		}
		c.window = 0
		for _, f := range c.fonts {
			pDeleteObject.Call(f)
		}
		if c.closed != nil {
			c.closed()
		}
		return 0, true
	case wmCommand:
		switch w & 0xFFFF {
		case 1:
			if !c.busy && c.page.Do != nil {
				c.page.Do(c.Values())
			}
		case 2:
			pDestroyWindow.Call(c.window)
		}
		return 0, true
	case wmStatic:
		if colour, there := c.small[l]; there {
			pSetTextColor.Call(w, uintptr(colour))
		}
		pSetBkMode.Call(w, 1)
		white, _, _ := pStock.Call(0)
		return white, true
	case wmErase:
		var r rect
		pGetClientRect.Call(c.window, uintptr(unsafe.Pointer(&r)))
		white, _, _ := pStock.Call(0)
		band, _, _ := pSysColorBrush.Call(15)
		foot := r
		foot.Top = r.Bottom - int32(60*dpi(c.window)/96)
		pFillRect.Call(w, uintptr(unsafe.Pointer(&r)), white)
		pFillRect.Call(w, uintptr(unsafe.Pointer(&foot)), band)
		return 1, true
	case wmDpi:
		c.keep()
		c.build()
		return 0, true
	}
	return 0, false
}

// build makes everything on the card anew.
func (c *Card) build() {
	for {
		child, _, _ := pGetWindow.Call(c.window, 5)
		if child == 0 {
			break
		}
		pDestroyWindow.Call(child)
	}
	d := dpi(c.window)
	at := func(n int32) int32 { return n * int32(d) / 96 }
	for i, x := range []struct {
		size, weight int32
		face         string
	}{{14, 400, "Segoe UI"}, {20, 600, "Segoe UI Semibold"}, {12, 400, "Segoe UI"}} {
		if c.fonts[i] != 0 {
			pDeleteObject.Call(c.fonts[i])
		}
		f := font{Height: -at(x.size), Weight: x.weight, CharSet: 1, Quality: 5}
		copy(f.Face[:], windows.StringToUTF16(x.face))
		c.fonts[i], _, _ = pCreateFont.Call(uintptr(unsafe.Pointer(&f)))
	}
	c.small, c.edits = map[uintptr]uint32{}, nil
	make := func(kind, text string, style, more uint32, x, y, w, h int32, f, id int) uintptr {
		p, _, _ := pCreateWindow.Call(uintptr(more), uintptr(unsafe.Pointer(utf(kind))), uintptr(unsafe.Pointer(utf(text))), uintptr(0x50000000|style),
			uintptr(at(x)), uintptr(at(y)), uintptr(at(w)), uintptr(at(h)), c.window, uintptr(id), instance(), 0)
		pSendMessage.Call(p, wmSetFont, c.fonts[f], 1)
		return p
	}
	words := func(text string, x, y, w int32, f int, colour uint32) (bottom int32) {
		h := c.measure(text, at(w), c.fonts[f])*96/int32(d) + 2
		c.small[make("STATIC", text, 0x80, 0, x, y, w, h, f, 0)] = colour // SS_NOPREFIX
		return y + h
	}
	const inner = cardWidth - 2*margin
	icon := make("STATIC", "", 0x3|0x40, 0, margin, margin, 40, 40, 0, 0) // an icon in its own size
	pSendMessage.Call(icon, 0x0170, Icon(1, 40), 0)
	y := words(c.page.Heading, margin+54, margin-4, inner-54, 1, black)
	y = words(c.page.Text, margin+54, y+4, inner-54, 0, grey)
	y = max(y, margin+40) + 16
	for i, f := range c.page.Fields {
		y = words(f.Label, margin, y, inner, 0, black) + 3
		e := make("EDIT", f.Value, 0x10000|0x80, 0x200, margin, y, inner, 27, 0, 100+i) // a tab stop that scrolls sideways
		if c.busy {
			pEnableWindow.Call(e, 0)
		}
		pSendMessage.Call(e, 0x00B1, 0, ^uintptr(0)) // all of it is picked
		c.edits = append(c.edits, e)
		y += 27
		if f.Hint != "" {
			y = words(f.Hint, margin, y+3, inner, 2, grey)
		}
		y += 12
	}
	if c.note != "" {
		colour := uint32(grey)
		if c.bad {
			colour = red
		}
		y = words(c.note, margin, y, inner, 0, colour) + 12
	}
	high := y + 4 + 60
	text := c.page.Button
	if c.busy {
		text = c.doing
	}
	c.button = make("BUTTON", text, 0x10000|0x1, 0, cardWidth-margin-124, high-46, 124, 32, 0, 1)
	if c.page.Shield && !c.busy {
		pSendMessage.Call(c.button, 0x160C, 0, 1)
	}
	if c.busy {
		pEnableWindow.Call(c.button, 0)
	}
	r := rect{0, 0, at(cardWidth), at(high)}
	pAdjustRect.Call(uintptr(unsafe.Pointer(&r)), 0x00C80000, 0, 0, d)
	pSetWindowPos.Call(c.window, 0, 0, 0, uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top), 0x2|0x4|0x10)
	pInvalidate.Call(c.window, 0, 1)
}

func (c *Card) measure(text string, w int32, f uintptr) int32 {
	dc, _, _ := pGetDC.Call(c.window)
	defer pReleaseDC.Call(c.window, dc)
	old, _, _ := pSelect.Call(dc, f)
	defer pSelect.Call(dc, old)
	r := rect{0, 0, w, 0}
	pDrawText.Call(dc, uintptr(unsafe.Pointer(utf(text))), ^uintptr(0), uintptr(unsafe.Pointer(&r)), 0x10|0x400|0x800) // wrap, only measure, no underlines
	return r.Bottom
}

// middle puts the card in the middle of the screen where the mouse is.
func (c *Card) middle() {
	var at point
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&at)))
	screen, _, _ := pMonitorFromPoint.Call(*(*uintptr)(unsafe.Pointer(&at)), 2)
	m := struct {
		Size       uint32
		Full, Work rect
		Flags      uint32
	}{Size: 40}
	pMonitorInfo.Call(screen, uintptr(unsafe.Pointer(&m)))
	var r rect
	pWindowRect.Call(c.window, uintptr(unsafe.Pointer(&r)))
	x := m.Work.Left + (m.Work.Right-m.Work.Left-(r.Right-r.Left))/2
	y := m.Work.Top + (m.Work.Bottom-m.Work.Top-(r.Bottom-r.Top))*2/5
	pSetWindowPos.Call(c.window, 0, uintptr(x), uintptr(y), 0, 0, 0x1|0x4|0x10)
}

func textOf(h uintptr) string {
	n, _, _ := pGetTextLength.Call(h)
	b := make([]uint16, n+1)
	pGetWindowText.Call(h, uintptr(unsafe.Pointer(&b[0])), n+1)
	return windows.UTF16ToString(b)
}

// Ask shows a message with one or two buttons, the safer one last, and reports
// whether somebody chose the first.
func Ask(title, heading, text, yes, no string) bool {
	var b []byte
	u32 := func(n uint32) { b = binary.LittleEndian.AppendUint32(b, n) }
	ptr := func(p uintptr) { b = binary.LittleEndian.AppendUint64(b, uint64(p)) }
	keep := []*uint16{utf(title), utf(heading), utf(text), utf(yes), utf(no)}
	var buttons []byte
	count, usual := uint32(1), uint32(101)
	buttons = binary.LittleEndian.AppendUint32(buttons, 101)
	buttons = binary.LittleEndian.AppendUint64(buttons, uint64(uintptr(unsafe.Pointer(keep[3]))))
	if no != "" {
		count, usual = 2, 102
		buttons = binary.LittleEndian.AppendUint32(buttons, 102)
		buttons = binary.LittleEndian.AppendUint64(buttons, uint64(uintptr(unsafe.Pointer(keep[4]))))
	}
	u32(160)
	ptr(0)
	ptr(instance())
	u32(0x8) // it can be closed with Esc
	u32(0)
	ptr(uintptr(unsafe.Pointer(keep[0])))
	ptr(1) // our icon
	ptr(uintptr(unsafe.Pointer(keep[1])))
	ptr(uintptr(unsafe.Pointer(keep[2])))
	u32(count)
	ptr(uintptr(unsafe.Pointer(&buttons[0])))
	u32(usual)
	b = append(b, make([]byte, 160-len(b))...)
	var chosen int32
	pTaskDialog.Call(uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&chosen)), 0, 0)
	runtime.KeepAlive(keep)
	runtime.KeepAlive(buttons)
	return chosen == 101
}
