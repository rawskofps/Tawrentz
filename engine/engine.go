package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	appVersion = "2.6"
	clientName = "Tawrentz " + appVersion
	userAgent  = "Tawrentz/" + appVersion
	maxTorrent = 32 << 20
)

var allowLocal = os.Getenv("TAWRENTZ_LOCAL") == "1" // tests only

func isClosed(err error) bool { return errors.Is(err, net.ErrClosed) }

func diskErr(err error) string {
	switch {
	case errors.Is(err, syscall.ENOSPC), isWindows && (errors.Is(err, syscall.Errno(112)) || errors.Is(err, syscall.Errno(39))):
		return "the disk is full."
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EPERM):
		return "Tawrentz doesn’t have permission to write to this folder."
	}
	return err.Error()
}

type limiter struct {
	mu   sync.Mutex
	rate float64 // bytes per second, 0 means unlimited
	next time.Time
}

func (l *limiter) set(r int64) { l.mu.Lock(); l.rate, l.next = float64(r), time.Time{}; l.mu.Unlock() }

func (l *limiter) wait(n int, done chan struct{}) bool {
	l.mu.Lock()
	if l.rate <= 0 {
		l.mu.Unlock()
		return true
	}
	now := time.Now()
	if l.next.Before(now) {
		l.next = now
	}
	d := l.next.Sub(now)
	l.next = l.next.Add(time.Duration(float64(n) / l.rate * 1e9))
	l.mu.Unlock()
	select {
	case <-time.After(d):
		return true
	case <-done:
		return false
	}
}

type Settings struct {
	Dir        string    `json:"dir"`
	Down       int64     `json:"down"` // KB/s, 0 is unlimited
	Up         int64     `json:"up"`
	Port       int       `json:"port"`
	Queue      int       `json:"queue"` // downloads at once; 0 is the default, -1 no limit
	Sleep      bool      `json:"sleep"` // let the computer sleep even while sharing
	Sched      Sched     `json:"sched"`
	Home       string    `json:"home"`      // own country on the map: a code, "" to guess, "-" to hide
	Choose     bool      `json:"choose"`    // pick files before each download
	VPN        bool      `json:"vpn"`       // only run while a VPN is on
	AllPaused  bool      `json:"allpaused"` // Pause All is on
	Cats       []Cat     `json:"cats"`
	Sort       string    `json:"sort"`    // order of the list; empty is newest first
	Compact    bool      `json:"compact"` // thinner rows
	Blocked    []Blocked `json:"blocked"`
	View       string    `json:"view"`    // list, or cards; empty is list
	Theme      string    `json:"theme"`   // colours; empty matches the computer
	NoHeat     bool      `json:"noheat"`  // the all time map lights countries up evenly
	Globe      bool      `json:"globe"`   // the map is a globe
	NoBar      bool      `json:"nobar"`   // no icon in the Mac's menu bar
	NoNight    bool      `json:"nonight"` // no night on the map
	Pool       bool      `json:"pool"`    // add uploads to the total of all Tawrentz users
	Remote     bool      `json:"remote"`  // the phone remote
	RemoteKey  string    `json:"remotekey"`
	RemotePort int       `json:"remoteport"`
	Sound      string    `json:"sound"`   // name of the completion sound, empty for the built-in one
	Goal       float64   `json:"goal"`    // stop sharing after this many times the size; 0 is never
	NoNotes    bool      `json:"nonotes"` // no notification when a torrent finishes
	NoPorts    bool      `json:"noports"` // leave the router alone
	Hidden     bool      `json:"hidden"`  // not counted as online, and no count shown
	Area       string    `json:"area"`    // show our state or region on the map: on, off, or empty until asked
	Asked      bool      `json:"asked"`   // whether we have offered to open magnet links
	Mute       bool      `json:"mute"`    // no sound when a torrent finishes
}

