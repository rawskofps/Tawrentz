package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOnline(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	var down atomic.Bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if down.Load() || len(b) != 32 {
			http.Error(w, `{"error":"x"}`, 503)
			return
		}
		if r.URL.Path == "/bye" {
			delete(seen, string(b))
		} else {
			seen[string(b)] = true
		}
		fmt.Fprintf(w, `{"online":%d}`, len(seen))
	}))
	defer s.Close()
	var hide atomic.Bool
	a, b := newOnline(), newOnline()
	a.url, b.url, a.gap, b.gap = s.URL, s.URL, 50*time.Millisecond, 50*time.Millisecond
	stop := func() bool { return hide.Load() }
	go a.run(stop)
	go b.run(func() bool { return false })
	until(t, "two online", 5, func() bool { return a.count() == 2 && b.count() == 2 })
	hide.Store(true)
	a.changed()
	until(t, "a turned off", 5, func() bool { return a.count() == 0 && b.count() == 1 })
	down.Store(true)
	until(t, "hidden while the counter is down", 5, func() bool { return b.count() == 0 })
	down.Store(false)
	until(t, "back again", 5, func() bool { return b.count() == 1 })
	b.bye(time.Second)
}
