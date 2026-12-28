package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

//go:embed win/flags.png
var flagsPNG []byte

//go:embed win/flags.txt
var flagsTXT []byte

//go:embed win/icon.png
var iconPNG []byte

//go:embed win/finished.wav
var finishedWav []byte

var osName = "windows"

func appDir() string  { return filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Tawrentz") }
func appExe() string  { return filepath.Join(appDir(), "Tawrentz.exe") }
func dataDir() string { return filepath.Join(os.Getenv("LOCALAPPDATA"), "Tawrentz") }
func startLink() string {
	return filepath.Join(os.Getenv("APPDATA"), `Microsoft\Windows\Start Menu\Programs\Tawrentz.lnk`)
}
func addressFile() string { return filepath.Join(dataDir(), "running.txt") }

// tellRunning passes a request to a copy of Tawrentz that is already open.
func tellRunning(path string, body any) bool {
	b, err := os.ReadFile(addressFile())
	if err != nil {
		return false
	}
	base, token, ok := strings.Cut(string(b), "/#")
	if !ok || !strings.HasPrefix(base, "http://127.0.0.1:") {
		return false
	}
	j, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", base+path, bytes.NewReader(j))
	if err != nil {
		return false
	}
	req.Header.Set("X-Token", token)
	r, err := (&http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}).Do(req)
	if err != nil {
		return false
	}
	r.Body.Close()
	return r.StatusCode == 200
}

func main() {
	args := os.Args[1:]
	if os.Getenv("LOCALAPPDATA") == "" {
		messageBox("Windows didn’t say where your app data is kept, so Tawrentz can’t start.", 0x10)
		return
	}
	if len(args) == 1 && args[0] == "--uninstall" {
		uninstall()
		return
	}
	exe, _ := os.Executable()
	if len(args) == 0 && !strings.EqualFold(exe, appExe()) {
		switch messageBox("Install Tawrentz "+appVersion+"?\n\nYes – install it for your account and add it to the Start menu.\nNo – run it this once without installing.", 0x3|0x20) {
		case 6:
			if err := install(exe); err != nil {
				messageBox("Tawrentz couldn’t be installed.\n\n"+err.Error(), 0x10)
				return
			}
			if err := exec.Command(appExe()).Start(); err != nil {
				messageBox("Tawrentz is installed. Open it from the Start menu.", 0x40)
			}
			return
		case 7:
		default:
			return
		}
	}
	if tellRunning("/api/open", map[string]any{"Items": args}) {
		return
	}
	run(args)
}

func run(args []string) {
	assets["flags.png"], assets["flags.txt"], assets["icon.png"] = flagsPNG, flagsTXT, iconPNG
	e, url, err := launch(dataDir(), downloadsDir())
	if err != nil {
		messageBox("Tawrentz couldn’t start.\n\n"+err.Error(), 0x10)
		return
	}
	writeFile(addressFile(), []byte(url))
	win := &window{url: url}
	win.closed = func() {
		if e.working() {
			pPostMessage.Call(tray.hwnd, tipMsg, 0, 0)
		}
	}
	onShow = win.show
	notify = trayNote
	tray.onOpen = win.show
	tray.onEnd = e.save
	tray.onPause = e.pauseAll
	tray.paused = func() bool { return e.holding() == "user" }
	onNative = func(cmd, arg string) (string, error) {
		switch cmd {
		case "folder":
			return pickPath(true)
		case "pickfile":
			return pickPath(false)
		case "notifyask": // nothing to ask for on Windows
			return "", nil
		case "magnetcheck":
			if strings.EqualFold(magnetApp(), appExe()) {
				return "yes", nil
			}
			return "", nil
		case "magnetset":
			return takeMagnets()
		case "trash":
			return "", recycle(arg)
		case "quit":
			time.AfterFunc(200*time.Millisecond, func() { pPostMessage.Call(tray.hwnd, quitMsg, 0, 0) })
			return "", nil
		}
		return "", errors.New("Unknown request.")
	}
	e.open(args)
	runTray(func() {
		go win.show()
		go e.watchBar(func(_ bool, text string, paused bool) {
			s := "Tawrentz"
			if paused {
				s += "\nEverything is paused"
			} else if text != "" {
				s += "\n" + text
			}
			trayTip(s)
		})
	})
	os.Remove(addressFile())
	win.close()
	e.shutdown()
}

