package main

import "strings"

// Badges are earned from the lifetime totals and never lost.

var continents = [...]string{
	"AD AL AT AX BA BE BG BY CH CY CZ DE DK EE ES FI FO FR GB GG GI GR HR HU IE IM IS IT JE LI LT LU LV MC MD ME MK MT NL NO PL PT RO RS RU SE SI SJ SK SM UA VA XK",
	"AE AF AM AZ BD BH BN BT CN GE HK ID IL IN IQ IR JO JP KG KH KP KR KW KZ LA LB LK MM MN MO MV MY NP OM PH PK PS QA SA SG SY TH TJ TL TM TR TW UZ VN YE",
	"DZ AO BJ BW BF BI CV CM CF TD KM CG CD CI DJ EG GQ ER SZ ET GA GM GH GN GW KE LS LR LY MG MW ML MR MU YT MA MZ NA NE NG RE RW SH ST SN SC SL SO ZA SS SD TZ TG TN UG EH ZM ZW",
	"AG AI AW BB BL BM BQ BS BZ CA CR CU CW DM DO GD GL GP GT HN HT JM KN KY LC MF MQ MS MX NI PA PM PR SV SX TC TT US VC VG VI",
	"AR BO BR CL CO EC FK GF GY PE PY SR UY VE",
	"AS AU CK FJ FM GU KI MH MP NC NF NR NU NZ PF PG PN PW SB TK TO TV UM VU WF WS",
}

type badge struct {
	id, mark, name, text string
	need                 float64
	have                 func(*Totals) float64
}

func landsIn(l string) func(*Totals) float64 {
	return func(t *Totals) (n float64) {
		for _, c := range strings.Fields(l) {
			if _, ok := t.Lands[c]; ok {
				n++
			}
		}
		return
	}
}
func landCount(t *Totals) float64 { return float64(len(t.Lands)) }
func upBytes(t *Totals) float64   { return float64(t.Up) }

var badges = []badge{
	{"first", "1", "First contact", "Share with someone in another place", 1, landCount},
	{"ten", "10", "Globetrotter", "Share with 10 countries", 10, landCount},
	{"25", "25", "Explorer", "Share with 25 countries", 25, landCount},
	{"50", "50", "World tour", "Share with 50 countries", 50, landCount},
	{"100", "100", "Everywhere at once", "Share with 100 countries", 100, landCount},
	{"six", "6", "All six", "Share with every continent people live on", 6, func(t *Totals) (n float64) {
		for _, l := range continents {
			n += min(1, landsIn(l)(t))
		}
		return
	}},
	{"jp", "JP", "Hello, Japan", "Share with someone in Japan", 1, landsIn("JP")},
	{"down", "AU", "Down under", "Share with Australia or New Zealand", 1, func(t *Totals) float64 { return min(1, landsIn("AU NZ")(t)) }},
	{"cold", "0°", "Cold front", "Share with Iceland, Greenland, Norway or Finland", 1, func(t *Totals) float64 { return min(1, landsIn("IS GL NO FI SJ")(t)) }},
	{"island", "~", "Island life", "Share with a small island country", 1, func(t *Totals) float64 {
		return min(1, landsIn("MT MV MU SC FJ BB BS JM AG DM GD KN LC VC TT TO WS VU KI TV NR PW MH FM CV KM ST SB")(t))
	}},
	{"up10", "10G", "Good neighbour", "Upload 10 GB", 10e9, upBytes},
	{"up100", "100G", "Generous", "Upload 100 GB", 100e9, upBytes},
	{"up1000", "1T", "Pillar of the swarm", "Upload 1 TB", 1e12, upBytes},
	{"even", "1×", "Fair’s fair", "Give back everything you’ve downloaded, once you’ve passed 10 GB", 1, func(t *Totals) float64 {
		if t.Down < 10e9 {
			return min(.99, float64(t.Down)/10e9*min(1, float64(t.Up)/float64(max(1, t.Down))))
		}
		return min(1, float64(t.Up)/float64(t.Down))
	}},
	{"done", "✓10", "Collector", "Finish 10 torrents", 10, func(t *Totals) float64 { return float64(t.Done) }},
	{"week", "7d", "Every day", "Upload something 7 days in a row", 7, func(t *Totals) (n float64) {
		d := now()
		if t.Days[d.Format("2006-01-02")][1] == 0 {
			d = d.AddDate(0, 0, -1) // today isn't over yet
		}
		for ; t.Days[d.Format("2006-01-02")][1] > 0; d = d.AddDate(0, 0, -1) {
			n++
		}
		return
	}},
}

// checkBadges notes any that have just been earned. The first time, ones that
// were earned long ago are given without a fuss.
func (e *Engine) checkBadges() {
	t := e.stats.copy()
	quiet := t.Badges == nil
	got := map[string]int64{}
	var news []string
	for _, b := range badges {
		if _, ok := t.Badges[b.id]; !ok && b.have(&t) >= b.need {
			got[b.id] = now().Unix()
			news = append(news, b.name)
		}
	}
	if !quiet && len(got) == 0 {
		return
	}
	e.stats.mu.Lock()
	if e.stats.t.Badges == nil {
		e.stats.t.Badges = map[string]int64{}
	}
	for k, v := range got {
		e.stats.t.Badges[k] = v
	}
	e.stats.mu.Unlock()
	e.dirty.Store(true)
	if !quiet {
		e.say("New badge: " + strings.Join(news, " and ") + ". See it on the World Map.")
	}
}

type badgeView struct {
	Mark string  `json:"mark"`
	Name string  `json:"name"`
	Text string  `json:"text"`
	At   int64   `json:"at"` // 0 until it's earned
	Part float64 `json:"part"`
}

func (e *Engine) badgeList() []badgeView {
	t := e.stats.copy()
	out := []badgeView{}
	for _, b := range badges {
		v := badgeView{b.mark, b.name, b.text, t.Badges[b.id], max(0, min(1, b.have(&t)/b.need))}
		if v.At > 0 {
			v.Part = 1
		}
		out = append(out, v)
	}
	return out
}
