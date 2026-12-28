package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var onNote atomic.Pointer[func(string, string)]

func init() {
	notify = func(a, b string) {
		if f := onNote.Load(); f != nil {
			(*f)(a, b)
		}
	}
}

func TestDetailsGoalAndNotice(t *testing.T) {
	var mu sync.Mutex
	var told []string
	f := func(a, b string) { mu.Lock(); told = append(told, a+": "+b); mu.Unlock() }
	onNote.Store(&f)
	defer onNote.Store(nil)
	heard := func() string { mu.Lock(); defer mu.Unlock(); return strings.Join(told, "; ") }
	tr, _ := tracker(t)
	a, ad, da := mk(t)
	b, _, _ := mk(t)
	one, two := rnd(300000), rnd(500001)
	os.MkdirAll(filepath.Join(da, "Set/in"), 0o755)
	os.WriteFile(filepath.Join(da, "Set/one.txt"), one, 0o644)
	os.WriteFile(filepath.Join(da, "Set/in/two.txt"), two, 0o644)
	tor := build("Set", 65536, tr, false, tf{"one.txt", one}, tf{"in|two.txt", two}, tf{"empty", nil})
	x, err := a.addFile(tor)
	must(t, x, err)
	until(t, "seed", 10, status(x, "seeding"))
	if heard() != "" {
		t.Fatal("told about files that were already here:", heard())
	}
	b.downLim.set(300000)
	y, err := b.addFile(tor)
	must(t, y, err)
	until(t, "part way", 20, func() bool { p := y.view().Progress; return p > 0.2 && p < 1 })
	d := y.details()
	sum := 0.0
	for _, f := range d.Files {
		sum += f.Progress * float64(f.Size)
	}
	y.mu.Lock()
	done := float64(y.done)
	y.mu.Unlock()
	if d.FileCount != 3 || d.Files[1].Name != "in/two.txt" || d.Files[2].Progress != 0 || sum > done+1 || sum < done-3*65536 {
		t.Fatalf("%+v %v %v", d, sum, done)
	}
	until(t, "download", 30, status(y, "seeding"))
	until(t, "a notification", 3, func() bool { return heard() == "Download finished: Set" })
	d = y.details()
	if d.Files[0].Progress != 1 || d.Files[2].Progress != 1 || len(d.Speed) == 0 || d.Finished == 0 || len(d.Trackers) != 1 || d.Trackers[0].Status != "ok" || strings.Contains(d.Trackers[0].Name, "announce") {
		t.Fatalf("%+v", d)
	}
	// x has now shared about 1x its size.
	x.checkGoal(0)
	x.checkGoal(5)
	if s := x.view(); s.Status != "seeding" || s.Ratio < 0.9 {
		t.Fatalf("stopped early: %+v", s)
	}
	x.checkGoal(0.9)
	if s := x.view(); s.Status != "done" || !s.GoalMet {
		t.Fatalf("goal ignored: %+v", s)
	}
	a.save()
	kill(a)
	a2, _ := newEngine(ad, da, nil)
	defer kill(a2)
	x = a2.list()[0]
	if s := x.view(); s.Status != "done" || !s.GoalMet {
		t.Fatalf("forgotten after a restart: %+v", s)
	}
	x.mu.Lock() // what Resume does
	x.keep = x.keep || x.goalMet
	x.mu.Unlock()
	x.request()
	until(t, "shares again", 5, status(x, "seeding"))
	time.Sleep(50 * time.Millisecond)
	if x.checkGoal(0.1); x.view().Status != "seeding" {
		t.Fatal("stopped although asked to carry on")
	}
	b.set.NoNotes = true
	b.finished("quiet")
	if heard() != "Download finished: Set" {
		t.Fatal(heard())
	}
}

func TestReleaseVersion(t *testing.T) {
	for _, c := range [][3]string{{"v1.9", "", "1.9"}, {"1.10.2", "x", "1.10.2"}, {"TawrentzUpdates", "Tawrentz 1.9", "1.9"}, {"Tawrentz-2.0.1", "", "2.0.1"}, {"v2", "Tawrentz 1.0", "2"}, {"new", "Big update", ""}} {
		v, err := releaseVersion(c[0], c[1])
		if v != c[2] || (err != nil) != (c[2] == "") {
			t.Error(c, v, err)
		}
	}
	for in, want := range map[string]string{`Get "https://t.example/abc123secret/announce": dial tcp: lookup t.example: no such host`: "Address not found", `Get "https://t.example/secret": EOF`: "Can’t connect", "unregistered torrent": "unregistered torrent"} {
		if got := cleanError(in); got != want {
			t.Error(fmt.Sprintf("%q", got), want)
		}
	}
}
