package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestChooseFiles(t *testing.T) {
	a, _, da := mk(t)
	b, bd, db := mk(t)
	f := []tf{{"a.bin", rnd(700000)}, {"b.bin", rnd(900001)}, {"deep|c.bin", rnd(400000)}, {"d.bin", rnd(1500000)}, {"empty", nil}}
	os.MkdirAll(filepath.Join(da, "Pack/deep"), 0o755)
	for _, x := range f {
		os.WriteFile(filepath.Join(da, "Pack", filepath.FromSlash(map[bool]string{true: "deep/c.bin", false: x.path}[x.path == "deep|c.bin"])), x.data, 0o644)
	}
	tor := build("Pack", 262144, "", false, f...)
	x, err := a.addFile(tor)
	must(t, x, err)
	until(t, "seed", 10, status(x, "seeding"))
	b.set.Choose = true
	src, _ := parseTorrent(tor)
	src.Peers = []string{fmt.Sprintf("127.0.0.1:%d", a.port)}
	src.Info, src.RawInfo = nil, nil // as if from a magnet link
	y, err := b.add(src)
	must(t, y, err)
	until(t, "asks which files", 10, status(y, "choose"))
	time.Sleep(700 * time.Millisecond)
	if y.view().Done != 0 {
		t.Fatal("didn't wait for an answer")
	}
	if y.choose([]int{0, 1, 2, 3, 4}) == nil {
		t.Fatal("allowed nothing at all")
	}
	if err := y.choose([]int{0, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	until(t, "one file", 20, status(y, "seeding"))
	same(t, filepath.Join(db, "Pack/b.bin"), f[1].data)
	if l, _ := os.ReadDir(filepath.Join(db, "Pack")); len(l) != 1 {
		t.Fatal("skipped files turned up:", l)
	}
	if v := y.view(); v.Size != 900001 || v.Progress != 1 || v.Skipped != 4 {
		t.Fatalf("%+v", v)
	}
	// The edge pieces must still check out and be shareable from the side file.
	y.mu.Lock()
	have, st := append([]bool{}, y.have...), y.st
	y.mu.Unlock()
	n := 0
	for i, h := range have {
		if h {
			n++
			p := make([]byte, y.info.Size(i))
			if err := st.read(int64(i)*262144, p); err != nil {
				t.Fatal(i, err)
			}
		}
	}
	if n == 0 || n == len(have) {
		t.Fatal(n)
	}
	y.check(false)
	if v := y.view(); !v.Complete {
		t.Fatalf("a recheck lost the edges: %+v", v)
	}
	b.save()
	kill(b)
	b2, _ := newEngine(bd, db, nil)
	defer kill(b2)
	y = b2.list()[0]
	if v := y.view(); !v.Complete || v.Skipped != 4 {
		t.Fatalf("after a restart: %+v", v)
	}
	// Changing your mind fetches the rest.
	y.mu.Lock()
	y.addPeers(compact([]byte{127, 0, 0, 1, byte(a.port >> 8), byte(a.port)}, 4), true)
	y.mu.Unlock()
	if err := y.choose([]int{0}); err != nil {
		t.Fatal(err)
	}
	if y.view().Complete {
		t.Fatal("didn't notice there's more to get")
	}
	until(t, "three more files", 30, func() bool { return y.view().Complete })
	same(t, filepath.Join(db, "Pack/deep/c.bin"), f[2].data)
	same(t, filepath.Join(db, "Pack/d.bin"), f[3].data)
	same(t, filepath.Join(db, "Pack/empty"), nil)
	if _, err := os.Stat(filepath.Join(db, "Pack/a.bin")); err == nil {
		t.Fatal("a.bin wasn't wanted")
	}
	y.choose(nil)
	until(t, "everything", 30, func() bool { return y.view().Complete })
	same(t, filepath.Join(db, "Pack/a.bin"), f[0].data)
	if s := b2.stats.copy(); s.Down < 3000000 || s.Done != 1 {
		t.Fatalf("%+v", s)
	}
	// Changing the choice over and over in mid-download must never spoil a file.
	c, _, dc := mk(t)
	c.downLim.set(3000000)
	c.applied = &[2]int64{0, 0}
	src, _ = parseTorrent(tor)
	src.Peers = []string{fmt.Sprintf("127.0.0.1:%d", a.port)}
	z, err := c.add(src)
	must(t, z, err)
	until(t, "started", 10, func() bool { return z.view().Status == "downloading" })
	for i := range 25 {
		z.choose([]int{i % 4})
		time.Sleep(30 * time.Millisecond)
	}
	z.choose(nil)
	until(t, "all of it", 40, func() bool { return z.view().Complete })
	for i, n := range []string{"a.bin", "b.bin", "deep/c.bin", "d.bin"} {
		same(t, filepath.Join(dc, "Pack", n), f[i].data)
	}
}

func TestSchedule(t *testing.T) {
	at := func(s string) time.Time { x, _ := time.ParseInLocation("2006-01-02 15:04", s, time.Local); return x }
	night, day := Sched{On: true, From: 23 * 60, To: 7 * 60}, Sched{On: true, From: 9 * 60, To: 17 * 60, Days: 1}
	fri := Sched{On: true, From: 22 * 60, To: 2 * 60, Days: 1}
	for _, c := range []struct {
		s    Sched
		at   string
		want bool
	}{{night, "2026-12-27 23:00", true}, {night, "2026-12-28 06:59", true}, {night, "2026-12-28 07:00", false}, {night, "2026-12-28 12:00", false},
		{day, "2026-12-28 09:00", true}, {day, "2026-12-28 17:00", false}, {day, "2026-12-27 10:00", false}, // a Sunday
		{fri, "2026-12-26 01:00", true} /* Friday night */, {fri, "2026-12-26 23:00", false}, {fri, "2026-12-28 01:00", false}, /* Sunday night */
		{Sched{On: true, From: 60, To: 60}, "2026-12-27 15:00", true}, {Sched{From: 0, To: 1439}, "2026-12-27 15:00", false}} {
		if c.s.active(at(c.at)) != c.want {
			t.Errorf("%+v at %s", c.s, c.at)
		}
	}
	e, _, _ := mk(t)
	e.mu.Lock()
	e.set.Down, e.set.Sched = 900, Sched{On: true, From: 0, To: 0, Down: 50}
	e.limits()
	slow := e.downLim.rate
	e.set.Sched.On = false
	e.limits()
	e.mu.Unlock()
	if slow != 50000 || e.downLim.rate != 900000 {
		t.Fatal(slow, e.downLim.rate)
	}
	e.stats.add(5, 7, 1)
	v := e.stats.view(now(), "")["bars"].([]dayView)
	if len(v) != 30 || v[29].Down != 5 || v[29].Up != 7 || v[0].Day >= v[29].Day {
		t.Fatal(v)
	}
}
