package main

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// Longer history: totals for each month are kept for good, days for over a year.

type Month struct {
	Down, Up int64
	Done     int
}

// Rec is the best of one year.
type Rec struct {
	Down, Up float64 // fastest, bytes a second
	Day      string  // the biggest day
	DayBytes int64
	Run      int // most days in a row with something uploaded
}

const daysKept = 400

func dayKey(t time.Time) string { return t.Format("2006-01-02") }

// catchUp works out what earlier versions didn't keep, from what they did.
func (s *Stats) catchUp() {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := &s.t
	if t.Months == nil {
		t.Months = map[string]Month{}
		for k, v := range t.Days {
			m := t.Months[k[:7]]
			m.Down += v[0]
			m.Up += v[1]
			t.Months[k[:7]] = m
		}
	}
	if t.LandYears == nil {
		t.LandYears = map[string]map[string]int64{}
		for c, l := range t.Lands {
			y := time.Unix(l.First, 0).Format("2006")
			if t.LandYears[y] == nil {
				t.LandYears[y] = map[string]int64{}
			}
			t.LandYears[y][c] += l.Down + l.Up
		}
	}
	if t.Recs == nil {
		t.Recs = map[string]Rec{}
		for k := range t.Days {
			t.best(k)
		}
	}
}

// best updates the records with day k. mu is held.
func (t *Totals) best(k string) {
	if t.Recs == nil {
		t.Recs = map[string]Rec{}
	}
	r := t.Recs[k[:4]]
	if n := t.Days[k][0] + t.Days[k][1]; n > r.DayBytes {
		r.Day, r.DayBytes = k, n
	}
	r.Run = max(r.Run, t.run(k))
	t.Recs[k[:4]] = r
}

// run counts the days in a row, up to and including k, with an upload.
func (t *Totals) run(k string) (n int) {
	d, err := time.ParseInLocation("2006-01-02", k, time.Local)
	if err != nil {
		return 0
	}
	for d = d.Add(12 * time.Hour); t.Days[dayKey(d)][1] > 0; d = d.AddDate(0, 0, -1) {
		n++
	}
	return
}

// record notes a speed, and looks at how today is going.
func (s *Stats) record(down, up float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := dayKey(now())
	s.t.best(k)
	r := s.t.Recs[k[:4]]
	r.Down, r.Up = max(r.Down, down), max(r.Up, up)
	s.t.Recs[k[:4]] = r
}

// view gives the totals, and a chart of the last week, month, year or all time.
func (s *Stats) view(at time.Time, span string) map[string]any {
	t := s.copy()
	bars := []dayView{}
	unit := "day"
	day := func(back int) string {
		return dayKey(time.Date(at.Year(), at.Month(), at.Day()-back, 12, 0, 0, 0, at.Location()))
	}
	months := func(n int) {
		for i := n - 1; i >= 0; i-- {
			k := time.Date(at.Year(), at.Month()-time.Month(i), 1, 12, 0, 0, 0, at.Location()).Format("2006-01")
			bars = append(bars, dayView{k, t.Months[k].Down, t.Months[k].Up})
		}
	}
	switch span {
	case "week":
		for i := 6; i >= 0; i-- {
			bars = append(bars, dayView{day(i), t.Days[day(i)][0], t.Days[day(i)][1]})
		}
	case "year":
		unit = "month"
		months(12)
	case "all":
		first := at.Format("2006-01")
		for k := range t.Months {
			first = min(first, k)
		}
		y, _ := strconv.Atoi(first[:4])
		m, _ := strconv.Atoi(first[5:])
		n := (at.Year()-y)*12 + int(at.Month()) - m + 1
		if n <= 24 {
			unit = "month"
			months(max(n, 6))
			break
		}
		unit = "year"
		for ; y <= at.Year(); y++ {
			v := dayView{Day: strconv.Itoa(y)}
			for k, m := range t.Months {
				if strings.HasPrefix(k, v.Day) {
					v.Down += m.Down
					v.Up += m.Up
				}
			}
			bars = append(bars, v)
		}
	default:
		for i := 29; i >= 0; i-- {
			bars = append(bars, dayView{day(i), t.Days[day(i)][0], t.Days[day(i)][1]})
		}
	}
	var r Rec
	for _, x := range t.Recs {
		r.Down, r.Up, r.Run = max(r.Down, x.Down), max(r.Up, x.Up), max(r.Run, x.Run)
		if x.DayBytes > r.DayBytes {
			r.Day, r.DayBytes = x.Day, x.DayBytes
		}
	}
	run := t.run(day(0))
	if run == 0 {
		run = t.run(day(1)) // today isn't over yet
	}
	return map[string]any{"down": t.Down, "up": t.Up, "done": t.Done, "since": t.Since.Unix(), "bars": bars, "unit": unit, "years": t.years(at),
		"best": map[string]any{"down": r.Down, "up": r.Up, "day": r.Day, "bytes": r.DayBytes, "run": r.Run, "now": run}}
}

// years lists the years there's something to look back on, newest first.
func (t *Totals) years(at time.Time) []int {
	has := map[int]bool{}
	for k, m := range t.Months {
		if y, err := strconv.Atoi(k[:4]); err == nil && m.Down+m.Up > 0 {
			has[y] = true
		}
	}
	if t.Down+t.Up > 0 {
		has[t.Since.Year()] = true
	}
	l := []int{}
	for y := range has {
		if y <= at.Year() {
			l = append(l, y)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(l)))
	return l
}

// year sums up one year.
func (s *Stats) year(y int) map[string]any {
	t := s.copy()
	key := strconv.Itoa(y)
	var in, other Month
	for k, m := range t.Months {
		x := &other
		if strings.HasPrefix(k, key) {
			x = &in
		}
		x.Down += m.Down
		x.Up += m.Up
		x.Done += m.Done
	}
	if t.Since.Year() == y { // includes what was shared before months were kept
		in = Month{t.Down - other.Down, t.Up - other.Up, t.Done - other.Done}
	}
	lands := []string{}
	for c := range t.LandYears[key] {
		lands = append(lands, c)
	}
	sort.Slice(lands, func(i, j int) bool {
		a, b := t.LandYears[key][lands[i]], t.LandYears[key][lands[j]]
		return a > b || a == b && lands[i] < lands[j]
	})
	r := t.Recs[key]
	return map[string]any{"year": y, "down": in.Down, "up": in.Up, "done": in.Done, "lands": lands, "fastest": max(r.Down, r.Up), "day": r.Day, "bytes": r.DayBytes, "run": r.Run}
}
