package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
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

var testVPN atomic.Bool

func init() {
	vpnState = func() (string, bool, bool) {
		if testVPN.Load() {
			return "utun9", false, true
		}
		return "", false, true
	}
}

func TestPauseAllAndVPN(t *testing.T) {
	vpn := &testVPN
	a, ad, da := mk(t)
	d := rnd(400000)
	os.WriteFile(filepath.Join(da, "x.bin"), d, 0o644)
	x, err := a.addFile(build("x.bin", 65536, "", false, tf{"", d}))
	must(t, x, err)
	until(t, "sharing", 10, status(x, "seeding"))
	a.pauseAll(true)
	if x.view().Status != "held" || a.holding() != "user" {
		t.Fatal(x.view().Status)
	}
	time.Sleep(1200 * time.Millisecond)
	if x.view().Status != "held" {
		t.Fatal("started again by itself")
	}
	a.pauseAll(false)
	until(t, "sharing again", 5, status(x, "seeding"))
	x.stop() // paused on its own: Resume All must leave it alone
	a.pauseAll(true)
	a.pauseAll(false)
	if x.view().Status != "done" {
		t.Fatal(x.view().Status)
	}
	x.resume()
	// Nothing runs without the VPN, and it carries on when that's back.
	a.mu.Lock()
	a.set.VPN = true
	a.mu.Unlock()
	until(t, "stopped without the VPN", 5, status(x, "held"))
	if a.holding() != "vpn" || !a.dht.mute.Load() || a.dht.query(netipPort(a), "ping", map[string]any{}) != nil {
		t.Fatal("not quiet")
	}
	vpn.Store(true)
	until(t, "back with the VPN", 5, status(x, "seeding"))
	if !a.no6.Load() || a.dht.mute.Load() {
		t.Fatal("IPv6 would go around the VPN")
	}
	vpn.Store(false)
	until(t, "stopped again", 5, status(x, "held"))
	// Starting the app without the VPN mustn't let anything out first.
	a.save()
	kill(a)
	b, err := newEngine(ad, da, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer kill(b)
	if v := b.list()[0].view(); v.Status != "held" && v.Status != "checking" {
		t.Fatal(v.Status)
	}
	b.mu.Lock()
	b.set.VPN = false
	b.mu.Unlock()
	until(t, "sharing with it off", 5, status(b.list()[0], "seeding"))
	if b.no6.Load() {
		t.Fatal("still avoiding IPv6")
	}
}

func TestCategories(t *testing.T) {
	a, ad, da := mk(t)
	games := filepath.Join(t.TempDir(), "Games")
	os.Mkdir(games, 0o755)
	if a.editCat("", &Cat{Name: " "}) == nil || a.editCat("", &Cat{Name: "X", Dir: "/nope/nope"}) == nil {
		t.Fatal("took a bad category")
	}
	if err := a.editCat("", &Cat{"Games", games}); err != nil {
		t.Fatal(err)
	}
	if a.editCat("", &Cat{Name: "games"}) == nil {
		t.Fatal("took the same name twice")
	}
	x, err := a.addFile(build("g.bin", 65536, "", false, tf{"", rnd(70000)}), "Games")
	must(t, x, err)
	y, err := a.addText("magnet:?xt=urn:btih:"+strings.Repeat("ab", 20), "Nonsense")
	must(t, y, err)
	if x.dir != games || x.view().Cat != "Games" || y.dir != da || y.view().Cat != "" {
		t.Fatal(x.dir, x.cat, y.dir, y.cat)
	}
	if err := a.editCat("Games", &Cat{"Play", games}); err != nil || x.view().Cat != "Play" {
		t.Fatal(err, x.view().Cat)
	}
	a.save()
	kill(a)
	b, _ := newEngine(ad, da, nil)
	defer kill(b)
	n := 0
	for _, t := range b.list() {
		if t.view().Cat == "Play" {
			n++
		}
	}
	if n != 1 {
		t.Fatal("not remembered")
	}
	b.editCat("Play", nil)
	for _, x := range b.list() {
		if x.view().Cat != "" {
			t.Fatal("still in a category that's gone")
		}
	}
}

func TestCreateTorrent(t *testing.T) {
	a, _, da := mk(t)
	b, _, db := mk(t)
	src := filepath.Join(t.TempDir(), "Holiday snaps")
	os.MkdirAll(filepath.Join(src, "Day 1"), 0o755)
	f := map[string][]byte{"Day 1/beach.jpg": rnd(300000), "Day 1/empty.txt": nil, "a.txt": []byte("hi"), "z.mov": rnd(900001)}
	for n, d := range f {
		os.WriteFile(filepath.Join(src, n), d, 0o644)
	}
	os.WriteFile(filepath.Join(src, ".DS_Store"), rnd(50), 0o644)
	os.Symlink("/etc/passwd", filepath.Join(src, "link"))
	if a.makeTorrent(src, "nonsense", false) == nil || a.makeTorrent(src, "", true) == nil || a.makeTorrent("/", "", false) == nil || a.makeTorrent(src+"x", "", false) == nil {
		t.Fatal("took bad input")
	}
	made := func() making { a.makeMu.Lock(); defer a.makeMu.Unlock(); return a.make }
	if err := a.makeTorrent(src, "", false); err != nil {
		t.Fatal(err)
	}
	until(t, "made", 20, func() bool { return !made().Busy })
	m := made()
	if m.Err != "" || m.Done != m.Total || m.Total != 1200003 {
		t.Fatalf("%+v", m)
	}
	x := a.list()[0]
	until(t, "sharing at once", 10, status(x, "seeding"))
	raw, err := x.torrentFile()
	if err != nil {
		t.Fatal(err)
	}
	s, err := parseTorrent(raw)
	if err != nil || s.Hash != x.hash || len(s.Info.Files) != 4 {
		t.Fatal(err, s)
	}
	s.Peers = []string{fmt.Sprintf("127.0.0.1:%d", a.port)}
	y, err := b.add(s)
	must(t, y, err)
	until(t, "a friend has it", 30, status(y, "seeding"))
	for n, d := range f {
		same(t, filepath.Join(db, "Holiday snaps", n), d)
	}
	if l, _ := os.ReadDir(filepath.Join(db, "Holiday snaps")); len(l) != 3 {
		t.Fatal("hidden files or shortcuts got in", l)
	}
	a.makeTorrent(src, "", false)
	until(t, "said it's there already", 10, func() bool { return strings.Contains(made().Err, "already") })
	one := filepath.Join(t.TempDir(), "one.mp4")
	os.WriteFile(one, rnd(5<<20), 0o644)
	a.makeTorrent(one, "udp://t.example:80/announce, https://u.example/announce", false)
	until(t, "one file", 10, func() bool { return !made().Busy })
	z := a.list()[0]
	raw, _ = z.torrentFile()
	if s, err = parseTorrent(raw); err != nil || len(s.Trackers) != 2 || s.Info.Multi || !strings.Contains(z.magnet(), "tr=udp") {
		t.Fatal(err, s)
	}
	p1, _ := a.saveNew("Tawrentz map", ".png", []byte("1"))
	p2, _ := a.saveNew("Tawrentz map", ".png", []byte("2"))
	if p1 != filepath.Join(da, "Tawrentz map.png") || p2 != filepath.Join(da, "Tawrentz map 2.png") {
		t.Fatal(p1, p2)
	}
	same(t, p1, []byte("1"))
}

func TestPhoneRemote(t *testing.T) {
	a, _, da := mk(t)
	os.MkdirAll(filepath.Join(da, "P"), 0o755)
	vid, page := rnd(700000), []byte("<script>alert(1)</script>")
	os.WriteFile(filepath.Join(da, "P/film.mp4"), vid, 0o644)
	os.WriteFile(filepath.Join(da, "P/x.html"), page, 0o644)
	x, err := a.addFile(build("P", 65536, "", false, tf{"film.mp4", vid}, tf{"x.html", page}))
	must(t, x, err)
	until(t, "sharing", 10, status(x, "seeding"))
	a.setRemote()
	if a.rem != nil {
		t.Fatal("on without being asked")
	}
	a.mu.Lock()
	a.set.Remote = true
	a.mu.Unlock()
	a.setRemote()
	base := fmt.Sprintf("http://127.0.0.1:%d", a.set.RemotePort)
	do := func(key, method, path, host string, body string) (int, string, http.Header) {
		r, _ := http.NewRequest(method, base+path, strings.NewReader(body))
		r.Header.Set("X-Key", key)
		if host != "" {
			r.Host = host
		}
		q, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer q.Body.Close()
		b, _ := io.ReadAll(q.Body)
		return q.StatusCode, string(b), q.Header
	}
	k := a.set.RemoteKey
	if c, _, _ := do("wrong", "GET", "/r/state", "", ""); c != 403 {
		t.Fatal("let in without the key", c)
	}
	if c, _, _ := do("", "GET", "/r/state", "", ""); c != 403 {
		t.Fatal(c)
	}
	if c, _, _ := do(k, "GET", "/r/state", "evil.example:80", ""); c != 403 {
		t.Fatal("answered to a name", c)
	}
	c, b, _ := do(k, "GET", "/r/state", "", "")
	if c != 200 || !strings.Contains(b, `"name":"P"`) || strings.Contains(b, k) || strings.Contains(b, da) {
		t.Fatal(c, b)
	}
	if _, b, _ := do("", "GET", "/", "", ""); strings.Contains(b, k) {
		t.Fatal("the page gives the key away")
	}
	_, b, _ = do(k, "GET", "/r/files/"+x.hex(), "", "")
	var fs []phoneFile
	json.Unmarshal([]byte(b), &fs)
	if len(fs) != 2 || fs[0].Kind != "video" || fs[1].Kind != "" {
		t.Fatal(b)
	}
	c, b, h := do("", "GET", fs[0].URL, "", "")
	if c != 200 || b != string(vid) || h.Get("Content-Type") != "video/mp4" {
		t.Fatal(c, len(b), h)
	}
	c, b, h = do("", "GET", fs[1].URL, "", "")
	if c != 200 || b != string(page) || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") || h.Get("Content-Type") != "application/octet-stream" || h.Get("Content-Security-Policy") != "sandbox" {
		t.Fatal("a page in a torrent could run", h)
	}
	if c, _, _ := do("", "GET", strings.Replace(fs[0].URL, "/0/", "/1/", 1), "", ""); c != 404 {
		t.Fatal("one file's link opened another")
	}
	if _, b, _ := do(k, "POST", "/r/add", "", `{"text":"http://192.168.0.1/admin"}`); !strings.Contains(b, "error") {
		t.Fatal("fetched a web address for a phone")
	}
	if _, b, _ := do(k, "POST", "/r/add", "", `{"text":"magnet:?xt=urn:btih:`+strings.Repeat("cd", 20)+`"}`); strings.Contains(b, "error") {
		t.Fatal(b)
	}
	do(k, "POST", "/r/act", "", `{"hash":"`+x.hex()+`","action":"pause"}`)
	if x.view().Status != "done" {
		t.Fatal(x.view().Status)
	}
	do(k, "POST", "/r/act", "", `{"hash":"`+x.hex()+`","action":"remove"}`)
	if len(a.list()) != 1 {
		t.Fatal("not removed")
	}
	same(t, filepath.Join(da, "P/film.mp4"), vid) // files stay
	for _, l := range a.remoteLinks() {
		if !strings.HasSuffix(l, "/#"+k) {
			t.Fatal(l)
		}
	}
	a.mu.Lock()
	a.set.RemoteKey = newKey()
	a.mu.Unlock()
	if c, _, _ := do(k, "GET", "/r/state", "", ""); c != 403 {
		t.Fatal("the old key still works")
	}
	a.mu.Lock()
	a.set.Remote = false
	a.mu.Unlock()
	a.setRemote()
	if _, err := http.Get(base); err == nil {
		t.Fatal("still answering")
	}
}

