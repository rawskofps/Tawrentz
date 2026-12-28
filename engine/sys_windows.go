package main

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")
	winmm    = syscall.NewLazyDLL("winmm.dll")

	pMessageBox       = user32.NewProc("MessageBoxW")
	pFindWindow       = user32.NewProc("FindWindowW")
	pShowWindow       = user32.NewProc("ShowWindow")
	pIsIconic         = user32.NewProc("IsIconic")
	pSetForeground    = user32.NewProc("SetForegroundWindow")
	pGetForeground    = user32.NewProc("GetForegroundWindow")
	pPostMessage      = user32.NewProc("PostMessageW")
	pShellNotifyIcon  = shell32.NewProc("Shell_NotifyIconW")
	pSHFileOperation  = shell32.NewProc("SHFileOperationW")
	pSHKnownFolder    = shell32.NewProc("SHGetKnownFolderPath")
	pSHChangeNotify   = shell32.NewProc("SHChangeNotify")
	pShellExecute     = shell32.NewProc("ShellExecuteW")
	pCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	pCoUninitialize   = ole32.NewProc("CoUninitialize")
	pCoCreateInstance = ole32.NewProc("CoCreateInstance")
	pCoTaskMemFree    = ole32.NewProc("CoTaskMemFree")
	pRegCreateKeyEx   = advapi32.NewProc("RegCreateKeyExW")
	pRegSetValueEx    = advapi32.NewProc("RegSetValueExW")
	pRegDeleteTree    = advapi32.NewProc("RegDeleteTreeW")
	pRegDeleteValue   = advapi32.NewProc("RegDeleteValueW")
	pPlaySound        = winmm.NewProc("PlaySoundW")
	pGetBestRoute     = syscall.NewLazyDLL("iphlpapi.dll").NewProc("GetBestRoute")
	pPowerStatus      = kernel32.NewProc("GetSystemPowerStatus")
	pExecState        = kernel32.NewProc("SetThreadExecutionState")
	pAssocQuery       = syscall.NewLazyDLL("shlwapi.dll").NewProc("AssocQueryStringW")
)

// w converts a string for a Windows call. Text with a NUL in it becomes empty.
func w(s string) *uint16 {
	p, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		p, _ = syscall.UTF16PtrFromString("")
	}
	return p
}

func messageBox(text string, flags uintptr) uintptr {
	t, c := w(text), w("Tawrentz")
	r, _, _ := pMessageBox.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), flags|0x10000 /* foreground */)
	return r
}

// ---- files

// prepare marks a download as sparse; otherwise Windows fills it with zeros up
// to wherever the first piece happens to land.
func prepare(f *os.File) {
	if st, err := f.Stat(); err != nil || st.Size() > 0 {
		return
	}
	var n uint32
	syscall.DeviceIoControl(syscall.Handle(f.Fd()), 0x900c4, nil, 0, nil, 0, &n, nil)
}

var reveal = func(p string, sel bool) error {
	if _, err := os.Stat(p); err != nil {
		return err
	}
	line := `explorer.exe "` + p + `"`
	if sel {
		line = `explorer.exe /select,"` + p + `"`
	}
	c := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "explorer.exe"))
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
	return c.Start() // Explorer's exit code means nothing
}

type shFileOp struct {
	hwnd     uintptr
	fn       uint32
	from, to *uint16
	flags    uint16
	aborted  int32
	names    uintptr
	title    *uint16
}

func recycle(p string) error {
	from, err := syscall.UTF16FromString(p)
	if err != nil {
		return err
	}
	from = append(from, 0) // the list ends with an empty string
	// allow undo, don't confirm, no progress or error boxes, but do warn if it can't be undone
	op := &shFileOp{fn: 3, from: &from[0], flags: 0x40 | 0x10 | 0x4 | 0x400 | 0x4000}
	r, _, _ := pSHFileOperation.Call(uintptr(unsafe.Pointer(op)))
	runtime.KeepAlive(from)
	if r != 0 || op.aborted != 0 {
		return errors.New("Couldn’t move the files to the Recycle Bin.")
	}
	return nil
}

