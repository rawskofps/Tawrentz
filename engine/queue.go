package main

import (
	"sort"
	"time"
)

const queueDefault = 3

func (s *Settings) slots() int {
	switch {
	case s.Queue == 0:
		return queueDefault
	case s.Queue < 0:
		return 1 << 30
	}
	return s.Queue
}

// request asks for t to run; it starts when there's a free slot.
func (t *Torrent) request() {
	t.mu.Lock()
	if t.cancel == nil && !t.removed {
		t.paused, t.queued, t.err = false, true, ""
	}
	t.mu.Unlock()
	t.e.schedule(false)
}

// stalled is true for a download that has been getting nowhere, which
// shouldn't keep others waiting.
func (t *Torrent) stalled(now time.Time) bool { return now.Sub(t.lastFast) > 90*time.Second }

// schedule starts waiting torrents in the queue's order. With enforce set it also
// puts the last downloads back in line if more are running than allowed, or if
// others are ahead of them.
func (e *Engine) schedule(enforce bool) {
	e.schedMu.Lock()
	defer e.schedMu.Unlock()
	e.mu.Lock()
	slots := e.set.slots()
	e.mu.Unlock()
	l := e.list()
	if e.hold.Load() != 0 { // everything waits
		for _, t := range l {
			t.mu.Lock()
			if t.cancel != nil {
				t.stopLocked()
				t.paused, t.queued = false, true
			}
			t.mu.Unlock()
		}
		return
	}
	sort.SliceStable(l, func(i, j int) bool { return l[i].order.Load() < l[j].order.Load() })
	now := time.Now()
	var start, wait, running []*Torrent
	used := 0
	for _, t := range l {
		t.mu.Lock()
		done := t.complete()
		switch {
		case t.cancel != nil && !done && !t.checking:
			if !t.force {
				running = append(running, t)
				if !t.stalled(now) && !t.choosing {
					used++
				}
			}
		case t.cancel == nil && t.queued && !t.checking && !t.choosing:
			if done || t.force {
				start = append(start, t)
			} else {
				wait = append(wait, t)
			}
		}
		t.mu.Unlock()
	}
	if enforce {
		// Whoever is first in line goes first, even if others are under way.
		ahead := 0
		for _, t := range wait {
			for _, r := range running {
				if r.order.Load() > t.order.Load() {
					ahead++
					break
				}
			}
		}
		for ahead > 0 && len(running) > max(0, slots-ahead) {
			t := running[len(running)-1]
			first := false
			for _, w := range wait {
				first = first || w.order.Load() < t.order.Load()
			}
			if !first {
				break
			}
			running = running[:len(running)-1]
			wait = append(wait, t)
			t.mu.Lock()
			if t.cancel != nil {
				t.stopLocked()
				t.paused, t.queued = false, true
			}
			t.mu.Unlock()
		}
		sort.SliceStable(wait, func(i, j int) bool { return wait[i].order.Load() < wait[j].order.Load() })
		for len(running) > slots {
			t := running[len(running)-1]
			running = running[:len(running)-1]
			t.mu.Lock()
			if t.cancel != nil {
				t.stopLocked()
				t.paused, t.queued = false, true
			}
			t.mu.Unlock()
		}
		used = min(used, len(running))
	}
	for _, t := range wait {
		if used >= slots {
			break
		}
		used++
		start = append(start, t)
	}
	for _, t := range start {
		t.mu.Lock()
		still := t.queued // it may have been paused just now
		t.mu.Unlock()
		if still {
			t.start()
		}
	}
}
