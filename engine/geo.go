package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Geo maps IP addresses to countries using a public-domain list kept on this
// Mac, so peers' addresses are never sent to a lookup service.
// List: https://github.com/sapics/ip-location-db (user-country, PDDL).
var (
	geoURL = "https://github.com/sapics/ip-location-db/releases/download/latest/user-country-%s.csv"
	geoMin = 10000 // fewer IPv4 ranges than this means we didn't get the real list
)

type geoRange struct {
	from, to uint64 // IPv4 address, or the top half of an IPv6 address
	cc       [2]byte
}

type Geo struct {
	mu     sync.Mutex
	file   string
	loaded bool
	busy   bool
	at     time.Time // when the list was fetched
	retry  time.Time
	v4, v6 []geoRange
}

func geoNum(a netip.Addr) uint64 {
	if a.Is4() {
		b := a.As4()
		return uint64(binary.BigEndian.Uint32(b[:]))
	}
	b := a.As16()
	return binary.BigEndian.Uint64(b[:8])
}

func parseGeo(r io.Reader, v6 bool) ([]geoRange, error) {
	var out []geoRange
	s := bufio.NewScanner(r)
	for s.Scan() {
		f := strings.Split(strings.ReplaceAll(s.Text(), `"`, ""), ",")
		if len(f) < 3 {
			continue
		}
		a, e1 := netip.ParseAddr(strings.TrimSpace(f[0]))
		b, e2 := netip.ParseAddr(strings.TrimSpace(f[1]))
		cc := strings.ToUpper(strings.TrimSpace(f[2]))
		if e1 != nil || e2 != nil || a.Is4() == v6 || b.Is4() == v6 || len(cc) != 2 || cc[0] < 'A' || cc[0] > 'Z' || cc[1] < 'A' || cc[1] > 'Z' {
			continue
		}
		g := geoRange{geoNum(a), geoNum(b), [2]byte{cc[0], cc[1]}}
		if n := len(out); n > 0 && out[n-1].cc == g.cc && out[n-1].to+1 == g.from {
			out[n-1].to = g.to
			continue
		}
		out = append(out, g)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].from < out[j].from })
	return out, s.Err()
}

func (g *Geo) fetch() (v4, v6 []geoRange, err error) {
	c := &http.Client{Timeout: 5 * time.Minute}
	get := func(kind string) ([]geoRange, error) {
		req, err := http.NewRequest("GET", fmt.Sprintf(geoURL, kind), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		r, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		defer r.Body.Close()
		if r.StatusCode != 200 {
			return nil, errors.New(r.Status)
		}
		return parseGeo(io.LimitReader(r.Body, 200<<20), kind == "ipv6")
	}
	if v4, err = get("ipv4"); err != nil {
		return
	}
	if len(v4) < geoMin {
		return nil, nil, errors.New("the country list looks incomplete")
	}
	v6, _ = get("ipv6") // worth having, but not essential
	return
}

func packGeo(v4, v6 []geoRange) []byte {
	b := append([]byte("TZGEO1"), 0, 0, 0, 0)
	binary.BigEndian.PutUint32(b[6:], uint32(len(v4)))
	for _, l := range [][]geoRange{v4, v6} {
		for _, r := range l {
			b = binary.BigEndian.AppendUint64(b, r.from)
			b = binary.BigEndian.AppendUint64(b, r.to)
			b = append(b, r.cc[0], r.cc[1])
		}
	}
	return b
}

func unpackGeo(b []byte) (v4, v6 []geoRange) {
	if len(b) < 10 || string(b[:6]) != "TZGEO1" || (len(b)-10)%18 != 0 {
		return nil, nil
	}
	n := int(binary.BigEndian.Uint32(b[6:]))
	l := make([]geoRange, 0, (len(b)-10)/18)
	for b = b[10:]; len(b) > 0; b = b[18:] {
		l = append(l, geoRange{binary.BigEndian.Uint64(b), binary.BigEndian.Uint64(b[8:]), [2]byte{b[16], b[17]}})
	}
	if n > len(l) {
		return nil, nil
	}
	return l[:n], l[n:]
}

// ready loads the list, fetching it the first time and then monthly, in the
// background. It returns "ready", "loading" or "unavailable".
func (g *Geo) ready() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.loaded {
		g.loaded = true
		if st, err := os.Stat(g.file); err == nil {
			b, _ := os.ReadFile(g.file)
			g.v4, g.v6 = unpackGeo(b)
			g.at = st.ModTime()
		}
	}
	if !g.busy && time.Now().After(g.retry) && (len(g.v4) == 0 || time.Since(g.at) > 30*24*time.Hour) {
		g.busy = true
		go func() {
			v4, v6, err := g.fetch()
			if err == nil {
				writeFile(g.file, packGeo(v4, v6))
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			g.busy = false
			g.retry = time.Now().Add(10 * time.Minute)
			if err == nil {
				g.v4, g.v6, g.at = v4, v6, time.Now()
			}
		}()
	}
	switch {
	case len(g.v4) > 0:
		return "ready"
	case g.busy:
		return "loading"
	}
	return "unavailable"
}

func (g *Geo) country(a netip.Addr) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	l := g.v6
	if a = a.Unmap(); a.Is4() {
		l = g.v4
	}
	n := geoNum(a)
	i := sort.Search(len(l), func(i int) bool { return l[i].from > n }) - 1
	if i < 0 || n > l[i].to {
		return ""
	}
	return string(l[i].cc[:])
}

