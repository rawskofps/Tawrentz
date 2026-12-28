package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"time"
)

// Land is what has been shared with one country since Tawrentz was installed.
// Only the country is kept, never who it was.
type Land struct {
	Down  int64 `json:"down"`
	Up    int64 `json:"up"`
	First int64 `json:"first"` // when, in Unix time
	Trips int64 `json:"trips"` // deliveries: people there who were sent something, from version 2.5
}

func isCountry(s string) bool {
	return len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z'
}

// isArea is for codes such as US-FL and GB-SCT.
func isArea(s string) bool {
	if len(s) < 4 || len(s) > 6 || !isCountry(s[:2]) || s[2] != '-' {
		return false
	}
	for _, c := range s[3:] {
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// visit reports whether this is the first time for that country.
func (s *Stats) visit(cc string, down, up int64, trips ...int64) (first bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.t.Lands == nil {
		s.t.Lands = map[string]Land{}
	}
	l, ok := s.t.Lands[cc]
	if !ok {
		l.First = now().Unix()
	}
	l.Down += down
	l.Up += up
	for _, n := range trips {
		l.Trips += n
	}
	s.t.Lands[cc] = l
	k := now().Format("2006-01-02")
	if s.t.LandDays == nil {
		s.t.LandDays = map[string]map[string][2]int64{}
	}
	if s.t.LandDays[k] == nil {
		s.t.LandDays[k] = map[string][2]int64{}
	}
	if s.t.LandYears == nil {
		s.t.LandYears = map[string]map[string]int64{}
	}
	if s.t.LandYears[k[:4]] == nil {
		s.t.LandYears[k[:4]] = map[string]int64{}
	}
	s.t.LandYears[k[:4]][cc] += down + up
	d := s.t.LandDays[k][cc]
	s.t.LandDays[k][cc] = [2]int64{d[0] + down, d[1] + up}
	return !ok
}

// tally adds what p has sent and received since last time to its country.
func (t *Torrent) tally(p *Peer) { // holds mu
	d, u := p.down-p.landD, p.up-p.landU
	if d+u == 0 {
		return
	}
	if p.cc == "" {
		if a, err := netip.ParseAddr(p.remote.String()); err == nil {
			p.cc = t.e.geo.country(a)
		}
		if !isCountry(p.cc) {
			p.cc = ""
			return // tried again next time, with nothing lost
		}
	}
	p.landD, p.landU = p.down, p.up
	trip := int64(0)
	if !p.tripped && p.up >= tripMin {
		p.tripped, trip = true, 1
	}
	first := t.e.stats.visit(p.cc, d, u, trip)
	if t.lands == nil {
		t.lands = map[string]Land{}
	}
	l, ok := t.lands[p.cc]
	if !ok {
		l.First = now().Unix()
	}
	l.Down, l.Up, l.Trips = l.Down+d, l.Up+u, l.Trips+trip
	t.lands[p.cc] = l
	t.e.feed.note(p.cc, d, u, !p.greeted, first)
	p.greeted = true
	t.e.dirty.Store(true)
}

type landDay struct {
	Day   string              `json:"day"`
	Lands map[string][2]int64 `json:"lands"`
}

// replay lists the last 30 days, starting from the first with anything in it.
func (s *Stats) replay(at time.Time) []landDay {
	t := s.copy()
	out := []landDay{}
	for i := 29; i >= 0; i-- {
		k := time.Date(at.Year(), at.Month(), at.Day()-i, 12, 0, 0, 0, at.Location()).Format("2006-01-02")
		if l := t.LandDays[k]; len(l) > 0 || len(out) > 0 {
			out = append(out, landDay{k, l})
		}
	}
	return out
}

// ---- everyone who has Tawrentz open

type usersView struct {
	Status    string         `json:"status"` // ok, off (the count is turned off), down
	V         int            `json:"v"`      // 0 for a counter from before version 2.2
	Countries map[string]int `json:"countries"`
	Areas     map[string]int `json:"areas"` // people who chose to show their state or region
	Ever      []string       `json:"ever"`
	Today     int            `json:"today"`
	Week      int            `json:"week"`
	Peak      int            `json:"peak"`
	Shared    int64          `json:"shared"` // MB
	Hellos    []hello        `json:"hellos"`
}
type hello struct {
	CC   string `json:"cc"`
	Area string `json:"area"`
	Ago  int64  `json:"ago"` // seconds
}

// users asks the counter about everyone. The answer is kept for a few seconds.
func (o *Online) users() usersView {
	o.mapMu.Lock()
	defer o.mapMu.Unlock()
	if time.Since(o.mapAt) < 10*time.Second {
		return o.lastMap
	}
	o.mapAt, o.lastMap = now(), usersView{Status: "down"}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", o.url+"/map", nil)
	if err != nil {
		return o.lastMap
	}
	req.Header.Set("User-Agent", userAgent)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return o.lastMap
	}
	defer r.Body.Close()
	var v usersView
	if r.StatusCode == 200 && json.NewDecoder(io.LimitReader(r.Body, 100000)).Decode(&v) == nil && v.Countries != nil {
		for k, n := range v.Countries {
			if !isCountry(k) || n < 1 {
				delete(v.Countries, k)
			}
		}
		for k, n := range v.Areas {
			if !isArea(k) || n < 1 {
				delete(v.Areas, k)
			}
		}
		v.Status = "ok"
		o.lastMap = v
	}
	return o.lastMap
}

// hello makes our country ripple on everyone's map.
func (o *Online) hello() error {
	_, err := o.post("/hello", 10*time.Second)
	o.mapMu.Lock()
	o.mapAt = time.Time{}
	o.mapMu.Unlock()
	return err
}