type Engine struct {
	mu        sync.Mutex
	torrents  map[[20]byte]*Torrent
	set       Settings
	data      string
	peerID    [20]byte
	port      int
	dht       *DHT
	geo       *Geo
	online    *Online
	stats     Stats
	slow      bool // the speed schedule is in force
	applied   *[2]int64
	cast      *Cast
	utp       *utpMux
	hold      atomic.Int32 // everything is paused; see hold.go
	no6       atomic.Bool  // stay off IPv6
	blocked   atomic.Pointer[map[netip.Prefix]bool]
	feed      Feed
	speedMu   sync.Mutex
	speeds    [][2]float64 // everything together, for the graph
	last5     [5][2]float64
	makeMu    sync.Mutex
	make      making
	remMu     sync.Mutex
	rem       *http.Server
	update    release     // a newer version, if there is one
	noTCP     atomic.Bool // tests only
	plainOff  atomic.Bool // tests only: insist on encryption
	ports     *Ports
	schedMu   sync.Mutex
	reached   atomic.Bool // someone out there has connected to us
	base      string      // address of the local page
	streamKey string
	notice    string // shown once in the window
	downLim   limiter
	upLim     limiter
	dials     atomic.Int32
	dirty     atomic.Bool
	saveMu    sync.Mutex
	ln        net.Listener
}

func (e *Engine) dialSlot() bool {
	if e.dials.Add(1) > 80 {
		e.dials.Add(-1)
		return false
	}
	return true
}
func (e *Engine) dialDone() { e.dials.Add(-1) }

type savedTorrent struct {
	Hash, Name, SaveName, Dir string
	Trackers                  []string
	Paused                    bool
	Err                       string
	Have                      string
	Added, Completed          time.Time
	Down, Up                  int64
	Keep, GoalMet             bool
	Skip                      []int
	Ask, Counted              bool
	Cat                       string
	Order                     int64
	Lands                     map[string]Land
	Quiet                     bool
}
type savedState struct {
	Settings Settings
	Nodes    []string
	Torrents []savedTorrent
	Totals   *Totals
}

func newEngine(data, defDir string, boot []string) (*Engine, error) {
	if err := os.MkdirAll(filepath.Join(data, "torrents"), 0o700); err != nil {
		return nil, err
	}
	e := &Engine{torrents: map[[20]byte]*Torrent{}, data: data, geo: newGeo(data), online: newOnline(), ports: &Ports{wake: make(chan struct{}, 1)}, cast: &Cast{tvs: map[string]tv{}}}
	copy(e.peerID[:], "-TZ1000-")
	rand.Read(e.peerID[8:])
	var s savedState
	if b, err := os.ReadFile(e.stateFile()); err == nil {
		if json.Unmarshal(b, &s) != nil {
			os.Rename(e.stateFile(), e.stateFile()+".damaged")
			s = savedState{}
		}
	}
	e.set = s.Settings
	if e.set.Dir == "" {
		e.set.Dir = defDir
	}
	if e.set.Port == 0 {
		var b [2]byte
		rand.Read(b[:])
		e.set.Port = 49160 + (int(b[0])<<8|int(b[1]))%16000
	}
	e.limits()
	var uc *net.UDPConn
	for _, p := range []int{e.set.Port, 0, 0, 0} {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", p))
		if err != nil {
			continue
		}
		port := ln.Addr().(*net.TCPAddr).Port
		uc, err = net.ListenUDP("udp4", &net.UDPAddr{Port: port})
		if err != nil {
			ln.Close()
			continue
		}
		e.ln, e.port = ln, port
		break
	}
	if e.ln == nil {
		return nil, errors.New("couldn't open a network port")
	}
	e.utp = newUTP(uc)
	e.utp.accept = e.incoming
	e.dht = newDHT(uc, e.utp, e.pubPort, s.Nodes, boot)
	go e.accept()
	for _, st := range s.Torrents {
		e.restore(st)
	}
	if s.Totals != nil {
		e.stats.t = *s.Totals
	} else { // new, or updated from a version that didn't keep count
		e.stats.t.Since = now()
		for _, t := range e.torrents {
			e.stats.t.Down += t.downloaded
			e.stats.t.Up += t.uploaded
			if t.downloaded > 0 && !t.completed.IsZero() {
				e.stats.t.Done++
			}
			if t.added.Before(e.stats.t.Since) {
				e.stats.t.Since = t.added
			}
		}
	}
	e.stats.catchUp()
	e.mu.Lock()
	e.setBlocked()
	e.mu.Unlock()
	e.checkVPN()
	e.schedule(false)
	go func() {
		n := 0
		for range time.Tick(time.Second) {
			e.checkVPN()
			e.schedule(false)
			e.meter(n)
			if n%3 == 0 {
				e.feed.flush()
			}
			if n++; n%10 == 0 {
				e.mu.Lock()
				e.limits()
				goal := e.set.Goal
				e.mu.Unlock()
				e.checkBadges()
				e.checkLost(n)
				for _, t := range e.list() {
					t.recover()
					t.checkGoal(goal)
				}
			}
		}
	}()
	go func() {
		for range time.Tick(10 * time.Second) {
			if e.dirty.Swap(false) || e.busy() {
				e.save()
			}
		}
	}()
	return e, nil
}

