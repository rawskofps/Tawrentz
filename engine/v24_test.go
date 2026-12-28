package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAreas(t *testing.T) {
	for s, ok := range map[string]bool{"GB-SCT": true, "US-FL": true, "ES-~ES": false, "GB": false, "GB-": false, "gb-sct": false, "GB-SCOT": false, "FR-20R": true, "": false} {
		if isArea(s) != ok {
			t.Fatal(s)
		}
	}
	e, _, _ := mk(t)
	defer kill(e)
	_, took := e.checkIn()
	took()
	if q, _ := e.checkIn(); q != "" {
		t.Fatal("sent an area without being asked", q)
	}
	e.set.Area = "off"
	if q, _ := e.checkIn(); q != "" {
		t.Fatal(q)
	}
	e.set.Area = "on"
	if q, _ := e.checkIn(); q != "?a=1" {
		t.Fatal(q)
	}
	var mu sync.Mutex
	last, area := "", "GB-SCT"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/map" {
			fmt.Fprint(w, `{"v":3,"countries":{"GB":5},"areas":{"GB-SCT":2,"bad":1,"GB-WLS":0},"hellos":[{"cc":"GB","area":"GB-SCT","ago":3}]}`)
			return
		}
		last = r.URL.RawQuery
		json.NewEncoder(w).Encode(map[string]any{"online": 1, "v": 3, "area": area})
	}))
	defer s.Close()
	o := newOnline()
	o.url, o.gap, o.report = s.URL, 30*time.Millisecond, e.checkIn
	go o.run(func() bool { return false })
	until(t, "told where we are", 5, func() bool { return o.where() == "GB-SCT" })
	mu.Lock()
	if !strings.Contains(last, "a=1") {
		t.Fatal(last)
	}
	area = "<b>"
	mu.Unlock()
	until(t, "nonsense ignored", 5, func() bool { return o.where() == "" })
	if v := o.users(); v.V != 3 || len(v.Areas) != 1 || v.Areas["GB-SCT"] != 2 || v.Hellos[0].Area != "GB-SCT" {
		t.Fatal(v)
	}
}
