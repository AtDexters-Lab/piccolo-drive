//go:build windows

// Package win is the small part of Windows' own interface that the app needs:
// an icon next to the clock with a menu, one small window, and short messages.
// Everything here must be called from the thread that runs Loop, except Do.
package win

import (
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	comctl32 = windows.NewLazySystemDLL("comctl32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	pRegisterClass     = user32.NewProc("RegisterClassExW")
	pCreateWindow      = user32.NewProc("CreateWindowExW")
	pDefWindowProc     = user32.NewProc("DefWindowProcW")
	pDestroyWindow     = user32.NewProc("DestroyWindow")
	pShowWindow        = user32.NewProc("ShowWindow")
	pGetMessage        = user32.NewProc("GetMessageW")
	pTranslateMessage  = user32.NewProc("TranslateMessage")
	pDispatchMessage   = user32.NewProc("DispatchMessageW")
	pPostMessage       = user32.NewProc("PostMessageW")
	pPostQuit          = user32.NewProc("PostQuitMessage")
	pSendMessage       = user32.NewProc("SendMessageW")
	pIsDialogMessage   = user32.NewProc("IsDialogMessageW")
	pSetWindowText     = user32.NewProc("SetWindowTextW")
	pGetWindowText     = user32.NewProc("GetWindowTextW")
	pGetTextLength     = user32.NewProc("GetWindowTextLengthW")
	pEnableWindow      = user32.NewProc("EnableWindow")
	pSetFocus          = user32.NewProc("SetFocus")
	pSetForeground     = user32.NewProc("SetForegroundWindow")
	pLoadImage         = user32.NewProc("LoadImageW")
	pLoadCursor        = user32.NewProc("LoadCursorW")
	pDpiForSystem      = user32.NewProc("GetDpiForSystem")
	pDpiForWindow      = user32.NewProc("GetDpiForWindow")
	pMetrics           = user32.NewProc("GetSystemMetricsForDpi")
	pParameters        = user32.NewProc("SystemParametersInfoForDpi")
	pAdjustRect        = user32.NewProc("AdjustWindowRectExForDpi")
	pSetWindowPos      = user32.NewProc("SetWindowPos")
	pGetCursorPos      = user32.NewProc("GetCursorPos")
	pMonitorFromPoint  = user32.NewProc("MonitorFromPoint")
	pMonitorInfo       = user32.NewProc("GetMonitorInfoW")
	pCreatePopupMenu   = user32.NewProc("CreatePopupMenu")
	pAppendMenu        = user32.NewProc("AppendMenuW")
	pTrackPopupMenu    = user32.NewProc("TrackPopupMenuEx")
	pDestroyMenu       = user32.NewProc("DestroyMenu")
	pSetMenuDefault    = user32.NewProc("SetMenuDefaultItem")
	pRegisterMessage   = user32.NewProc("RegisterWindowMessageW")
	pFindWindow        = user32.NewProc("FindWindowW")
	pAllowForeground   = user32.NewProc("AllowSetForegroundWindow")
	pWindowProcess     = user32.NewProc("GetWindowThreadProcessId")
	pFillRect          = user32.NewProc("FillRect")
	pGetClientRect     = user32.NewProc("GetClientRect")
	pInvalidate        = user32.NewProc("InvalidateRect")
	pSysColorBrush     = user32.NewProc("GetSysColorBrush")
	pOpenClipboard     = user32.NewProc("OpenClipboard")
	pCloseClipboard    = user32.NewProc("CloseClipboard")
	pGetClipboard      = user32.NewProc("GetClipboardData")
	pCreateFont        = gdi32.NewProc("CreateFontIndirectW")
	pDeleteObject      = gdi32.NewProc("DeleteObject")
	pSetTextColor      = gdi32.NewProc("SetTextColor")
	pSetBkMode         = gdi32.NewProc("SetBkMode")
	pNotifyIcon        = shell32.NewProc("Shell_NotifyIconW")
	pShellExecute      = shell32.NewProc("ShellExecuteExW")
	pChangeNotify      = shell32.NewProc("SHChangeNotify")
	pTaskDialog        = comctl32.NewProc("TaskDialogIndirect")
	pInitControls      = comctl32.NewProc("InitCommonControlsEx")
	pGlobalLock        = kernel32.NewProc("GlobalLock")
	pGlobalUnlock      = kernel32.NewProc("GlobalUnlock")
	pGetModuleHandle   = kernel32.NewProc("GetModuleHandleW")
	pTaskbarCreatedMsg uint32
)

const (
	wmCreate     = 0x0001
	wmDestroy    = 0x0002
	wmClose      = 0x0010
	wmEndSession = 0x0016
	wmErase      = 0x0014
	wmSetFont    = 0x0030
	wmCopyData   = 0x004A
	wmContext    = 0x007B
	wmSetIcon    = 0x0080
	wmCommand    = 0x0111
	wmStatic     = 0x0138 // WM_CTLCOLORSTATIC
	wmDpi        = 0x02E0
	wmTray       = 0x8001
	wmDo         = 0x8002
)

type point struct{ X, Y int32 }
type rect struct{ Left, Top, Right, Bottom int32 }

type message struct {
	Window uintptr
	Kind   uint32
	W, L   uintptr
	Time   uint32
	At     point
	_      uint32
}

type class struct {
	Size, Style              uint32
	Proc                     uintptr
	ClassExtra, WindowExtra  int32
	Instance                 uintptr
	Icon, Cursor, Background uintptr
	Menu, Name               *uint16
	Small                    uintptr
}

type copied struct {
	Kind uintptr
	Size uint32
	Data uintptr
}

func utf(s string) *uint16 {
	p, err := windows.UTF16PtrFromString(s)
	if err != nil {
		p, _ = windows.UTF16PtrFromString("")
	}
	return p
}

func instance() uintptr {
	h, _, _ := pGetModuleHandle.Call(0)
	return h
}

// windowsOf finds what belongs to a window handle.
var windowsOf = map[uintptr]func(kind uint32, w, l uintptr) (uintptr, bool){}

var windowProc = sync.OnceValue(func() uintptr {
	return windows.NewCallback(func(h uintptr, kind uint32, w, l uintptr) uintptr {
		if f := windowsOf[h]; f != nil {
			if r, done := f(kind, w, l); done {
				return r
			}
		}
		r, _, _ := pDefWindowProc.Call(h, uintptr(kind), w, l)
		return r
	})
})

func register(name string, background uintptr) {
	cursor, _, _ := pLoadCursor.Call(0, 32512)
	c := class{Proc: windowProc(), Instance: instance(), Cursor: cursor, Background: background, Name: utf(name), Icon: Icon(1, 32), Small: Icon(1, 16)}
	c.Size = uint32(unsafe.Sizeof(c))
	pRegisterClass.Call(uintptr(unsafe.Pointer(&c)))
	runtime.KeepAlive(c)
}

// Icon loads one of the program's icons in the size it has at 100 %.
func Icon(id, size int) uintptr {
	n := uintptr(size) * dpi(0) / 96
	h, _, _ := pLoadImage.Call(instance(), uintptr(id), 1, n, n, 0x8000)
	return h
}

func dpi(window uintptr) uintptr {
	if window != 0 {
		if d, _, _ := pDpiForWindow.Call(window); d != 0 {
			return d
		}
	}
	d, _, _ := pDpiForSystem.Call()
	return max(d, 96)
}

// main is the hidden window that receives what is not meant for another one.
var (
	main  uintptr
	todo  = make(chan func(), 1000)
	front uintptr // the window whose fields the Tab key goes through
)

// Tell gives words to a program that has called Start under this name. It
// returns false if none is running.
func Tell(name, words string) bool {
	other, _, _ := pFindWindow.Call(uintptr(unsafe.Pointer(utf(name))), 0)
	if other == 0 {
		return false
	}
	var pid uint32
	pWindowProcess.Call(other, uintptr(unsafe.Pointer(&pid)))
	pAllowForeground.Call(uintptr(pid))
	b := append([]byte(words), 0)
	c := copied{Kind: 1, Size: uint32(len(b)), Data: uintptr(unsafe.Pointer(&b[0]))}
	pSendMessage.Call(other, wmCopyData, 0, uintptr(unsafe.Pointer(&c)))
	runtime.KeepAlive(b)
	return true
}

// Start begins a program that runs only once. If it runs already, it gets the
// words given here and ok is false.
func Start(name, words string, heard func(words string), ending func()) (ok bool) {
	runtime.LockOSThread()
	if Tell(name, words) {
		return false
	}
	wide := utf(name)
	controls := struct{ Size, Which uint32 }{8, 0xFFFF}
	pInitControls.Call(uintptr(unsafe.Pointer(&controls)))
	r, _, _ := pRegisterMessage.Call(uintptr(unsafe.Pointer(utf("TaskbarCreated"))))
	pTaskbarCreatedMsg = uint32(r)
	register(name, 0)
	main, _, _ = pCreateWindow.Call(0, uintptr(unsafe.Pointer(wide)), uintptr(unsafe.Pointer(wide)), 0, 0, 0, 0, 0, 0, 0, instance(), 0)
	windowsOf[main] = func(kind uint32, w, l uintptr) (uintptr, bool) {
		switch kind {
		case wmDo:
			for {
				select {
				case f := <-todo:
					f()
					continue
				default:
				}
				return 0, true
			}
		case wmCopyData:
			c := (*copied)(*(*unsafe.Pointer)(unsafe.Pointer(&l)))
			if c.Size > 0 && c.Size < 10000 {
				b := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&c.Data))), c.Size-1)
				s := string(b)
				Do(func() { heard(s) })
			}
			return 1, true
		case wmEndSession:
			if w != 0 {
				ending()
			}
			return 0, true
		case wmTray:
			if theTray != nil {
				theTray.event(uint32(l&0xFFFF), int16(w), int16(w>>16))
			}
			return 0, true
		case pTaskbarCreatedMsg: // File Explorer was started again
			if theTray != nil {
				theTray.add()
			}
			return 0, true
		}
		return 0, false
	}
	return true
}