func (e *Engine) busy() bool {
	for _, t := range e.list() {
		t.mu.Lock()
		b := t.dRate+t.uRate > 0
		t.mu.Unlock()
		if b {
			return true
		}
	}
	return false
}

func (e *Engine) stateFile() string { return filepath.Join(e.data, "state.json") }
func (e *Engine) infoFile(h [20]byte) string {
	return filepath.Join(e.data, "torrents", hex.EncodeToString(h[:])+".info")
}
func (e *Engine) saveInfo(h [20]byte, raw []byte) { writeFile(e.infoFile(h), raw) }

func writeFile(p string, b []byte) error {
	if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

func (e *Engine) list() []*Torrent {
	e.mu.Lock()
	defer e.mu.Unlock()
	l := make([]*Torrent, 0, len(e.torrents))
	for _, t := range e.torrents {
		l = append(l, t)
	}
	sort.Slice(l, func(i, j int) bool { return l[i].added.After(l[j].added) })
	return l
}

func (e *Engine) save() {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	tot := e.stats.copy()
	s := savedState{Nodes: e.dht.saved(), Totals: &tot}
	e.mu.Lock()
	s.Settings = e.set
	e.mu.Unlock()
	for _, t := range e.list() {
		t.mu.Lock()
		s.Torrents = append(s.Torrents, savedTorrent{Hash: t.hex(), Name: t.name, SaveName: t.saveName, Dir: t.dir, Trackers: t.trackers,
			Paused: t.paused, Err: t.err, Have: base64.StdEncoding.EncodeToString(t.bitfield()), Added: t.added, Completed: t.completed, Down: t.downloaded, Up: t.uploaded, Keep: t.keep, GoalMet: t.goalMet, Ask: t.askFirst, Counted: t.counted, Cat: t.cat, Order: t.order.Load(), Lands: t.landsCopy(), Quiet: t.quiet})
		for i, x := range t.skip {
			if x {
				l := &s.Torrents[len(s.Torrents)-1]
				l.Skip = append(l.Skip, i)
			}
		}
		if t.checking { // an unfinished check must be redone
			s.Torrents[len(s.Torrents)-1].Have = ""
		}
		t.mu.Unlock()
	}
	b, _ := json.MarshalIndent(s, "", " ")
	writeFile(e.stateFile(), b)
}

func (e *Engine) newTorrent(h [20]byte, name, dir string) *Torrent {
	t := &Torrent{e: e, hash: h, name: name, dir: dir, trErr: map[string]string{}, track: map[string]*trackInfo{}, active: map[int]*pieceState{},
		peers: map[*Peer]bool{}, addrs: map[netip.AddrPort]*addrInfo{}, added: time.Now(), kick: make(chan string, 64), paused: true}
	t.order.Store(t.added.UnixMilli())
	return t
}

func (e *Engine) restore(s savedTorrent) {
	b, err := hex.DecodeString(s.Hash)
	if err != nil || len(b) != 20 {
		return
	}
	t := e.newTorrent([20]byte(b), s.Name, s.Dir)
	t.trackers, t.added, t.completed, t.downloaded, t.uploaded, t.err = s.Trackers, s.Added, s.Completed, s.Down, s.Up, s.Err
	t.cat, t.lands, t.quiet = s.Cat, s.Lands, s.Quiet
	if t.order.Store(s.Order); s.Order == 0 && !s.Added.IsZero() {
		t.order.Store(s.Added.UnixMilli())
	}
	t.counted = s.Counted || !s.Completed.IsZero()
	t.keep, t.goalMet, t.askFirst = s.Keep, s.GoalMet, s.Ask
	e.torrents[t.hash] = t
	if raw, err := os.ReadFile(e.infoFile(t.hash)); err == nil {
		if in, err := parseInfo(raw); err == nil {
			t.saveName = s.SaveName
			t.skip = make([]bool, len(in.Files))
			for _, i := range s.Skip {
				if i >= 0 && i < len(t.skip) {
					t.skip[i] = true
				}
			}
			t.setInfo(raw, in)
			bits, _ := base64.StdEncoding.DecodeString(s.Have)
			if len(bits) == (in.N()+7)/8 {
				have := make([]bool, in.N())
				for i := range have {
					have[i] = bits[i/8]&(0x80>>(i%8)) != 0
				}
				t.have = have
				for i, h := range have {
					if h {
						t.nHave++
						t.done += in.Size(i)
					}
				}
				t.recount()
				t.choosing = s.Ask && !t.complete()
				if t.st.intact(have) {
					if t.err == missingFiles {
						t.err = ""
					}
				} else {
					t.err = missingFiles
				}
			} else {
				t.checking = true
				go t.check(s.SaveName == "")
			}
		}
	}
	if !s.Paused && t.err == "" {
		t.paused, t.queued = false, true
	}
}

func (e *Engine) pathTaken(me *Torrent, p string) bool {
	for _, t := range e.list() {
		if t == me {
			continue
		}
		t.mu.Lock()
		same := t.st != nil && strings.EqualFold(t.st.top(), p)
		t.mu.Unlock()
		if same {
			return true
		}
	}
	return false
}

var errDup = errors.New("That torrent is already in your list.")

func (e *Engine) add(src *Source) (*Torrent, error) {
	e.mu.Lock()
	if t := e.torrents[src.Hash]; t != nil {
		e.mu.Unlock()
		return t, errDup
	}
	dir, known := e.catDir(src.Cat)
	t := e.newTorrent(src.Hash, src.Name, dir)
	if known {
		t.cat = src.Cat
	}
	t.trackers = src.Trackers
	t.askFirst = e.set.Choose
	for _, p := range src.Peers {
		if a, err := netip.ParseAddrPort(p); err == nil {
			t.addPeers([]netip.AddrPort{a}, true)
		}
	}
	if src.Info != nil {
		t.setInfo(src.RawInfo, src.Info)
		t.checking = true
	}
	e.torrents[src.Hash] = t
	e.mu.Unlock()
	if src.Info != nil {
		e.saveInfo(t.hash, src.RawInfo)
		go t.check(true)
	}
	t.request()
	e.save()
	return t, nil
}

func (e *Engine) addText(s string, cat ...string) (*Torrent, error) {
	s = strings.TrimSpace(s)
	if len(s) == 40 {
		if _, err := hex.DecodeString(s); err == nil {
			s = "magnet:?xt=urn:btih:" + s
		}
	}
	if len(s) > 7 && strings.EqualFold(s[:7], "magnet:") {
		src, err := parseMagnet(s)
		if err != nil {
			return nil, err
		}
		src.Cat = strings.Join(cat, "")
		return e.add(src)
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("Enter a magnet link or the web address of a .torrent file.")
	}
	var magnet string
	c := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if r.URL.Scheme == "magnet" {
			magnet = r.URL.String()
			return http.ErrUseLastResponse
		}
		if len(via) > 8 {
			return errors.New("too many redirects")
		}
		return nil
	}}
	req, err := http.NewRequest("GET", s, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	r, err := c.Do(req)
	if err != nil {
		return nil, errors.New("Couldn’t download that torrent file. Check the address and your connection.")
	}
	defer r.Body.Close()
	if magnet != "" {
		return e.addText(magnet, cat...)
	}
	if r.StatusCode != 200 {
		return nil, fmt.Errorf("The website returned an error (%d).", r.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, maxTorrent))
	if err != nil {
		return nil, err
	}
	return e.addFile(b, cat...)
}