func downloadsDir() string {
	id := &syscall.GUID{Data1: 0x374DE290, Data2: 0x123F, Data3: 0x4565, Data4: [8]byte{0x91, 0x64, 0x39, 0xC4, 0x92, 0x5E, 0x46, 0x7B}}
	p := new(*uint16)
	r, _, _ := pSHKnownFolder.Call(uintptr(unsafe.Pointer(id)), 0, 0, uintptr(unsafe.Pointer(p)))
	if r == 0 && *p != nil {
		s := fromW(*p)
		pCoTaskMemFree.Call(uintptr(unsafe.Pointer(*p)))
		if s != "" {
			return s
		}
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Downloads")
}

func fromW(p *uint16) string {
	var u []uint16
	for i := 0; i < 32768; i++ {
		c := *(*uint16)(unsafe.Add(unsafe.Pointer(p), i*2))
		if c == 0 {
			break
		}
		u = append(u, c)
	}
	return syscall.UTF16ToString(u)
}

var openWeb = func(u string) error {
	verb, p := w("open"), w(u)
	if r, _, _ := pShellExecute.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(p)), 0, 0, 1); r <= 32 {
		return errors.New("no browser")
	}
	return nil
}

func openVLC(u string) error {
	for _, v := range []string{"ProgramFiles", "ProgramW6432", "ProgramFiles(x86)"} {
		if d := os.Getenv(v); d != "" {
			p := filepath.Join(d, "VideoLAN", "VLC", "vlc.exe")
			if _, err := os.Stat(p); err == nil {
				return exec.Command(p, u).Start()
			}
		}
	}
	return errors.New("VLC isn’t installed")
}

func gateway() netip.Addr {
	row := new([14]uint32) // MIB_IPFORWARDROW: destination, mask, policy, next hop, …
	if r, _, _ := pGetBestRoute.Call(0x08080808, 0, uintptr(unsafe.Pointer(row))); r != 0 {
		return netip.Addr{}
	}
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], row[3])
	return netip.AddrFrom4(b)
}

// keepAwake resets Windows' idle timer, which has to be done again regularly.
// It does nothing on battery.
var keepAwake = func(on bool) {
	st := new([12]byte) // SYSTEM_POWER_STATUS
	if r, _, _ := pPowerStatus.Call(uintptr(unsafe.Pointer(st))); on && r != 0 && st[0] == 1 {
		pExecState.Call(1) // ES_SYSTEM_REQUIRED
	}
}

var playDone = func(file string) error {
	wav := finishedWav
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil || len(b) == 0 {
			return errors.New("no sound")
		}
		wav = b
	}
	// from memory, no fallback beep
	r, _, _ := pPlaySound.Call(uintptr(unsafe.Pointer(&wav[0])), 0, 0x4|0x2)
	if r == 0 {
		return errors.New("no sound")
	}
	return nil
}

// ---- COM

type comObj struct{ vt *[32]uintptr }

//go:uintptrescapes
func (o *comObj) call(i int, args ...uintptr) uintptr {
	r, _, _ := syscall.SyscallN(o.vt[i], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	return r
}
func failed(hr uintptr) bool { return int32(hr) < 0 }

func guid(a uint32, b, c uint16, d [8]byte) *syscall.GUID {
	return &syscall.GUID{Data1: a, Data2: b, Data3: c, Data4: d}
}

// withCOM runs fn on a thread of its own with COM ready.
func withCOM(fn func() error) error {
	done := make(chan error)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		if hr, _, _ := pCoInitializeEx.Call(0, 2|4); failed(hr) {
			done <- errors.New("Windows couldn’t open that dialog.")
			return
		}
		err := fn()
		pCoUninitialize.Call()
		done <- err
	}()
	return <-done
}

func create(cls, iid *syscall.GUID) (*comObj, error) {
	o := new(*comObj)
	hr, _, _ := pCoCreateInstance.Call(uintptr(unsafe.Pointer(cls)), 0, 1, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(o)))
	if failed(hr) || *o == nil {
		return nil, errors.New("Windows couldn’t do that.")
	}
	return *o, nil
}

// pickPath asks for a folder, or for a file.
func pickPath(folder bool) (path string, err error) {
	owner, _, _ := pGetForeground.Call()
	err = withCOM(func() error {
		d, err := create(guid(0xDC1C5A9C, 0xE88A, 0x4DDE, [8]byte{0xA5, 0xA1, 0x60, 0xF8, 0x2A, 0x20, 0xAE, 0xF7}),
			guid(0xD57C7288, 0xD4AD, 0x4768, [8]byte{0xBE, 0x02, 0x9D, 0x96, 0x95, 0x32, 0xD9, 0x60}))
		if err != nil {
			return err
		}
		defer d.call(2)
		opts := new(uint32)
		d.call(10, uintptr(unsafe.Pointer(opts)))
		want := *opts | 0x40 | 0x1000 // real ones only
		if folder {
			want |= 0x20
		}
		d.call(9, uintptr(want))
		if failed(d.call(3, owner)) {
			return nil // cancelled
		}
		item := new(*comObj)
		if failed(d.call(20, uintptr(unsafe.Pointer(item)))) || *item == nil {
			return nil
		}
		defer (*item).call(2)
		name := new(*uint16)
		if !failed((*item).call(5, 0x80058000, uintptr(unsafe.Pointer(name)))) && *name != nil {
			path = fromW(*name)
			pCoTaskMemFree.Call(uintptr(unsafe.Pointer(*name)))
		}
		return nil
	})
	return
}

