package main

import (
	"fmt"
	"os"
)

// testMode lets the Windows page be exercised on the build machine.
func testMode() {
	onlineURL = os.Getenv("TAWRENTZ_ONLINE") // never count test runs
	updateRepo = ""
	keepAwake = func(on bool) { fmt.Fprintln(os.Stderr, "awake:", on) }
	openPlayer = func(u string) error { fmt.Fprintln(os.Stderr, "player:", u); return nil }
	if u := os.Getenv("TAWRENTZ_UPDATE"); u != "" {
		updateRepo, updateAPI = "me/app", u
	}
	if u := os.Getenv("TAWRENTZ_SUPPORT"); u != "" {
		openWeb = func(u string) error { fmt.Fprintln(os.Stderr, "opened:", u); return nil }
	}
	if f := os.Getenv("TAWRENTZ_REVEAL"); f != "" {
		reveal = func(p string, sel bool) error { return os.WriteFile(f, []byte(p), 0o644) }
	}
	if v, ok := os.LookupEnv("TAWRENTZ_VPN"); ok { // a file that exists while the pretend VPN is on
		vpnState = func() (string, bool, bool) {
			if _, err := os.Stat(v); err == nil {
				return "utun4", false, false
			}
			return "", false, false
		}
	}
	if os.Getenv("TAWRENTZ_AS") != "windows" {
		return
	}
	osName = "windows"
	assets["flags.png"], _ = os.ReadFile(os.Getenv("TAWRENTZ_WIN") + "/flags.png")
	assets["flags.txt"], _ = os.ReadFile(os.Getenv("TAWRENTZ_WIN") + "/flags.txt")
	assets["icon.png"], _ = os.ReadFile(os.Getenv("TAWRENTZ_WIN") + "/icon.png")
	taken := ""
	onNative = func(c, a string) (string, error) {
		fmt.Fprintln(os.Stderr, "native:", c, a)
		if c == "magnetset" {
			taken = "yes"
		}
		if c == "magnetcheck" || c == "magnetset" {
			return taken, nil
		}
		if c == "pickfile" {
			return os.Getenv("TAWRENTZ_PICK"), nil
		}
		if c == "folder" {
			return "/tmp", nil
		}
		return "", nil
	}
	onShow = func() { fmt.Fprintln(os.Stderr, "show") }
}
