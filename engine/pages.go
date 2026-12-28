package main

import (
	"errors"
	"net/netip"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ---- what a torrent is, for its icon

var kinds = map[string]string{}

func init() {
	for k, l := range map[string]string{
		"film":     "mp4 mkv avi mov m4v webm wmv mpg mpeg ts m2ts vob flv ogv",
		"music":    "mp3 flac m4a m4b aac ogg opus wav wma aiff alac ape",
		"game":     "nes sfc smc gb gbc gba nds 3ds cia n64 z64 gcm wbfs nsp xci chd cue",
		"software": "iso dmg exe msi pkg deb rpm appimage apk ipa img app",
		"book":     "pdf epub mobi azw3 cbz cbr djvu txt docx",
		"picture":  "jpg jpeg png gif webp tif tiff heic psd raw svg",
		"archive":  "zip rar 7z tar gz xz bz2 zst tgz",
	} {
		for _, x := range strings.Fields(l) {
			kinds["."+x] = k
		}
	}
}

// kind is what most of the torrent is, by size.
func (in *Info) kind() string {
	by := map[string]int64{}
	for i := range in.Files {
		if !in.Files[i].Pad {
			by[kinds[strings.ToLower(path.Ext(in.fileName(i)))]] += in.Files[i].Length + 1
		}
	}
	best := ""
	for _, k := range []string{"film", "music", "game", "software", "book", "picture", "archive", ""} {
		if by[k] > by[best] {
			best = k
		}
	}
	return best
}

// ---- opening finished files

// Files that open in a viewer or player. Anything else, such as a program, is
// only pointed out, so a click here can never run something from a torrent.
var viewable = map[string]bool{".pdf": true, ".epub": true, ".txt": true, ".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".heic": true}

var packageName = regexp.MustCompile(`\.[A-Za-z]+$`) // a folder like Thing.app may be a program

// openIt opens t's file, or its folder. opened is false if it was only shown.
func (t *Torrent) openIt() (opened bool, err error) {
	t.mu.Lock()
	in, st := t.info, t.st
	one := -1
	if in != nil {
		for i := range in.Files {
			if in.Files[i].Pad || i < len(t.skip) && t.skip[i] {
				continue
			}
			if one >= 0 {
				one = -2
				break
			}
			one = i
		}
	}
	ok := t.complete()
	t.mu.Unlock()
	if st == nil || !ok {
		return false, errors.New("This torrent hasn’t finished yet.")
	}
	if !st.exists() {
		return false, errors.New(missingFiles)
	}
	if one >= 0 {
		ext := strings.ToLower(path.Ext(in.fileName(one)))
		p := filepath.Join(st.dir, st.rel(&in.Files[one]))
		if viewable[ext] || in.media(one) != "" && ext != ".ts" {
			return true, reveal(p, false)
		}
		return false, reveal(p, true)
	}
	top := st.top()
	if packageName.MatchString(filepath.Base(top)) {
		return false, reveal(top, true)
	}
	return true, reveal(top, false)
}

// ---- the queue's order

// reorder puts the listed torrents in the given order, in the places that they
// hold between them now, and gives the first ones their turn.
func (e *Engine) reorder(hashes []string) {
	l := e.list()
	sort.SliceStable(l, func(i, j int) bool { return l[i].order.Load() < l[j].order.Load() })
	by := map[string]*Torrent{}
	for _, t := range l {
		by[t.hex()] = t
	}
	var want []*Torrent
	in := map[*Torrent]bool{}
	for _, h := range hashes {
		if t := by[h]; t != nil && !in[t] {
			in[t] = true
			want = append(want, t)
		}
	}
	for i, t := range l {
		if in[t] {
			l[i], want = want[0], want[1:]
		}
	}
	for i, t := range l {
		t.order.Store(int64(i) + 1) // new ones are numbered by the clock, so they go last
	}
	e.schedule(true)
}

// ---- room on the disk

// room stops a download that can't fit. Resuming it means trying anyway.
func (t *Torrent) room() { // holds mu
	if t.info == nil || t.checking || t.choosing || t.roomy || t.cancel == nil || t.complete() {
		return
	}
	need := t.needBytes - t.gotBytes
	if free, ok := diskFree(t.dir); ok && free < need {
		go t.fail("Not enough space: this needs " + bytesText(need) + " and there’s " + bytesText(free) + " free. Make room, or press Resume to try anyway.")
	}
}

func bytesText(n int64) string {
	f, u := float64(n), 0
	for f >= 999.5 && u < 4 {
		f /= 1000
		u++
	}
	unit := []string{"bytes", "KB", "MB", "GB", "TB"}[u]
	if u < 2 || f >= 100 {
		return itoa(int(f+.5)) + " " + unit
	}
	x := int(f*10 + .5)
	return itoa(x/10) + "." + itoa(x%10) + " " + unit
}

// ---- torrents that need more people

// rare is true when hardly anyone else seems to have all of t.
func (t *Torrent) rare() bool { // holds mu
	if t.cancel == nil || t.checking || !t.complete() {
		return false
	}
	known, others := len(t.peers) > 0, 0
	for _, i := range t.track {
		if i.seeds >= 0 {
			known = true
			others = max(others, i.seeds-1) // it counts us too
		}
	}
	n := 0
	for _, i := range t.addrs {
		if i.seed {
			n++
		}
	}
	return known && max(others, n) <= 1
}

// ---- people who are blocked

type Blocked struct {
	IP  string `json:"ip"`
	CC  string `json:"cc"`
	App string `json:"app"`
	At  int64  `json:"at"`
}

// blockKey is the address, or for IPv6 the network, as those addresses change.
func blockKey(a netip.Addr) netip.Prefix {
	a = a.Unmap().WithZone("")
	n := 32
	if !a.Is4() {
		n = 64
	}
	p, _ := a.Prefix(n)
	return p
}

func (e *Engine) isBlocked(a netip.Addr) bool {
	m := e.blocked.Load()
	return m != nil && (*m)[blockKey(a)]
}

func (e *Engine) setBlocked() { // e.mu is held
	m := map[netip.Prefix]bool{}
	for _, b := range e.set.Blocked {
		if a, err := netip.ParseAddr(b.IP); err == nil {
			m[blockKey(a)] = true
		}
	}
	e.blocked.Store(&m)
}

func (e *Engine) block(b Blocked, on bool) error {
	a, err := netip.ParseAddr(b.IP)
	if err != nil {
		return errors.New("That isn’t an address.")
	}
	k := blockKey(a)
	e.mu.Lock()
	var l []Blocked
	for _, x := range e.set.Blocked {
		if y, err := netip.ParseAddr(x.IP); err == nil && blockKey(y) != k {
			l = append(l, x)
		}
	}
	if on {
		if len(l) >= 1000 {
			e.mu.Unlock()
			return errors.New("That’s the most people you can block.")
		}
		if !isCountry(b.CC) {
			b.CC = ""
		}
		l = append(l, Blocked{a.String(), b.CC, cleanClient(b.App), now().Unix()})
	}
	e.set.Blocked = l
	e.setBlocked()
	e.mu.Unlock()
	if on {
		for _, t := range e.list() {
			t.mu.Lock()
			for p := range t.peers {
				if blockKey(p.remote) == k {
					p.close()
				}
			}
			t.mu.Unlock()
		}
	}
	return nil
}

// ---- speed of everything together

// meter runs once a second: it keeps five minutes of speeds for the graph, and
// the fastest five-second average for the records.
func (e *Engine) meter(tick int) {
	var d, u float64
	for _, t := range e.list() {
		t.mu.Lock()
		d += t.dRate
		u += t.uRate
		t.mu.Unlock()
	}
	e.speedMu.Lock()
	e.last5[tick%5] = [2]float64{d, u}
	if tick%speedEvery == 0 {
		e.speeds = append(e.speeds, [2]float64{d, u})
		if len(e.speeds) > speedKeep {
			e.speeds = append([][2]float64{}, e.speeds[len(e.speeds)-speedKeep:]...)
		}
	}
	d, u = 0, 0
	for _, x := range e.last5 {
		d += x[0] / 5
		u += x[1] / 5
	}
	e.speedMu.Unlock()
	if tick >= 5 && tick%5 == 0 {
		e.stats.record(d, u)
	}
}