func TestBadgesReplayCheckIn(t *testing.T) {
	e, _, _ := mk(t)
	seen := map[string]bool{}
	for _, l := range continents {
		for _, c := range strings.Fields(l) {
			if seen[c] || !isCountry(c) {
				t.Fatal("twice or wrong:", c)
			}
			seen[c] = true
		}
	}
	e.stats.visit("FR", 5, 5)
	e.checkBadges() // long ago: quietly
	e.mu.Lock()
	n := e.notice
	e.mu.Unlock()
	if n != "" || e.badgeList()[0].At == 0 {
		t.Fatal(n, e.badgeList()[0])
	}
	for _, c := range strings.Fields("GB US BR ZA JP AU IS MT DE") {
		e.stats.visit(c, 1000, 2000)
	}
	e.checkBadges()
	e.mu.Lock()
	n = e.notice
	e.mu.Unlock()
	got := map[string]bool{}
	for _, b := range e.badgeList() {
		got[b.Name] = b.At > 0
		if b.Part < 0 || b.Part > 1 {
			t.Fatal(b)
		}
	}
	for _, w := range []string{"Globetrotter", "All six", "Hello, Japan", "Down under", "Cold front", "Island life"} {
		if !got[w] || !strings.Contains(n, w) {
			t.Fatal("missed", w, n)
		}
	}
	if got["Explorer"] || got["Every day"] || got["Fair’s fair"] {
		t.Fatal("given too soon")
	}
	if r := e.stats.replay(now()); len(r) != 1 || r[0].Lands["US"] != [2]int64{1000, 2000} {
		t.Fatal(r)
	}
	if r := e.stats.replay(now().AddDate(0, 0, 3)); len(r) != 4 {
		t.Fatal(len(r))
	}
	// Check-ins: once a day, and uploads only if asked to.
	q, took := e.checkIn()
	if q != "?d=1&w=1" {
		t.Fatal(q)
	}
	if q, _ := e.checkIn(); q != "?d=1&w=1" {
		t.Fatal("forgot before the counter had it", q)
	}
	took()
	e.stats.add(0, 7_600_000, 0)
	if q, _ := e.checkIn(); q != "" {
		t.Fatal("sent something without being asked", q)
	}
	e.set.Pool = true
	q, took = e.checkIn()
	if q != "?s=7" {
		t.Fatal(q)
	}
	took()
	e.stats.add(0, 500_000, 0)
	if q, _ = e.checkIn(); q != "?s=1" {
		t.Fatal(q)
	}
	// An old counter ignores all that; a new one is told once.
	v, asked := 0, []string{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.String())
		fmt.Fprintf(w, `{"online":1,"v":%d}`, v)
	}))
	defer s.Close()
	_ = asked
	o := newOnline()
	o.url = s.URL
	if p, err := o.post("/ping?d=1", time.Second); err != nil || p.V != 0 || p.Online != 1 {
		t.Fatal(p, err)
	}
}

func TestQR(t *testing.T) {
	if _, err := qrCode(strings.Repeat("x", 107)); err == nil {
		t.Fatal("too long")
	}
	out := os.Getenv("QR_OUT")
	for _, n := range []int{1, 14, 15, 26, 40, 58, 62, 80, 84, 100, 106} {
		s := ("http://192.168.100.200:54321/#" + strings.Repeat("aB3-_xYz", 12))[:n]
		q, err := qrCode(s)
		if err != nil {
			t.Fatal(n, err)
		}
		if out != "" {
			b, _ := json.Marshal([]any{s, q})
			os.WriteFile(fmt.Sprintf("%s/%d.json", out, n), b, 0o644)
		}
	}
	if !bytes.Equal(rsCheck([]byte{32, 91, 11, 120, 209, 114, 220, 77, 67, 64, 236, 17, 236, 17, 236, 17}, 10), []byte{196, 35, 39, 119, 235, 215, 231, 226, 93, 23}) {
		t.Fatal("correction codes")
	}
}

func netipPort(e *Engine) netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(e.port))
}