func newGeo(data string) *Geo { return &Geo{file: filepath.Join(data, "countries.bin")} }

// ---- the Peers list

type peerView struct {
	Hash     string  `json:"hash"`
	Torrent  string  `json:"torrent"`
	IP       string  `json:"ip"`
	CC       string  `json:"cc"`
	Client   string  `json:"client"`
	Progress float64 `json:"progress"` // -1 when unknown
	Down     float64 `json:"down"`
	Up       float64 `json:"up"`
}

var clients = map[string]string{"qB": "qBittorrent", "TR": "Transmission", "UT": "µTorrent", "UM": "µTorrent Mac", "UW": "µTorrent Web", "DE": "Deluge",
	"LT": "libtorrent", "lt": "rTorrent", "BT": "BitTorrent", "AZ": "Vuze", "BI": "BiglyBT", "FD": "Free Download Manager", "KT": "KTorrent",
	"TX": "Tixati", "WW": "WebTorrent", "XL": "Xunlei", "BC": "BitComet", "TZ": "Tawrentz", "FL": "Flud", "PI": "PicoTorrent"}

func clientOf(id [20]byte) string {
	if id[0] == '-' && id[7] == '-' {
		return clients[string(id[1:3])]
	}
	return ""
}

func (e *Engine) peerList() []peerView {
	out := []peerView{}
	for _, t := range e.list() {
		t.mu.Lock()
		var l []*Peer
		for p := range t.peers {
			l = append(l, p)
		}
		sort.Slice(l, func(i, j int) bool { return l[i].since.Before(l[j].since) }) // steady order
		for _, p := range l {
			v := peerView{Hash: t.hex(), Torrent: t.name, IP: p.remote.String(), Client: p.client, Progress: -1, Down: p.dRate, Up: p.uRate}
			if v.Client == "" {
				v.Client = clientOf(p.id)
			}
			if len(p.have) > 0 {
				v.Progress = float64(p.nHave) / float64(len(p.have))
			}
			out = append(out, v)
		}
		t.mu.Unlock()
	}
	for i := range out {
		if a, err := netip.ParseAddr(out[i].IP); err == nil {
			out[i].CC = e.geo.country(a)
		}
	}
	return out
}

// cleanClient tidies the free-text app name a peer gives us.
func cleanClient(s string) string {
	r := []rune(strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || r >= 0x200b && r <= 0x202e || r >= 0x2066 && r <= 0x2069 {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "")))
	return strings.TrimSpace(string(r[:min(len(r), 40)]))
}
