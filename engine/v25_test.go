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
	"testing"
	"time"
)

func TestLiveFeed(t *testing.T) {
	var f Feed
	f.note("JP", 0, 1000, true, false)
	f.note("BR", 0, 5<<20, true, true)
	f.note("BR", 300<<10, 0, true, false)
	f.note("FR", 10, 0, false, false)
	for range 9 {
		f.flush()
	}
	var got []string
	for _, x := range f.list() {
		got = append(got, fmt.Sprint(x.Kind, x.CC, x.N))
	}
	if s := strings.Join(got, " "); s != "joinJP1 gotBR307200 joinBR2 sentBR5242880 newBR0" {
		t.Fatal(s) // small amounts wait
	}
	for range 100 {
		f.note("DE", 0, 9<<20, true, false)
		f.flush()
	}
	if l := f.list(); len(l) != feedKeep || l[0].ID <= l[1].ID {
		t.Fatal(len(l))
	}
}

func TestJourneys(t *testing.T) {
	a, ad, da := mk(t)
	b, _, _ := mk(t)
	data := rnd(2 << 20)
	os.WriteFile(filepath.Join(da, "s.bin"), data, 0o644)
	tor := build("s.bin", 64<<10, "", false, tf{"", data})
	x, err := a.addFile(tor)
	must(t, x, err)
	until(t, "seed", 10, status(x, "seeding"))
	y, err := b.addFile(tor)
	must(t, y, err)
	y.mu.Lock()
	y.addPeers([]netip.AddrPort{netipPort(a)}, true)
	y.mu.Unlock()
	x.mu.Lock() // pretend whoever connects is in Japan
	x.mu.Unlock()
	stop := make(chan bool)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
				x.mu.Lock()
				for p := range x.peers {
					p.cc = "JP"
				}
				x.mu.Unlock()
			}
		}
	}()
	until(t, "copied", 20, func() bool { return y.view().Complete })
	until(t, "counted", 20, func() bool { return x.journey()["JP"].Up >= int64(len(data)) })
	close(stop)
	if l := x.journey()["JP"]; l.Trips != 1 || l.First == 0 {
		t.Fatalf("%+v", l)
	}
	if l := a.stats.copy().Lands["JP"]; l.Trips != 1 {
		t.Fatalf("%+v", l)
	}
	if x.view().Lands != 1 {
		t.Fatal("not in the list")
	}
	a.save()
	kill(a)
	a2, err := newEngine(ad, da, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer kill(a2)
	if l := a2.list()[0].journey()["JP"]; l.Trips != 1 {
		t.Fatalf("forgotten: %+v", l)
	}
}

func TestLostFiles(t *testing.T) {
	a, _, da := mk(t)
	data, d2, d3 := rnd(700000), rnd(300000), rnd(200000)
	os.WriteFile(filepath.Join(da, "Film.mp4"), data, 0o644)
	os.MkdirAll(filepath.Join(da, "Set/in"), 0o755)
	os.WriteFile(filepath.Join(da, "Set/a.bin"), d2, 0o644)
	os.WriteFile(filepath.Join(da, "Set/in/b.bin"), d3, 0o644)
	x, err := a.addFile(build("Film.mp4", 65536, "", false, tf{"", data}))
	must(t, x, err)
	y, err := a.addFile(build("Set", 65536, "", false, tf{"a.bin", d2}, tf{"in|b.bin", d3}))
	must(t, y, err)
	until(t, "seed", 10, status(x, "seeding"))
	until(t, "seed", 10, status(y, "seeding"))
	a.checkLost(1)
	if x.view().Lost || y.view().Lost {
		t.Fatal("not lost")
	}
	if _, err := a.locate(x, ""); err == nil {
		t.Fatal("found something that isn't missing")
	}
	// Renamed, and moved into another folder in the same place.
	os.MkdirAll(filepath.Join(da, "Watched"), 0o755)
	os.WriteFile(filepath.Join(da, "Watched/decoy.mp4"), rnd(700000), 0o644) // same size, but not it
	os.Rename(filepath.Join(da, "Film.mp4"), filepath.Join(da, "Watched/My film.mp4"))
	a.checkLost(1)
	if v := x.view(); !v.Lost || v.Status != "error" {
		t.Fatalf("%+v", v)
	}
	if a.notice == "" {
		t.Fatal("nobody was told")
	}
	if _, err := a.play(x, 0); err == nil {
		t.Fatal("played a missing film")
	}
	p, err := a.locate(x, "")
	if err != nil || p != filepath.Join(da, "Watched/My film.mp4") {
		t.Fatal(p, err)
	}
	until(t, "sharing again", 10, status(x, "seeding"))
	a.checkLost(1)
	if x.view().Lost {
		t.Fatal("lost again")
	}
	same(t, p, data)
	// Paused, then moved somewhere we don't look, until the person points to it.
	y.stop()
	far := t.TempDir()
	os.Rename(filepath.Join(da, "Set"), filepath.Join(far, "Other name"))
	a.checkLost(1)
	if !y.view().Lost {
		t.Fatal("missed it")
	}
	if p, err := a.locate(y, ""); p != "" || err != nil {
		t.Fatal(p, err)
	}
	if _, err := a.locate(y, da); err == nil {
		t.Fatal("took the wrong folder")
	}
	if _, err := a.locate(y, filepath.Join(da, "Watched/decoy.mp4")); err == nil {
		t.Fatal("took the wrong file")
	}
	if p, err := a.locate(y, filepath.Join(far, "Other name/in/b.bin")); err != nil || p != filepath.Join(far, "Other name") {
		t.Fatal(p, err)
	}
	until(t, "found and still paused", 10, status(y, "done"))
	// Put back by hand.
	os.Rename(filepath.Join(far, "Other name"), filepath.Join(far, "Z"))
	a.checkLost(1)
	os.Rename(filepath.Join(far, "Z"), filepath.Join(far, "Other name"))
	y.recover()
	if s := y.view().Status; s != "done" {
		t.Fatal(s)
	}
	// Changed files are not accepted, and are never written over.
	os.Rename(filepath.Join(da, "Watched/My film.mp4"), filepath.Join(far, "x.mp4"))
	a.checkLost(1)
	bad := bytes.Clone(data)
	copy(bad, "changed")
	os.WriteFile(filepath.Join(far, "x.mp4"), bad, 0o644)
	if _, err := a.locate(x, filepath.Join(far, "x.mp4")); err == nil {
		t.Fatal("took a changed file")
	}
	same(t, filepath.Join(far, "x.mp4"), bad)
}

