package main

import "time"

// barText is what the menu bar or taskbar icon says: the speeds, when there are any.
func (e *Engine) barText() string {
	var d, u float64
	for _, t := range e.list() {
		t.mu.Lock()
		d += t.dRate
		u += t.uRate
		t.mu.Unlock()
	}
	s := ""
	if d >= 1000 {
		s = "↓ " + rate(d)
	}
	if u >= 1000 {
		if s != "" {
			s += "  "
		}
		s += "↑ " + rate(u)
	}
	return s
}

func rate(n float64) string {
	for _, u := range []string{"KB/s", "MB/s"} {
		if n /= 1000; n < 999.5 {
			if u == "KB/s" || n >= 100 {
				return itoa(int(n+.5)) + " " + u
			}
			t := int(n*10 + .5)
			return itoa(t/10) + "." + itoa(t%10) + " " + u
		}
	}
	t := int(n/100 + .5)
	return itoa(t/10) + "." + itoa(t%10) + " GB/s"
}

// watchBar calls show whenever the icon's text or state changes.
func (e *Engine) watchBar(show func(on bool, text string, paused bool)) {
	type st struct {
		on     bool
		text   string
		paused bool
	}
	var last *st
	for range time.Tick(2 * time.Second) {
		e.mu.Lock()
		n := st{on: !e.set.NoBar, paused: e.set.AllPaused}
		e.mu.Unlock()
		if n.on {
			n.text = e.barText()
		}
		if last == nil || *last != n {
			last = &n
			show(n.on, n.text, n.paused)
		}
	}
}
