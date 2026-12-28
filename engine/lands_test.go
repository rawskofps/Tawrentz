package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLands(t *testing.T) {
	a, _, da := mk(t)
	b, bd, db := mk(t)
	d := rnd(900000)
	os.WriteFile(filepath.Join(da, "x.bin"), d, 0o644)
	tor := build("x.bin", 65536, "", false, tf{"", d})
	x, err := a.addFile(tor)
	must(t, x, err)
	until(t, "seed", 10, status(x, "seeding"))
	src, _ := parseTorrent(tor)
	src.Peers = []string{fmt.Sprintf("127.0.0.1:%d", a.port)}
	y, err := b.add(src)
	must(t, y, err)
	until(t, "got it", 20, status(y, "seeding"))
	// The country list can turn up late; what's already been shared still counts.
	b.geo.mu.Lock()
	b.geo.loaded, b.geo.v4 = true, []geoRange{{127 << 24, 128<<24 - 1, [2]byte{'G', 'B'}}}
	b.geo.mu.Unlock()
	until(t, "counted", 15, func() bool { return b.stats.copy().Lands["GB"].Down >= 900000 })
	l := b.stats.copy().Lands
	if len(l) != 1 || l["GB"].First == 0 || l["GB"].Down > 1000000 {
		t.Fatal(l)
	}
	b.save()
	kill(b)
	b2, _ := newEngine(bd, db, nil)
	defer kill(b2)
	if g := b2.stats.copy().Lands["GB"]; g.Down < 900000 || g.First != l["GB"].First {
		t.Fatal("not remembered", g)
	}
}

func TestUsersMap(t *testing.T) {
	asked, body := 0, `{"countries":{"GB":3,"nope":9,"FR":0}}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if r.URL.Path != "/map" || body == "" {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, body)
	}))
	defer s.Close()
	o := newOnline()
	o.url = s.URL
	if v := o.users(); v.Status != "ok" || len(v.Countries) != 1 || v.Countries["GB"] != 3 {
		t.Fatal(v)
	}
	if o.users(); asked != 1 {
		t.Fatal("asked again too soon")
	}
	body, o.mapAt = "", time.Time{} // the counter hasn't been updated
	if v := o.users(); v.Status != "down" {
		t.Fatal(v)
	}
}
