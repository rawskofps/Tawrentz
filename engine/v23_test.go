package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var testFree atomic.Int64 // 0 means plenty

func init() {
	diskFree = func(string) (int64, bool) {
		if n := testFree.Load(); n > 0 {
			return n, true
		}
		return 1 << 50, true
	}
}

func TestQueueOrder(t *testing.T) {
	e, ed, dir := mk(t)
	e.mu.Lock()
	e.set.Queue = 2
	e.mu.Unlock()
	var l []*Torrent
	for i := range 5 {
		x, err := e.addFile(build(fmt.Sprintf("f%d.bin", i), 65536, "", false, tf{"", rnd(200000)}))
		must(t, x, err)
		l = append(l, x)
		time.Sleep(3 * time.Millisecond)
	}
	is := func(want string) func() bool {
		return func() bool {
			got := ""
			for i, x := range l {
				if x.view().Status == "downloading" {
					got += fmt.Sprint(i)
				}
			}
			return got == want
		}
	}
	until(t, "the first two go first", 10, is("01"))
	h := func(ix ...int) (o []string) {
		for _, i := range ix {
			o = append(o, l[i].hex())
		}
		return
	}
	e.reorder(h(4, 0, 1, 2, 3))
	until(t, "the one moved up takes a turn", 10, is("04"))
	e.reorder(h(3, 2)) // only part of the list: they swap places
	until(t, "no change to who's running", 5, is("04"))
	l[0].stop()
	until(t, "next in line", 10, is("14"))
	l[1].stop()
	until(t, "then the one that was swapped forward", 10, is("34"))
	e.save()
	kill(e)
	b, _ := newEngine(ed, dir, nil)
	defer kill(b)
	at := map[string]int64{}
	for _, x := range b.list() {
		at[x.hex()] = x.order.Load()
	}
	if !(at[l[4].hex()] < at[l[0].hex()] && at[l[0].hex()] < at[l[1].hex()] && at[l[3].hex()] < at[l[2].hex()]) {
		t.Fatal("order not remembered", at)
	}
	x, _ := b.addText("magnet:?xt=urn:btih:" + strings.Repeat("ab", 20))
	for _, y := range b.list() {
		if y != x && y.order.Load() >= x.order.Load() {
			t.Fatal("a new one should go last")
		}
	}
}

func TestDiskSpace(t *testing.T) {
	defer testFree.Store(0)
	testFree.Store(100000)
	e, _, _ := mk(t)
	x, err := e.addFile(build("big.bin", 65536, "", false, tf{"", rnd(2500000)}))
	must(t, x, err)
	until(t, "stopped", 30, status(x, "error"))
	if m := x.view().Err; !strings.Contains(m, "needs 2.5 MB") || !strings.Contains(m, "100 KB free") {
		t.Fatal(m)
	}
	x.resume()
	time.Sleep(3500 * time.Millisecond)
	if v := x.view(); v.Status != "downloading" {
		t.Fatal("should try anyway", v.Status, v.Err)
	}
}

func TestBlockPeople(t *testing.T) {
	a, _, da := mk(t)
	b, _, _ := mk(t)
	d := rnd(3000000)
	os.WriteFile(filepath.Join(da, "x.bin"), d, 0o644)
	tor := build("x.bin", 65536, "", false, tf{"", d})
	x, err := a.addFile(tor)
	must(t, x, err)
	until(t, "seed", 10, status(x, "seeding"))
	a.upLim.set(200000)
	a.mu.Lock()
	a.applied = &[2]int64{0, 0}
	a.mu.Unlock()
	src, _ := parseTorrent(tor)
	src.Peers = []string{fmt.Sprintf("127.0.0.1:%d", a.port)}
	y, err := b.add(src)
	must(t, y, err)
	until(t, "connected", 10, func() bool { return x.view().Peers == 1 && x.view().Takers == 1 })
	if !x.view().Rare {
		t.Fatal("nobody else has it")
	}
	if a.block(Blocked{IP: "junk"}, true) == nil {
		t.Fatal("blocked junk")
	}
	a.block(Blocked{IP: "127.0.0.1", CC: "GB", App: "Tawrentz"}, true)
	until(t, "gone", 5, func() bool { return x.view().Peers == 0 })
	time.Sleep(1500 * time.Millisecond)
	if x.view().Peers != 0 || !a.isBlocked(netip.MustParseAddr("::ffff:127.0.0.1")) {
		t.Fatal("came back")
	}
	a.block(Blocked{IP: "2001:db8:1:2::5"}, true)
	if !a.isBlocked(netip.MustParseAddr("2001:db8:1:2:ffff::9")) || a.isBlocked(netip.MustParseAddr("2001:db8:1:3::5")) {
		t.Fatal("IPv6 networks")
	}
	a.block(Blocked{IP: "127.0.0.1"}, false)
	if a.isBlocked(netip.MustParseAddr("127.0.0.1")) || len(a.set.Blocked) != 1 {
		t.Fatal("not unblocked", a.set.Blocked)
	}
}

func TestTrackerSeedsAndRare(t *testing.T) {
	var seeds atomic.Int32
	seeds.Store(5)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "d8:completei%de8:intervali60e5:peers0:e", seeds.Load())
	}))
	defer s.Close()
	e, _, dir := mk(t)
	d := rnd(100000)
	os.WriteFile(filepath.Join(dir, "x.mp4"), d, 0o644)
	x, err := e.addFile(build("x.mp4", 65536, s.URL+"/announce", false, tf{"", d}))
	must(t, x, err)
	until(t, "seed", 10, status(x, "seeding"))
	until(t, "heard from the tracker", 10, func() bool {
		x.mu.Lock()
		defer x.mu.Unlock()
		for _, i := range x.track {
			if i.seeds == 5 {
				return true
			}
		}
		return false
	})
	if v := x.view(); v.Rare || v.Kind != "film" || v.Finished == 0 {
		t.Fatalf("%+v", v)
	}
	seeds.Store(2)
	x.stop()
	x.resume()
	until(t, "rare now", 10, func() bool { return x.view().Rare })
}

