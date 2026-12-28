package main

import (
	"runtime"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

var (
	pRegisterClass   = user32.NewProc("RegisterClassExW")
	pCreateWindow    = user32.NewProc("CreateWindowExW")
	pDefWindowProc   = user32.NewProc("DefWindowProcW")
	pGetMessage      = user32.NewProc("GetMessageW")
	pTranslate       = user32.NewProc("TranslateMessage")
	pDispatch        = user32.NewProc("DispatchMessageW")
	pPostQuit        = user32.NewProc("PostQuitMessage")
	pRegisterMessage = user32.NewProc("RegisterWindowMessageW")
	pCreatePopup     = user32.NewProc("CreatePopupMenu")
	pAppendMenu      = user32.NewProc("AppendMenuW")
	pTrackPopup      = user32.NewProc("TrackPopupMenu")
	pDestroyMenu     = user32.NewProc("DestroyMenu")
	pGetCursorPos    = user32.NewProc("GetCursorPos")
	pLoadImage       = user32.NewProc("LoadImageW")
	pLoadIcon        = user32.NewProc("LoadIconW")
	pGetModule       = kernel32.NewProc("GetModuleHandleW")
)

type wndClass struct {
	size, style                        uint32
	proc                               uintptr
	clsExtra, wndExtra                 int32
	instance, icon, cursor, background uintptr
	menu, name                         *uint16
	iconSm                             uintptr
}

type notifyIcon struct {
	size             uint32
	hwnd             uintptr
	id, flags, msg   uint32
	icon             uintptr
	tip              [128]uint16
	state, stateMask uint32
	info             [256]uint16
	version          uint32
	infoTitle        [64]uint16
	infoFlags        uint32
	guid             syscall.GUID
	balloon          uintptr
}

type point struct{ x, y int32 }
type winMsg struct {
	hwnd    uintptr
	message uint32
	wparam  uintptr
	lparam  uintptr
	time    uint32
	pt      point
	private uint32
}

// These must match the Windows headers on 64-bit; a mismatch won't compile.
var (
	_ [80]byte  = [unsafe.Sizeof(wndClass{})]byte{}
	_ [976]byte = [unsafe.Sizeof(notifyIcon{})]byte{}
	_ [48]byte  = [unsafe.Sizeof(winMsg{})]byte{}
	_ [56]byte  = [unsafe.Sizeof(shFileOp{})]byte{}
)

const (
	trayMsg = 0x8001
	quitMsg = 0x8002
	tipMsg  = 0x8003
	noteMsg = 0x8004
)

var tray struct {
	hwnd    uintptr
	nid     *notifyIcon
	taskbar uint32
	onOpen  func()
	onEnd   func()
	onPause func(bool)
	paused  func() bool
}

func trayProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	switch uint32(msg) {
	case trayMsg:
		switch uint32(lparam) & 0xffff {
		case 0x202, 0x405: // left click, click on the message
			go tray.onOpen()
		case 0x205:
			trayMenu(hwnd)
		}
		return 0
	case quitMsg:
		pShellNotifyIcon.Call(2, uintptr(unsafe.Pointer(tray.nid)))
		pPostQuit.Call(0)
		return 0
	case tipMsg:
		n := *tray.nid
		n.flags = 0x10
		copy(n.infoTitle[:63], syscall.StringToUTF16("Tawrentz is still running"))
		copy(n.info[:255], syscall.StringToUTF16("Your torrents are carrying on. Click the icon here to open it again, or right-click it to quit."))
		p := &n
		pShellNotifyIcon.Call(1, uintptr(unsafe.Pointer(p)))
		return 0
	case noteMsg:
		select {
		case s := <-notes:
			n := *tray.nid
			n.flags = 0x10
			n.infoFlags = 0x10 // no sound: we have our own
			copy(n.infoTitle[:63], wide(s[0], 63))
			copy(n.info[:255], wide(s[1], 255))
			p := &n
			pShellNotifyIcon.Call(1, uintptr(unsafe.Pointer(p)))
		default:
		}
		return 0
	case 0x11: // Windows asks if it may shut down
		return 1
	case 0x16:
		if wparam != 0 {
			tray.onEnd()
		}
		return 0
	case tray.taskbar: // Explorer restarted
		pShellNotifyIcon.Call(0, uintptr(unsafe.Pointer(tray.nid)))
		return 0
	}
	r, _, _ := pDefWindowProc.Call(hwnd, msg, wparam, lparam)
	return r
}