func makeShortcut(link, target string) error {
	return withCOM(func() error {
		l, err := create(guid(0x00021401, 0, 0, [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}), guid(0x000214F9, 0, 0, [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}))
		if err != nil {
			return err
		}
		defer l.call(2)
		tp, dp, desc := w(target), w(filepath.Dir(target)), w("Download and share torrents")
		l.call(20, uintptr(unsafe.Pointer(tp)))
		l.call(9, uintptr(unsafe.Pointer(dp)))
		l.call(7, uintptr(unsafe.Pointer(desc)))
		l.call(17, uintptr(unsafe.Pointer(tp)), 0)
		iid := guid(0x0000010B, 0, 0, [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46})
		f := new(*comObj)
		if failed(l.call(0, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(f)))) || *f == nil {
			return errors.New("couldn’t create the shortcut")
		}
		defer (*f).call(2)
		lp := w(link)
		if failed((*f).call(6, uintptr(unsafe.Pointer(lp)), 1)) {
			return errors.New("couldn’t save the shortcut")
		}
		return nil
	})
}

// ---- registry, all under HKEY_CURRENT_USER

const hkcu = 0x80000001

func regSet(path, name string, v any) error {
	h := new(uintptr)
	pp := w(path)
	if r, _, _ := pRegCreateKeyEx.Call(hkcu, uintptr(unsafe.Pointer(pp)), 0, 0, 0, 0x20006 /* write */, 0, uintptr(unsafe.Pointer(h)), 0); r != 0 {
		return syscall.Errno(r)
	}
	defer syscall.RegCloseKey(syscall.Handle(*h))
	np := w(name)
	var r uintptr
	switch x := v.(type) {
	case string:
		b, err := syscall.UTF16FromString(x)
		if err != nil {
			return err
		}
		r, _, _ = pRegSetValueEx.Call(*h, uintptr(unsafe.Pointer(np)), 0, 1, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)*2))
	case uint32:
		n := new(uint32)
		*n = x
		r, _, _ = pRegSetValueEx.Call(*h, uintptr(unsafe.Pointer(np)), 0, 4, uintptr(unsafe.Pointer(n)), 4)
	}
	if r != 0 {
		return syscall.Errno(r)
	}
	return nil
}

func regGet(path string) string {
	h := new(syscall.Handle)
	if syscall.RegOpenKeyEx(hkcu, w(path), 0, 0x20019, h) != nil {
		return ""
	}
	defer syscall.RegCloseKey(*h)
	buf := make([]uint16, 2048)
	n, typ := uint32(len(buf)*2-2), uint32(0)
	if syscall.RegQueryValueEx(*h, w(""), nil, &typ, (*byte)(unsafe.Pointer(&buf[0])), &n) != nil || typ != 1 {
		return ""
	}
	return syscall.UTF16ToString(buf)
}

// magnetApp is the program Windows opens magnet links with.
func magnetApp() string {
	buf := make([]uint16, 2048)
	n := new(uint32)
	*n = uint32(len(buf))
	s, v := w("magnet"), w("open")
	if hr, _, _ := pAssocQuery.Call(0, 2, uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(v)), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(n))); hr != 0 {
		return ""
	}
	return syscall.UTF16ToString(buf)
}

func regDelete(path string) {
	p := w(path)
	pRegDeleteTree.Call(hkcu, uintptr(unsafe.Pointer(p)))
}

func regDeleteValue(path, name string) {
	h := new(syscall.Handle)
	if syscall.RegOpenKeyEx(hkcu, w(path), 0, 0x20006, h) == nil {
		n := w(name)
		pRegDeleteValue.Call(uintptr(*h), uintptr(unsafe.Pointer(n)))
		syscall.RegCloseKey(*h)
	}
}