// Do runs f on the thread of Loop. It can be called from anywhere.
func Do(f func()) {
	todo <- f
	pPostMessage.Call(main, wmDo, 0, 0)
}

// Loop runs until Quit is called.
func Loop() {
	var m message
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		if front != 0 {
			if r, _, _ := pIsDialogMessage.Call(front, uintptr(unsafe.Pointer(&m))); r != 0 {
				continue
			}
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
}

// Quit ends Loop.
func Quit() { pPostQuit.Call(0) }

// Clipboard returns the text that was copied last, if there is some.
func Clipboard() string {
	if r, _, _ := pOpenClipboard.Call(main); r == 0 {
		return ""
	}
	defer pCloseClipboard.Call()
	h, _, _ := pGetClipboard.Call(13)
	if h == 0 {
		return ""
	}
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		return ""
	}
	defer pGlobalUnlock.Call(h)
	return windows.UTF16PtrToString((*uint16)(*(*unsafe.Pointer)(unsafe.Pointer(&p))))
}

type execute struct {
	Size, Mask                  uint32
	Window                      uintptr
	Verb, File, Args, Directory *uint16
	Show                        int32
	_                           int32
	Instance                    uintptr
	IDs                         uintptr
	Class                       *uint16
	Key                         uintptr
	HotKey                      uint32
	_                           uint32
	Icon                        uintptr
	Process                     windows.Handle
}

