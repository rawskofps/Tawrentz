package main

import (
	"sync"
	"time"
)

var zeroTime time.Time

func now() time.Time { return time.Now() }

// Totals are kept for as long as Tawrentz is installed, whatever is removed.
type Totals struct {
	Down, Up       int64
	Done           int
	Since          time.Time
	Days           map[string][2]int64            // by date, as 2006-01-02
	Lands          map[string]Land                // by country code
	LandDays       map[string]map[string][2]int64 // by date, then country
	Badges         map[string]int64               // when each was earned
	Seen, SeenWeek string                         // the last day and week counted as online
	Pooled         int64                          // how much of Up is in the shared total
	Months         map[string]Month               // by month, as 2006-01
	Recs           map[string]Rec                 // by year
	LandYears      map[string]map[string]int64    // by year, then country
}

type Stats struct {
	mu sync.Mutex
	t  Totals
}

func (s *Stats) add(down, up int64, done int) {
	s.mu.Lock()
	s.t.Down += down
	s.t.Up += up
	s.t.Done += done
	if s.t.Months == nil {
		s.t.Months = map[string]Month{}
	}
	mk := now().Format("2006-01")
	m := s.t.Months[mk]
	m.Down += down
	m.Up += up
	m.Done += done
	s.t.Months[mk] = m
	if down+up > 0 {
		if s.t.Days == nil {
			s.t.Days = map[string][2]int64{}
		}
		k := now().Format("2006-01-02")
		d := s.t.Days[k]
		s.t.Days[k] = [2]int64{d[0] + down, d[1] + up}
	}
	s.mu.Unlock()
}

func (s *Stats) copy() Totals {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.t
	t.Days = map[string][2]int64{}
	old, older := dayKey(now().AddDate(0, 0, -60)), dayKey(now().AddDate(0, 0, -daysKept))
	for k, v := range s.t.Days {
		if k >= older {
			t.Days[k] = v
		} else {
			delete(s.t.Days, k)
		}
	}
	t.Lands = map[string]Land{}
	for k, v := range s.t.Lands {
		t.Lands[k] = v
	}
	t.LandDays = map[string]map[string][2]int64{}
	for k, v := range s.t.LandDays {
		if k < old {
			delete(s.t.LandDays, k)
			continue
		}
		m := map[string][2]int64{}
		for c, x := range v {
			m[c] = x
		}
		t.LandDays[k] = m
	}
	t.Months, t.Recs, t.LandYears = map[string]Month{}, map[string]Rec{}, map[string]map[string]int64{}
	for k, v := range s.t.Months {
		t.Months[k] = v
	}
	for k, v := range s.t.Recs {
		t.Recs[k] = v
	}
	for k, v := range s.t.LandYears {
		t.LandYears[k] = map[string]int64{}
		for c, n := range v {
			t.LandYears[k][c] = n
		}
	}
	if s.t.Badges != nil {
		t.Badges = map[string]int64{}
		for k, v := range s.t.Badges {
			t.Badges[k] = v
		}
	}
	return t
}

type dayView struct {
	Day  string `json:"day"`
	Down int64  `json:"down"`
	Up   int64  `json:"up"`
}

// ---- the speed schedule

type Sched struct {
	On   bool  `json:"on"`
	From int   `json:"from"` // minutes after midnight
	To   int   `json:"to"`
	Days int   `json:"days"` // 0 every day, 1 weekdays, 2 weekends
	Down int64 `json:"down"` // KB/s, 0 is no limit
	Up   int64 `json:"up"`
}

func (s *Sched) tidy() {
	clamp := func(v, hi int) int { return min(hi, max(0, v)) }
	s.From, s.To, s.Days = clamp(s.From, 1439), clamp(s.To, 1439), clamp(s.Days, 2)
	s.Down, s.Up = max(0, s.Down), max(0, s.Up)
}

// active reports whether the slower hours apply. Hours that run past midnight
// belong to the day they started on.
func (s Sched) active(at time.Time) bool {
	if !s.On {
		return false
	}
	m, day := at.Hour()*60+at.Minute(), at.Weekday()
	switch {
	case s.From < s.To:
		if m < s.From || m >= s.To {
			return false
		}
	case s.From > s.To:
		if m < s.To {
			day = (day + 6) % 7
		} else if m < s.From {
			return false
		}
	}
	weekend := day == time.Saturday || day == time.Sunday
	return s.Days == 0 || s.Days == 1 && !weekend || s.Days == 2 && weekend
}

// limits applies the speed limits for this moment. e.mu is held.
func (e *Engine) limits() {
	l := [2]int64{e.set.Down, e.set.Up}
	if e.slow = e.set.Sched.active(now()); e.slow {
		l = [2]int64{e.set.Sched.Down, e.set.Sched.Up}
	}
	if e.applied == nil || *e.applied != l {
		e.applied = &l
		e.downLim.set(l[0] * 1000)
		e.upLim.set(l[1] * 1000)
	}
}