func (e *Engine) addFile(b []byte, cat ...string) (*Torrent, error) {
	src, err := parseTorrent(b)
	if err != nil {
		return nil, err
	}
	src.Cat = strings.Join(cat, "")
	return e.add(src)
}

func (e *Engine) addPath(p string, cat ...string) (*Torrent, error) {
	bad := errors.New("Couldn’t open that torrent file.")
	st, err := os.Stat(p)
	if err != nil || st.Size() > maxTorrent || !st.Mode().IsRegular() {
		return nil, bad
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, bad
	}
	return e.addFile(b, cat...)
}

// open adds magnet links and torrent files passed by the system.
func (e *Engine) open(items []string) {
	for _, s := range items {
		var err error
		if len(s) > 7 && strings.EqualFold(s[:7], "magnet:") {
			_, err = e.addText(s)
		} else {
			_, err = e.addPath(s)
		}
		if err != nil {
			e.mu.Lock()
			e.notice = err.Error()
			e.mu.Unlock()
		}
	}
}

func (e *Engine) accept() {
	for {
		c, err := e.ln.Accept()
		if err != nil {
			if isClosed(err) {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go e.incoming(c)
	}
}

// greeted looks at how a caller opens the conversation and, if it's encrypted,
// goes through the encrypted handshake. It closes c if that fails.
func (e *Engine) greeted(c net.Conn) (net.Conn, error) {
	b := make([]byte, 20)
	if _, err := io.ReadFull(c, b); err != nil {
		c.Close()
		return nil, err
	}
	if string(b) == "\x13BitTorrent protocol" {
		if e.plainOff.Load() {
			c.Close()
			return nil, errMSE
		}
		return &mseConn{Conn: c, first: b}, nil
	}
	x, err := mseAccept(c, b, func(match func([20]byte) bool) (h [20]byte, ok bool) {
		for _, t := range e.list() {
			if match(t.hash) {
				return t.hash, true
			}
		}
		return
	})
	if err != nil {
		c.Close()
		return nil, err
	}
	return x, nil
}

// incoming greets someone who connected to us, over TCP or uTP.
func (e *Engine) incoming(c net.Conn) {
	if a, err := netip.ParseAddrPort(c.RemoteAddr().String()); e.hold.Load() != 0 || err == nil && (e.isBlocked(a.Addr()) || e.no6.Load() && !a.Addr().Unmap().Is4()) {
		c.Close()
		return
	}
	c.SetDeadline(time.Now().Add(12 * time.Second))
	c, err := e.greeted(c)
	if err != nil {
		return
	}
	h, id, ext, err := readHandshake(c)
	e.mu.Lock()
	t := e.torrents[h]
	e.mu.Unlock()
	if err != nil || t == nil || id == e.peerID {
		c.Close()
		return
	}
	c.Write(handshake(h, e.peerID))
	c.SetDeadline(time.Time{})
	ra := c.RemoteAddr().(interface{ AddrPort() netip.AddrPort }).AddrPort()
	if a := ra.Addr().Unmap(); a.IsGlobalUnicast() && !a.IsPrivate() {
		e.reached.Store(true)
	}
	newPeer(t, c, netip.AddrPortFrom(ra.Addr().Unmap(), ra.Port()), id, ext, true).run()
}

func (e *Engine) shutdown() {
	e.save()
	e.ln.Close()
	e.remMu.Lock()
	if e.rem != nil {
		e.rem.Close()
	}
	e.remMu.Unlock()
	var wg sync.WaitGroup
	wg.Go(func() { e.online.bye(1500 * time.Millisecond) })
	wg.Go(func() { e.ports.close(1500 * time.Millisecond) })
	wg.Go(e.stopCast)
	for _, t := range e.list() {
		// tell trackers we're leaving, but don't hold up quitting for long
		t.mu.Lock()
		if t.cancel != nil {
			r := announceReq{hash: t.hash, id: e.peerID, port: e.pubPort(), up: t.uploaded, down: t.downloaded, event: "stopped"}
			if t.info != nil {
				r.left = t.info.Total - t.done
			}
			for _, tr := range t.trackers {
				if t.trErr[tr] == "" {
					wg.Go(func() {
						c, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
						defer cancel()
						announce(c, tr, r)
					})
				}
			}
		}
		t.mu.Unlock()
	}
	wg.Wait()
}
