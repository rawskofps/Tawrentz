package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// The online count: each open copy checks in with a random code that is new
// every time the app starts, and is told how many copies are open. Nothing
// about the person or their torrents is sent. The counter notes which country
// each copy is in, as Cloudflare reports it, and the state or region too if the
// person chose to show that. Nothing more precise is ever kept. Check-ins
// also say if they are the first of the day and week, so people can be counted
// without telling them apart.
var (
	onlineURL   = "https://tawrentz-online.xcyhmknxhd.workers.dev"
	onlineEvery = 5 * time.Minute
)

type Online struct {
	mu   sync.Mutex
	id   string
	url  string
	gap  time.Duration
	on   bool   // the counter knows about us
	n    int    // 0 when unknown, which hides the dot
	area string // our own state or region, as the counter sees it
	wake chan struct{}

	report  func() (query string, took func()) // what to add to a check-in
	mapMu   sync.Mutex
	mapAt   time.Time
	lastMap usersView
}

func newOnline() *Online {
	var b [16]byte
	rand.Read(b[:])
	return &Online{url: onlineURL, gap: onlineEvery, id: hex.EncodeToString(b[:]), wake: make(chan struct{}, 1)}
}

type pong struct {
	Online, V int
	Area      string
}

func (o *Online) post(path string, limit time.Duration) (v pong, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", o.url+path, strings.NewReader(o.id))
	if err != nil {
		return v, err
	}
	req.Header.Set("User-Agent", userAgent)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return v, err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 || json.NewDecoder(io.LimitReader(r.Body, 1000)).Decode(&v) != nil {
		return v, errors.New("counter unavailable")
	}
	return v, nil
}

// run checks in while the setting is on, and signs off when it is turned off.
func (o *Online) run(hidden func() bool) {
	for {
		if hidden() {
			o.bye(5 * time.Second)
		} else {
			q, took := "", func() {}
			if o.report != nil {
				q, took = o.report()
			}
			v, err := o.post("/ping"+q, 20*time.Second)
			if err == nil && v.V >= 2 {
				took()
			}
			o.mu.Lock()
			if err != nil {
				o.n = 0
			} else {
				o.n, o.on = max(1, v.Online), true // the count can lag a moment behind us
				if o.area = ""; isArea(v.Area) {
					o.area = v.Area
				}
			}
			o.mu.Unlock()
		}
		select {
		case <-time.After(o.gap):
		case <-o.wake:
		}
	}
}

func (o *Online) changed() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

func (o *Online) bye(limit time.Duration) {
	o.mu.Lock()
	was := o.on
	o.on, o.n = false, 0
	o.mu.Unlock()
	if was {
		o.post("/bye", limit)
	}
}

func (o *Online) count() int { o.mu.Lock(); defer o.mu.Unlock(); return o.n }

// where is our own state or region, such as GB-SCT, or empty if it isn't known.
func (o *Online) where() string { o.mu.Lock(); defer o.mu.Unlock(); return o.area }

// checkIn says what a check-in adds: whether this is the first today and this
// week, and how much has been uploaded if the person joined the shared total.
func (e *Engine) checkIn() (string, func()) {
	e.mu.Lock()
	pool, area := e.set.Pool, e.set.Area == "on"
	e.mu.Unlock()
	u := now().UTC()
	y, w := u.ISOWeek()
	day, week := u.Format("2006-01-02"), fmt.Sprintf("%d-%02d", y, w)
	s := &e.stats
	s.mu.Lock()
	defer s.mu.Unlock()
	var q []string
	if s.t.Seen != day {
		q = append(q, "d=1")
	}
	if s.t.SeenWeek != week {
		q = append(q, "w=1")
	}
	if area {
		q = append(q, "a=1")
	}
	mb := int64(0)
	if pool {
		if mb = min(400000, (s.t.Up-s.t.Pooled)/1e6); mb > 0 {
			q = append(q, fmt.Sprint("s=", mb))
		}
	}
	took := func() {
		s.mu.Lock()
		s.t.Seen, s.t.SeenWeek = day, week
		s.t.Pooled += max(0, mb) * 1e6
		s.mu.Unlock()
		e.dirty.Store(true)
	}
	if len(q) == 0 {
		return "", took
	}
	return "?" + strings.Join(q, "&"), took
}
