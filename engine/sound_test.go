package main

import (
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

func quiet() { lastSound.Lock(); lastSound.at = time.Time{}; lastSound.Unlock() }

func TestChime(t *testing.T) {
	var n atomic.Int32
	lastSound.Lock()
	old := playDone
	lastSound.Unlock()
	defer func() { lastSound.Lock(); playDone = old; lastSound.Unlock() }()
	lastSound.Lock()
	playDone = func(string) error {
		n.Add(1)
		return nil
	}
	lastSound.Unlock()
	e, _, _ := mk(t)
	get := func(name string) *Torrent {
		data := rnd(300000)
		src, _ := parseTorrent(build(name, 32768, "", false, tf{"", data}))
		src.Peers = []string{netip.MustParseAddrPort(fakeSeed(t, src.Hash, data, 32768, false).String()).String()}
		x, err := e.add(src)
		must(t, x, err)
		until(t, name, 20, status(x, "seeding"))
		return x
	}
	quiet()
	x := get("a.bin")
	until(t, "sound", 3, func() bool { return n.Load() == 1 })
	x.mu.Lock()
	x.checking = true
	x.mu.Unlock()
	quiet()
	x.check(false) // files that were already complete don't count as finishing
	e.mu.Lock()
	e.set.Mute = true
	e.mu.Unlock()
	get("b.bin")
	time.Sleep(200 * time.Millisecond)
	if n.Load() != 1 {
		t.Fatal("played", n.Load(), "times")
	}
}

func TestWindowsNames(t *testing.T) {
	old := isWindows
	defer func() { isWindows = old }()
	isWindows = true
	for in, want := range map[string]string{`..\\..\\evil`: `..__..__evil`, `C:\x`: `C__x`, "nul": "_nul", "Con.txt": "_Con.txt", "COM1": "_COM1", "com¹.a": "_com¹.a",
		"name. ": "name_", "a?b*c": "a_b_c", "Console": "Console", "...": "_", "ok.mkv": "ok.mkv"} {
		if got := clean(in, false); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