func TestKindsAndOpening(t *testing.T) {
	for n, want := range map[string]string{"a.MKV": "film", "a.flac": "music", "a.iso": "software", "a.epub": "book", "a.zip": "archive", "a.xyz": "", "a.gba": "game"} {
		in := &Info{Name: n, Files: []File{{Length: 5}}}
		if in.kind() != want {
			t.Error(n, in.kind())
		}
	}
	in := &Info{Name: "x", Files: []File{{Path: []string{"a.jpg"}, Length: 9}, {Path: []string{"b.mp3"}, Length: 99}, {Path: []string{"c"}, Length: 20}}}
	if in.kind() != "music" {
		t.Error(in.kind())
	}
	var last string
	old := reveal
	reveal = func(p string, sel bool) error { last = fmt.Sprint(filepath.Base(p), " ", sel); return nil }
	defer func() { reveal = old }()
	e, _, dir := mk(t)
	for _, c := range []struct {
		name  string
		files []tf
		want  string
	}{{"film.mp4", nil, "film.mp4 false"}, {"setup.exe", nil, "setup.exe true"}, {"run.command", nil, "run.command true"}, {"page.html", nil, "page.html true"},
		{"Album", []tf{{"1.mp3", rnd(9)}, {"2.mp3", rnd(9)}}, "Album false"}, {"Evil.app", []tf{{"a", rnd(9)}, {"b", rnd(9)}}, "Evil.app true"}, {"Notes 1.2", []tf{{"a", rnd(9)}, {"b", rnd(9)}}, "Notes 1.2 false"}} {
		if c.files == nil {
			c.files = []tf{{"", rnd(50)}}
			os.WriteFile(filepath.Join(dir, c.name), c.files[0].data, 0o644)
		} else {
			os.Mkdir(filepath.Join(dir, c.name), 0o755)
			for _, f := range c.files {
				os.WriteFile(filepath.Join(dir, c.name, f.path), f.data, 0o644)
			}
		}
		x, err := e.addFile(build(c.name, 65536, "", false, c.files...))
		must(t, x, err)
		until(t, c.name, 10, status(x, "seeding"))
		open, err := x.openIt()
		if err != nil || last != c.want || open == strings.HasSuffix(c.want, "true") {
			t.Error(c.name, last, open, err)
		}
	}
}

func TestHistory(t *testing.T) {
	var s Stats
	at := time.Date(2026, 12, 28, 15, 0, 0, 0, time.Local)
	s.t = Totals{Down: 900, Up: 800, Done: 4, Since: time.Date(2025, 11, 3, 0, 0, 0, 0, time.Local), Days: map[string][2]int64{},
		Lands: map[string]Land{"GB": {5, 5, at.Unix(), 0}, "FR": {50, 5, at.Unix(), 0}}}
	for i := range 5 { // 24 to 28 December
		s.t.Days[dayKey(at.AddDate(0, 0, -i))] = [2]int64{10, int64(20 + i)}
	}
	s.t.Days["2025-12-31"] = [2]int64{100, 1}
	s.catchUp()
	s.catchUp() // must not count twice
	if m := s.t.Months["2026-12"]; m.Down != 50 || m.Up != 110 {
		t.Fatal(m)
	}
	for span, want := range map[string]int{"week": 7, "month": 30, "": 30, "year": 12, "all": 13} {
		v := s.view(at, span)
		if b := v["bars"].([]dayView); len(b) != want || span == "week" && b[6].Up != 20 || span == "year" && b[11].Up != 110 || span == "all" && (b[0].Day != "2025-12" || b[0].Down != 100) {
			t.Fatal(span, len(b), b)
		}
	}
	b := s.view(at, "")["best"].(map[string]any)
	if b["day"] != "2025-12-31" || b["bytes"] != int64(101) || b["run"] != 5 || b["now"] != 5 {
		t.Fatal(b)
	}
	if y := s.view(at, "")["years"].([]int); len(y) != 2 || y[0] != 2026 {
		t.Fatal(y)
	}
	y := s.year(2026)
	if y["down"] != int64(50) || y["up"] != int64(110) || fmt.Sprint(y["lands"]) != "[FR GB]" || y["run"] != 5 {
		t.Fatal(y)
	}
	if y = s.year(2025); y["down"] != int64(850) || y["up"] != int64(690) || y["done"] != 4 { // everything from before months were kept
		t.Fatal(y)
	}
	s.t.Months["2023-02"] = Month{1, 1, 0}
	if v := s.view(at, "all"); v["unit"] != "year" || len(v["bars"].([]dayView)) != 4 {
		t.Fatal(v)
	}
	s.record(5e6, 1e6)
	s.record(2e6, 3e6)
	if r := s.t.Recs[dayKey(now())[:4]]; r.Down != 5e6 || r.Up != 3e6 {
		t.Fatal(r)
	}
	if bytesText(999) != "999 bytes" || bytesText(12_340_000_000) != "12.3 GB" || bytesText(999_960_000) != "1.0 GB" {
		t.Fatal(bytesText(999_960_000))
	}
}