var notes = make(chan [2]string, 20)

func trayNote(title, body string) {
	select {
	case notes <- [2]string{title, body}:
		pPostMessage.Call(tray.hwnd, noteMsg, 0, 0)
	default:
	}
}

// trayTip sets what shows when you point at the icon.
func trayTip(s string) {
	n := *tray.nid
	n.flags = 4
	n.tip = [128]uint16{}
	copy(n.tip[:127], wide(s, 127))
	p := &n
	pShellNotifyIcon.Call(1, uintptr(unsafe.Pointer(p)))
}

// wide converts text for Windows, shortened to fit without splitting a character.
func wide(s string, most int) []uint16 {
	u := utf16.Encode([]rune(strings.ReplaceAll(s, "\x00", "")))
	if len(u) > most {
		u = u[:most]
		if utf16.IsSurrogate(rune(u[most-1])) && u[most-1] < 0xdc00 {
			u = u[:most-1]
		}
	}
	return u
}

func trayMenu(hwnd uintptr) {
	m, _, _ := pCreatePopup.Call()
	if m == 0 {
		return
	}
	open, quit := w("Open Tawrentz"), w("Quit Tawrentz")
	pAppendMenu.Call(m, 0, 1, uintptr(unsafe.Pointer(open)))
	pause, held := w("Pause All"), tray.paused()
	if held {
		pause = w("Resume All")
	}
	pAppendMenu.Call(m, 0, 3, uintptr(unsafe.Pointer(pause)))
	pAppendMenu.Call(m, 0x800, 0, 0)
	pAppendMenu.Call(m, 0, 2, uintptr(unsafe.Pointer(quit)))
	pt := new(point)
	pGetCursorPos.Call(uintptr(unsafe.Pointer(pt)))
	pSetForeground.Call(hwnd) // so the menu closes when you click elsewhere
	r, _, _ := pTrackPopup.Call(m, 0x100|0x2, uintptr(pt.x), uintptr(pt.y), 0, hwnd, 0)
	pDestroyMenu.Call(m)
	switch r {
	case 1:
		go tray.onOpen()
	case 3:
		go tray.onPause(!held)
	case 2:
		pPostMessage.Call(hwnd, quitMsg, 0, 0)
	}
}

// runTray shows the icon and handles its messages until the app quits.
func runTray(ready func()) {
	runtime.LockOSThread()
	inst, _, _ := pGetModule.Call(0)
	icon, _, _ := pLoadImage.Call(inst, 1, 1, 0, 0, 0x40) // our icon at the default size
	if icon == 0 {
		icon, _, _ = pLoadIcon.Call(0, 32512)
	}
	tb := w("TaskbarCreated")
	r, _, _ := pRegisterMessage.Call(uintptr(unsafe.Pointer(tb)))
	tray.taskbar = uint32(r)
	if tray.taskbar == 0 {
		tray.taskbar = 0xffffffff
	}
	name := w("TawrentzTray")
	wc := &wndClass{proc: syscall.NewCallback(trayProc), instance: inst, icon: icon, name: name}
	wc.size = uint32(unsafe.Sizeof(*wc))
	pRegisterClass.Call(uintptr(unsafe.Pointer(wc)))
	tray.nid = &notifyIcon{id: 1, flags: 1 | 2 | 4, msg: trayMsg, icon: icon}
	tray.nid.size = uint32(unsafe.Sizeof(*tray.nid))
	copy(tray.nid.tip[:127], syscall.StringToUTF16("Tawrentz"))
	// a normal but never shown window: unlike a message-only one, it hears about shutdown
	h, _, _ := pCreateWindow.Call(0, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(name)), 0, 0, 0, 0, 0, 0, 0, inst, 0)
	tray.hwnd, tray.nid.hwnd = h, h
	pShellNotifyIcon.Call(0, uintptr(unsafe.Pointer(tray.nid)))
	ready()
	m := new(winMsg)
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(m)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		pTranslate.Call(uintptr(unsafe.Pointer(m)))
		pDispatch.Call(uintptr(unsafe.Pointer(m)))
	}
}
