package main

import (
	"sync"
	"time"
)

// The map's live feed: what is moving, and to or from which country. It never
// says who, or which torrent, so it is safe to show on a stream.

type feedItem struct {
	ID   int64  `json:"id"`
	Ago  int64  `json:"ago"`  // seconds; worked out when asked for
	Kind string `json:"kind"` // new (a country for the first time), join, sent, got
	CC   string `json:"cc"`
	N    int64  `json:"n"` // bytes, or people for join
	at   time.Time
}

type landMove struct {
	cc string
	up bool
}

type Feed struct {
	mu    sync.Mutex
	id    int64
	items []feedItem
	moved map[landMove]int64
	joins map[string]int64
	fresh []string
	turn  bool
}

const (
	feedKeep = 30
	feedMin  = 256 << 10 // smaller amounts wait until there's more
	tripMin  = 256 << 10 // sent to one person before it counts as a delivery
)

func (f *Feed) note(cc string, down, up int64, joined, first bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.moved == nil {
		f.moved, f.joins = map[landMove]int64{}, map[string]int64{}
	}
	if down > 0 {
		f.moved[landMove{cc, false}] += down
	}
	if up > 0 {
		f.moved[landMove{cc, true}] += up
	}
	if joined {
		f.joins[cc]++
	}
	if first {
		f.fresh = append(f.fresh, cc)
	}
}

func (f *Feed) push(kind, cc string, n int64) {
	f.id++
	f.items = append(f.items, feedItem{ID: f.id, Kind: kind, CC: cc, N: n, at: now()})
	if len(f.items) > feedKeep {
		f.items = append([]feedItem{}, f.items[len(f.items)-feedKeep:]...)
	}
}

// flush says one thing at a time, the most interesting first.
func (f *Feed) flush() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.fresh) > 0 {
		f.push("new", f.fresh[0], 0)
		f.fresh = f.fresh[1:]
		return
	}
	var big landMove
	for k, n := range f.moved {
		if m := f.moved[big]; n > m || n == m && (k.cc < big.cc || big.cc == "") {
			big = k
		}
	}
	who := ""
	for cc, n := range f.joins {
		if m := f.joins[who]; n > m || n == m && (cc < who || who == "") {
			who = cc
		}
	}
	f.turn = !f.turn
	if move := f.moved[big] >= feedMin; move && (f.turn || who == "") {
		kind := "got"
		if big.up {
			kind = "sent"
		}
		f.push(kind, big.cc, f.moved[big])
		delete(f.moved, big)
	} else if who != "" {
		f.push("join", who, f.joins[who])
		delete(f.joins, who)
	}
}

func (f *Feed) list() []feedItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]feedItem, len(f.items))
	for i, x := range f.items {
		x.Ago = int64(now().Sub(x.at).Seconds())
		out[len(out)-1-i] = x // newest first
	}
	return out
}

// journey is every country one torrent has been shared with.
func (t *Torrent) journey() map[string]Land {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.landsCopy()
}

func (t *Torrent) landsCopy() map[string]Land { // holds mu
	out := map[string]Land{}
	for k, v := range t.lands {
		out[k] = v
	}
	return out
}
