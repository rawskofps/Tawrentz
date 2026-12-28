//go:build !windows

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

var osName = "mac"

func prepare(*os.File) {}

var reveal = func(p string, sel bool) error {
	if sel {
		return exec.Command("/usr/bin/open", "-R", p).Run()
	}
	return exec.Command("/usr/bin/open", "--", p).Run()
}

var openWeb = func(u string) error { return exec.Command("/usr/bin/open", u).Run() }

func openVLC(u string) error { return exec.Command("/usr/bin/open", "-b", "org.videolan.vlc", u).Run() }

func gateway() netip.Addr {
	out, _ := exec.Command("/sbin/route", "-n", "get", "default").Output()
	for _, l := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(k) == "gateway" {
			a, _ := netip.ParseAddr(strings.TrimSpace(v))
			return a
		}
	}
	return netip.Addr{}
}

var awake *exec.Cmd

// keepAwake uses macOS's own caffeinate: -s only applies on mains power, and -w
// makes it stop by itself if Tawrentz goes away.
var keepAwake = func(on bool) {
	if on && awake == nil {
		c := exec.Command("/usr/bin/caffeinate", "-s", "-w", strconv.Itoa(os.Getpid()))
		if c.Start() == nil {
			awake = c
		}
	} else if !on && awake != nil {
		awake.Process.Kill()
		awake.Wait()
		awake = nil
	}
}

var playDone = func(file string) error {
	if file != "" {
		return exec.Command("/usr/bin/afplay", file).Run()
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return exec.Command("/usr/bin/afplay", filepath.Join(filepath.Dir(exe), "Finished.wav")).Run()
}

func main() {
	home, _ := os.UserHomeDir()
	data := os.Getenv("TAWRENTZ_DATA")
	if data == "" {
		data = filepath.Join(home, "Library", "Application Support", "Tawrentz")
	}
	dir := os.Getenv("TAWRENTZ_DIR")
	if dir == "" {
		dir = filepath.Join(home, "Downloads")
	}
	testMode()
	e, url, err := launch(data, dir)
	if err != nil {
		fmt.Println("ERROR", err)
		os.Exit(1)
	}
	fmt.Println("READY", url)
	notify = func(title, body string) { // the app shows it; one line each
		b, _ := json.Marshal([]string{title, body})
		fmt.Println("NOTIFY", string(b))
	}
	go e.watchBar(func(on bool, text string, paused bool) { // the Mac's menu bar icon
		l := []string{"off", text, "running"}
		if on {
			l[0] = "on"
		}
		if paused {
			l[2] = "paused"
		}
		b, _ := json.Marshal(l)
		fmt.Println("BAR", string(b))
	})

	// The app holds our stdin open; when it goes away, so do we.
	quit := make(chan os.Signal, 2)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		io.Copy(io.Discard, os.Stdin)
		quit <- syscall.SIGTERM
	}()
	<-quit
	e.shutdown()
}