func TestPhonePlaysOnTV(t *testing.T) {
	f := &fakeTV{}
	s := httptest.NewServer(f)
	defer s.Close()
	answer(t, &ssdpAddr, func([]byte) []byte { return []byte("HTTP/1.1 200 OK\r\nLOCATION: " + s.URL + "/d.xml\r\n\r\n") })
	answer(t, &mdnsAddr, func([]byte) []byte { return []byte("nonsense") })
	e, x, b := movie(t)
	h := e.phone()
	e.set.RemoteKey = newKey()
	do := func(m, p, body string) string {
		r := httptest.NewRequest(m, "http://127.0.0.1:80"+p, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5"
		r.Header.Set("X-Key", e.set.RemoteKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		q, _ := io.ReadAll(w.Body)
		return string(q)
	}
	var l []tv
	if json.Unmarshal([]byte(do("GET", "/r/tvs", "")), &l); len(l) != 1 {
		t.Fatal(l)
	}
	if q := do("POST", "/r/cast", fmt.Sprintf(`{"hash":%q,"tv":%q,"file":0}`, x.hex(), l[0].ID)); !strings.Contains(q, `"ok":true`) {
		t.Fatal(q)
	}
	until(t, "the film on the TV", 10, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return bytes.Equal(f.got, b) })
	until(t, "shown on the phone", 5, func() bool { return strings.Contains(do("GET", "/r/state", ""), `"state":"playing"`) })
	do("POST", "/r/tv", `{"cmd":"pause"}`)
	if q := do("GET", "/r/state", ""); !strings.Contains(q, `"state":"paused"`) {
		t.Fatal(q)
	}
	do("POST", "/r/tv", `{"cmd":"stop"}`)
	if e.cast.now() != nil {
		t.Fatal("still playing")
	}
	os.Remove(filepath.Join(e.set.Dir, "Film & Co.mp4"))
	e.checkLost(1)
	if q := do("GET", "/r/files/"+x.hex(), ""); !strings.Contains(q, "moved or deleted") {
		t.Fatal(q)
	}
	if q := do("POST", "/r/cast", fmt.Sprintf(`{"hash":%q,"tv":%q}`, x.hex(), l[0].ID)); !strings.Contains(q, "moved or deleted") {
		t.Fatal(q)
	}
}

func TestThemeFromTheStart(t *testing.T) {
	e, _, _ := mk(t)
	s := httptest.NewServer(e.handler("k"))
	defer s.Close()
	get := func() string {
		r, err := http.Get(s.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return string(b[:200])
	}
	if strings.Contains(get(), "data-theme") {
		t.Fatal(get())
	}
	set := func(v string) {
		r, _ := http.NewRequest("POST", s.URL+"/api/settings", strings.NewReader(v))
		r.Header.Set("X-Token", "k")
		if q, err := http.DefaultClient.Do(r); err != nil || q.StatusCode != 200 {
			t.Fatal(err)
		}
	}
	set(`{"theme":"neon","view":"cards"}`)
	if !strings.Contains(get(), `data-theme="neon"`) || e.set.View != "cards" {
		t.Fatal(get())
	}
	set(`{"theme":"\"><script>","view":"nope"}`)
	if e.set.Theme != "neon" || e.set.View != "cards" {
		t.Fatal(e.set.Theme, e.set.View)
	}
}