// ---- the window: Edge (part of Windows) in app mode, with a profile of its own

type window struct {
	mu     sync.Mutex
	url    string
	last   time.Time
	told   bool
	closed func()
}

func browser() string {
	for _, r := range []string{`Microsoft\Edge\Application\msedge.exe`, `Google\Chrome\Application\chrome.exe`} {
		for _, v := range []string{"ProgramFiles(x86)", "ProgramFiles", "ProgramW6432", "LOCALAPPDATA"} {
			if d := os.Getenv(v); d != "" {
				if st, err := os.Stat(filepath.Join(d, r)); err == nil && st.Mode().IsRegular() {
					return filepath.Join(d, r)
				}
			}
		}
	}
	return ""
}

func findWindow() uintptr {
	c, t := w("Chrome_WidgetWin_1"), w("Tawrentz")
	h, _, _ := pFindWindow.Call(uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(t)))
	return h
}

func (n *window) show() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if h := findWindow(); h != 0 {
		if r, _, _ := pIsIconic.Call(h); r != 0 {
			pShowWindow.Call(h, 9)
		}
		pSetForeground.Call(h)
		return
	}
	if time.Since(n.last) < 3*time.Second { // still opening
		return
	}
	n.last = time.Now()
	if b := browser(); b != "" {
		c := exec.Command(b, "--app="+n.url, "--user-data-dir="+filepath.Join(dataDir(), "Window"), "--window-size=900,600",
			"--no-first-run", "--no-default-browser-check", "--disable-sync", "--disable-extensions", "--disable-background-mode")
		if c.Start() == nil {
			go func() {
				c.Wait()
				n.mu.Lock()
				first := !n.told && time.Since(n.last) > 3*time.Second
				n.told = n.told || first
				n.mu.Unlock()
				if first && findWindow() == 0 {
					n.closed()
				}
			}()
			return
		}
	}
	verb, u := w("open"), w(n.url)
	if r, _, _ := pShellExecute.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(u)), 0, 0, 1); r <= 32 {
		messageBox("Tawrentz needs Microsoft Edge or another web browser to show its window.", 0x10)
	}
}

func (n *window) close() {
	if h := findWindow(); h != 0 {
		pPostMessage.Call(h, 0x10, 0, 0)
	}
}

// ---- install and uninstall, for the current user only