// Open opens a folder or a page as if somebody had double-clicked it.
func Open(what string) error { _, err := run("open", what, "", false); return err }

// RunAsAdministrator asks Windows for permission, runs a program and waits
// until it has ended.
func RunAsAdministrator(file, args string) (code uint32, err error) {
	p, err := run("runas", file, args, true)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(p)
	if _, err := windows.WaitForSingleObject(p, windows.INFINITE); err != nil {
		return 0, err
	}
	err = windows.GetExitCodeProcess(p, &code)
	return code, err
}

func run(verb, file, args string, keep bool) (windows.Handle, error) {
	e := execute{Mask: 0x400, Verb: utf(verb), File: utf(file), Show: 1} // no error windows from Windows itself
	if args != "" {
		e.Args = utf(args)
	}
	if keep {
		e.Mask |= 0x40
	}
	e.Size = uint32(unsafe.Sizeof(e))
	if r, _, err := pShellExecute.Call(uintptr(unsafe.Pointer(&e))); r == 0 {
		return 0, err
	}
	return e.Process, nil
}

// Cancelled reports whether somebody said no when Windows asked for permission.
func Cancelled(err error) bool { return err == syscall.Errno(windows.ERROR_CANCELLED) }

// DrivesChanged makes File Explorer look at the icons and names of drives again.
func DrivesChanged(letter string) {
	p := utf(letter + `\`)
	pChangeNotify.Call(0x2000, 5, uintptr(unsafe.Pointer(p)), 0) // the item
	pChangeNotify.Call(0x8000000, 0, 0, 0)                       // how kinds of things look
	pChangeNotify.Call(0x100, 5, uintptr(unsafe.Pointer(p)), 0)  // the drive is there
	runtime.KeepAlive(p)
}
