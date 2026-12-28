package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestGeo(t *testing.T) {
	fail := true
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			http.Error(w, "no", 500)
		} else if strings.HasSuffix(r.URL.Path, "ipv4.csv") {
			w.Write([]byte("1.0.0.0,1.0.0.255,AU\n1.0.1.0,1.0.3.255,cn\n\"2.16.0.0\",\"2.16.5.255\",\"GB\"\nbad line\n9.9.9.9,9.9.9.9,<b>\n"))
		} else {
			w.Write([]byte("2001:200::,2001:200:ffff:ffff:ffff:ffff:ffff:ffff,JP\n"))
		}
	}))
	defer s.Close()
	oldU, oldM := geoURL, geoMin
	defer func() { geoURL, geoMin = oldU, oldM }()
	geoURL, geoMin = s.URL+"/user-country-%s.csv", 3
	d := t.TempDir()
	g := newGeo(d)
	until(t, "failure is reported", 5, func() bool { return g.ready() == "unavailable" })
	fail = false
	g = newGeo(d)
	until(t, "list", 5, func() bool { return g.ready() == "ready" })
	s.Close() // from here on it must work offline, from disk
	for _, x := range []*Geo{g, newGeo(d)} {
		x.ready()
		for ip, cc := range map[string]string{"1.0.0.0": "AU", "1.0.0.255": "AU", "1.0.2.9": "CN", "1.0.4.0": "", "2.16.5.255": "GB", "0.1.1.1": "", "9.9.9.9": "", "::ffff:1.0.0.7": "AU", "2001:200:1::5": "JP", "2001:201::": ""} {
			if got := x.country(netip.MustParseAddr(ip)); got != cc {
				t.Fatalf("%s: got %q, want %q", ip, got, cc)
			}
		}
	}
	if c := cleanClient("Evil\u202e<b>\x00 " + strings.Repeat("x", 90)); len([]rune(c)) > 40 || strings.ContainsAny(c, "\x00\u202e") {
		t.Fatal(c)
	}
}