const (
	uninstallKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\Tawrentz`
	classes      = `Software\Classes\`
)

func stopRunning() {
	if !tellRunning("/api/native", map[string]string{"Cmd": "quit"}) {
		return
	}
	for i := 0; i < 50; i++ {
		if _, err := os.Stat(addressFile()); err != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func install(from string) error {
	stopRunning()
	b, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(appDir(), 0o755); err != nil {
		return err
	}
	for i := 0; ; i++ { // the old version may take a moment to let go of its file
		if err = writeFile(appExe(), b); err == nil {
			break
		}
		if i > 40 {
			return errors.New("The old version is still running. Quit it and try again.")
		}
		time.Sleep(250 * time.Millisecond)
	}
	if err := makeShortcut(startLink(), appExe()); err != nil {
		return err
	}
	q := `"` + appExe() + `"`
	for _, v := range []struct {
		key, name string
		val       any
	}{
		{uninstallKey, "DisplayName", "Tawrentz"},
		{uninstallKey, "DisplayVersion", appVersion},
		{uninstallKey, "DisplayIcon", appExe()},
		{uninstallKey, "Publisher", "Tawrentz"},
		{uninstallKey, "InstallLocation", appDir()},
		{uninstallKey, "UninstallString", q + " --uninstall"},
		{uninstallKey, "EstimatedSize", uint32(len(b) / 1024)},
		{uninstallKey, "NoModify", uint32(1)},
		{uninstallKey, "NoRepair", uint32(1)},
		// Offer Tawrentz for magnet links and torrent files without taking them from another app.
		{classes + `Tawrentz.Magnet`, "", "Magnet link"},
		{classes + `Tawrentz.Magnet`, "URL Protocol", ""},
		{classes + `Tawrentz.Magnet\DefaultIcon`, "", q + ",0"},
		{classes + `Tawrentz.Magnet\shell\open\command`, "", q + ` "%1"`},
		{classes + `Tawrentz.Torrent`, "", "Torrent file"},
		{classes + `Tawrentz.Torrent\DefaultIcon`, "", q + ",0"},
		{classes + `Tawrentz.Torrent\shell\open\command`, "", q + ` "%1"`},
		{classes + `.torrent\OpenWithProgids`, "Tawrentz.Torrent", ""},
		{`Software\Tawrentz\Capabilities`, "ApplicationName", "Tawrentz"},
		{`Software\Tawrentz\Capabilities`, "ApplicationDescription", "Download and share torrents"},
		{`Software\Tawrentz\Capabilities\URLAssociations`, "magnet", "Tawrentz.Magnet"},
		{`Software\Tawrentz\Capabilities\FileAssociations`, ".torrent", "Tawrentz.Torrent"},
		{`Software\RegisteredApplications`, "Tawrentz", `Software\Tawrentz\Capabilities`},
	} {
		if err := regSet(v.key, v.name, v.val); err != nil {
			return err
		}
	}
	pSHChangeNotify.Call(0x08000000, 0, 0, 0)
	return nil
}

// takeMagnets makes Tawrentz open magnet links. If the person has already picked
// another app, only Windows' own settings page can change that, so open it.
func takeMagnets() (string, error) {
	if _, err := os.Stat(appExe()); err != nil {
		return "", errors.New("Install Tawrentz first, then try again.")
	}
	q := `"` + appExe() + `"`
	for _, v := range [][3]string{{"magnet", "", "URL:Magnet link"}, {"magnet", "URL Protocol", ""},
		{`magnet\DefaultIcon`, "", q + ",0"}, {`magnet\shell\open\command`, "", q + ` "%1"`}} {
		if err := regSet(classes+v[0], v[1], v[2]); err != nil {
			return "", err
		}
	}
	pSHChangeNotify.Call(0x08000000, 0, 0, 0)
	if strings.EqualFold(magnetApp(), appExe()) {
		return "yes", nil
	}
	if err := openWeb("ms-settings:defaultapps?registeredAppUser=Tawrentz"); err != nil {
		return "", errors.New("In Windows Settings, go to Apps, Default apps, and choose Tawrentz for magnet.")
	}
	return "", nil
}

func uninstall() {
	if messageBox("Remove Tawrentz from this PC?\n\nYour downloaded files will stay where they are.", 0x4|0x20) != 6 {
		return
	}
	stopRunning()
	os.Remove(startLink())
	regDelete(uninstallKey)
	if strings.Contains(strings.ToLower(regGet(classes+`magnet\shell\open\command`)), strings.ToLower(appExe())) {
		regDelete(classes + `magnet`)
	}
	regDelete(classes + `Tawrentz.Magnet`)
	regDelete(classes + `Tawrentz.Torrent`)
	regDelete(`Software\Tawrentz`)
	regDeleteValue(classes+`.torrent\OpenWithProgids`, "Tawrentz.Torrent")
	regDeleteValue(`Software\RegisteredApplications`, "Tawrentz")
	pSHChangeNotify.Call(0x08000000, 0, 0, 0)
	messageBox("Tawrentz has been removed.", 0x40)
	// A program can't delete itself while it runs, so leave that to a short command.
	c := exec.Command(filepath.Join(os.Getenv("SystemRoot"), `System32\cmd.exe`))
	c.Dir = os.TempDir()
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CmdLine: `cmd.exe /d /c "ping -n 5 127.0.0.1 >nul & del "` + appExe() + `" & rmdir "` + appDir() + `""`}
	c.Start()
}
