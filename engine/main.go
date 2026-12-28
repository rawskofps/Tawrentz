package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed ui/index.html
var page []byte

var (
	assets   = map[string][]byte{}
	onNative func(cmd, arg string) (string, error)
	onShow   func()
)

type view struct {
	Hash     string  `json:"hash"`
	Name     string  `json:"name"`
	Status   string  `json:"status"`
	Err      string  `json:"err"`
	Size     int64   `json:"size"`
	Done     int64   `json:"done"`
	Progress float64 `json:"progress"`
	Down     float64 `json:"down"`
	Up       float64 `json:"up"`
	Uploaded int64   `json:"uploaded"`
	Peers    int     `json:"peers"`
	Complete bool    `json:"complete"`
	Files    int     `json:"files"`
	Media    int     `json:"media"` // files that can be watched or listened to
	Watch    bool    `json:"watch"`
	Ratio    float64 `json:"ratio"`
	GoalMet  bool    `json:"goalMet"`
	Skipped  int     `json:"skipped"`
	Keep     bool    `json:"keep"`
	Cat      string  `json:"cat"`
	Added    int64   `json:"added"`
	Finished int64   `json:"finished"`
	Order    int64   `json:"order"`
	Kind     string  `json:"kind"`
	Rare     bool    `json:"rare"`   // hardly anyone else has it
	Takers   int     `json:"takers"` // people who want something from us
	Lost     bool    `json:"lost"`   // its files have been moved or deleted
	Lands    int     `json:"lands"`  // countries it has been shared with
}

func (t *Torrent) view() view {
	t.mu.Lock()
	defer t.mu.Unlock()
	v := view{Hash: t.hex(), Name: t.name, Err: t.err, Down: t.dRate, Up: t.uRate, Uploaded: t.uploaded, Peers: len(t.peers), Complete: t.complete(), Cat: t.cat, Added: t.added.UnixMilli(), Order: t.order.Load(), Kind: t.kind, Rare: t.rare(), Lost: t.err == missingFiles, Lands: len(t.lands)}
	if !t.completed.IsZero() {
		v.Finished = t.completed.UnixMilli()
	}
	for p := range t.peers {
		if p.interested {
			v.Takers++
		}
	}
	if t.info != nil {
		v.Ratio, v.GoalMet, v.Keep = float64(t.uploaded)/float64(max(1, t.selected)), t.goalMet, t.keep
		v.Size, v.Files, v.Media, v.Watch = t.selected, len(t.info.Files), t.media, t.watch != nil
		if v.Progress = 1; t.needBytes > 0 {
			v.Progress = float64(t.gotBytes) / float64(t.needBytes)
		}
		v.Done = int64(v.Progress * float64(t.selected))
		for _, x := range t.skip {
			if x {
				v.Skipped++
			}
		}
	}
	switch {
	case t.err != "":
		v.Status = "error"
	case t.checking:
		v.Status = "checking"
		v.Progress = float64(t.checked) / float64(len(t.have))
	case t.paused && v.Complete:
		v.Status = "done"
	case t.paused:
		v.Status = "paused"
	case t.choosing:
		v.Status = "choose"
	case t.queued && t.e.hold.Load() != 0:
		v.Status = "held"
	case t.queued && v.Complete: // about to start sharing
		v.Status, v.Progress = "checking", 1
	case t.queued:
		v.Status = "queued"
	case t.info == nil:
		v.Status = "metadata"
	case v.Complete:
		v.Status = "seeding"
	default:
		v.Status = "downloading"
	}
	return v
}

func (t *Torrent) magnet() string {
	s := "magnet:?xt=urn:btih:" + t.hex() + "&dn=" + url.QueryEscape(t.name)
	for _, x := range t.trackers {
		s += "&tr=" + url.QueryEscape(x)
	}
	return s
}

var themes = map[string]bool{"neon": true, "midnight": true, "ocean": true, "forest": true, "sunset": true, "rose": true}

func (e *Engine) handler(token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'self' 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		w.Header().Set("Cache-Control", "no-store")
		look := "data-os=\"" + osName + "\""
		e.mu.Lock()
		if themes[e.set.Theme] { // from the start, so the window doesn't flash
			look += " data-theme=\"" + e.set.Theme + "\""
		}
		e.mu.Unlock()
		w.Write(bytes.Replace(page, []byte("data-os=\"mac\""), []byte(look), 1))
	})
	api := func(pat string, fn func(r *http.Request) (any, error)) {
		mux.HandleFunc(pat, func(w http.ResponseWriter, r *http.Request) {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Token")), []byte(token)) != 1 {
				http.Error(w, "forbidden", 403)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxTorrent)
			v, err := fn(r)
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				s := err.Error()
				s = strings.ToUpper(s[:1]) + s[1:]
				v = map[string]any{"error": s, "duplicate": errors.Is(err, errDup)}
			}
			json.NewEncoder(w).Encode(v)
		})
	}
	added := func(t *Torrent, err error) (any, error) {
		if err != nil {
			return nil, err
		}
		return map[string]string{"hash": t.hex()}, nil
	}
	for name, b := range assets {
		mux.HandleFunc("GET /"+name, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", http.DetectContentType(b))
			w.Write(b)
		})
	}
	mux.HandleFunc("GET /extra.js", serveExtra)
	mux.HandleFunc("GET /stream/{key}/{hash}/{file}/{name}", e.stream)
	// Things the page asks of the system where there is no native shell (Windows).
	api("POST /api/native", func(r *http.Request) (any, error) {
		var q struct{ Cmd, Arg string }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		if onNative == nil {
			return nil, errors.New("That isn’t available here.")
		}
		v, err := onNative(q.Cmd, q.Arg)
		return map[string]string{"value": v}, err
	})
	// A second copy of the app hands over what it was asked to open.
	api("POST /api/open", func(r *http.Request) (any, error) {
		var q struct{ Items []string }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		e.open(q.Items)
		if onShow != nil {
			go onShow()
		}
		return map[string]bool{"ok": true}, nil
	})
	api("GET /api/state", func(r *http.Request) (any, error) {
		l := []view{}
		for _, t := range e.list() {
			l = append(l, t.view())
		}
		e.mu.Lock()
		dir := e.set.Dir
		e.mu.Unlock()
		free, ok := diskFree(dir)
		if !ok {
			free = -1
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		home, _ := os.UserHomeDir()
		notice := e.notice
		e.notice = ""
		return map[string]any{"torrents": l, "settings": e.set, "home": home, "notice": notice, "support": supportURL != "", "online": e.online.count(), "area": e.online.where(), "update": e.update.version, "version": appVersion, "updates": updateRepo != "", "slow": e.slow, "cast": e.cast.now(), "hold": e.holding(), "free": free, "mac": osName == "mac", "ports": e.ports.status(), "reached": e.reached.Load(), "slots": e.set.slots()}, nil
	})
	api("GET /api/details/{hash}", func(r *http.Request) (any, error) {
		for _, t := range e.list() {
			if t.hex() == r.PathValue("hash") {
				return t.details(), nil
			}
		}
		return nil, errors.New("That torrent is no longer in your list.")
	})
	api("POST /api/pauseall", func(r *http.Request) (any, error) {
		var q struct{ On bool }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		e.pauseAll(q.On)
		return map[string]bool{"ok": true}, nil
	})
	api("GET /api/vpn", func(r *http.Request) (any, error) {
		v4, _, _ := vpnState()
		return map[string]string{"name": v4}, nil
	})
	api("POST /api/cat", func(r *http.Request) (any, error) {
		var q struct {
			Was string
			Cat *Cat // left out to remove it
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		if err := e.editCat(q.Was, q.Cat); err != nil {
			return nil, err
		}
		e.save()
		return map[string]bool{"ok": true}, nil
	})
	api("GET /api/create", func(r *http.Request) (any, error) {
		e.makeMu.Lock()
		defer e.makeMu.Unlock()
		return e.make, nil
	})
	api("POST /api/create", func(r *http.Request) (any, error) {
		var q struct {
			Path, Trackers string
			Private, Stop  bool
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		if q.Stop {
			e.makeMu.Lock()
			if e.make.stop != nil {
				e.make.stop()
			}
			e.makeMu.Unlock()
			return map[string]bool{"ok": true}, nil
		}
		return map[string]bool{"ok": true}, e.makeTorrent(q.Path, q.Trackers, q.Private)
	})
	api("GET /api/remote", func(r *http.Request) (any, error) {
		l := e.remoteLinks()
		if len(l) == 0 {
			return nil, errors.New("This computer isn’t on a home network right now.")
		}
		q, err := qrCode(l[0])
		return map[string]any{"links": l, "qr": q}, err
	})
	api("POST /api/remotereset", func(r *http.Request) (any, error) {
		e.mu.Lock()
		e.set.RemoteKey = newKey()
		e.mu.Unlock()
		e.save()
		return map[string]bool{"ok": true}, nil
	})
	api("GET /api/badges", func(r *http.Request) (any, error) { return e.badgeList(), nil })
	api("GET /api/replay", func(r *http.Request) (any, error) { return e.stats.replay(now()), nil })
	api("POST /api/hello", func(r *http.Request) (any, error) {
		if err := e.online.hello(); err != nil {
			return nil, errors.New("That didn’t go through. You can say hello once every 30 seconds.")
		}
		return map[string]bool{"ok": true}, nil
	})
	api("POST /api/picture", func(r *http.Request) (any, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil || !bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) {
			return nil, errors.New("The picture couldn’t be made.")
		}
		name := "Tawrentz map " + now().Format("2006-01-02")
		if y, err := strconv.Atoi(r.URL.Query().Get("year")); err == nil {
			name = "My " + strconv.Itoa(y) + " on Tawrentz"
		}
		p, err := e.saveNew(name, ".png", b)
		if err == nil {
			reveal(p, true)
		}
		return map[string]string{"path": p}, err
	})
	api("GET /api/speeds", func(r *http.Request) (any, error) {
		e.speedMu.Lock()
		defer e.speedMu.Unlock()
		return append([][2]float64{}, e.speeds...), nil
	})
	api("GET /api/year/{year}", func(r *http.Request) (any, error) {
		y, err := strconv.Atoi(r.PathValue("year"))
		if err != nil {
			return nil, err
		}
		return e.stats.year(y), nil
	})
	api("POST /api/order", func(r *http.Request) (any, error) {
		var q struct{ Hashes []string }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		e.reorder(q.Hashes)
		e.save()
		return map[string]bool{"ok": true}, nil
	})
	api("POST /api/block", func(r *http.Request) (any, error) {
		var q struct {
			Blocked
			On bool
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		err := e.block(q.Blocked, q.On)
		e.save()
		return map[string]bool{"ok": true}, err
	})
	api("GET /api/feed", func(r *http.Request) (any, error) { return e.feed.list(), nil })
	api("GET /api/journey/{hash}", func(r *http.Request) (any, error) {
		for _, t := range e.list() {
			if t.hex() == r.PathValue("hash") {
				return t.journey(), nil
			}
		}
		return map[string]Land{}, nil
	})
	api("GET /api/lands", func(r *http.Request) (any, error) { return e.stats.copy().Lands, nil })
	api("GET /api/users", func(r *http.Request) (any, error) {
		e.mu.Lock()
		off := e.set.Hidden
		e.mu.Unlock()
		if off {
			return usersView{Status: "off"}, nil
		}
		return e.online.users(), nil
	})
	api("GET /api/tvs", func(r *http.Request) (any, error) { return e.findTVs(r.Context()), nil })
	api("POST /api/cast", func(r *http.Request) (any, error) {
		var q struct{ Cmd string }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, e.castCommand(q.Cmd)
	})
	api("POST /api/soundfile/{name}", func(r *http.Request) (any, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, e.setSound(r.PathValue("name"), b)
	})
	api("GET /api/stats", func(r *http.Request) (any, error) { return e.stats.view(now(), r.URL.Query().Get("span")), nil })
	api("GET /api/peers", func(r *http.Request) (any, error) {
		return map[string]any{"countries": e.geo.ready(), "peers": e.peerList()}, nil
	})
	api("POST /api/add", func(r *http.Request) (any, error) {
		var q struct{ Text, Path, Cat string }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		if q.Path != "" {
			return added(e.addPath(q.Path, q.Cat))
		}
		return added(e.addText(q.Text, q.Cat))
	})
	api("POST /api/addfile", func(r *http.Request) (any, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		return added(e.addFile(b, r.URL.Query().Get("cat")))
	})
	api("POST /api/update", func(r *http.Request) (any, error) {
		return map[string]bool{"ok": true}, e.getUpdate()
	})
	api("POST /api/checkupdate", func(r *http.Request) (any, error) {
		v, err := e.checkUpdate()
		return map[string]string{"version": v}, err
	})
	api("POST /api/support", func(r *http.Request) (any, error) {
		return map[string]bool{"ok": true}, openSupport()
	})
	api("POST /api/sound", func(r *http.Request) (any, error) {
		if playDone(e.chosenSound()) != nil {
			return nil, errors.New("The sound couldn’t be played.")
		}
		return map[string]bool{"ok": true}, nil
	})
	api("POST /api/settings", func(r *http.Request) (any, error) {
		e.mu.Lock()
		s := e.set
		was := s
		e.mu.Unlock()
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			return nil, errors.New("Those settings aren’t valid.")
		}
		if st, err := os.Stat(s.Dir); err != nil || !st.IsDir() || !filepath.IsAbs(s.Dir) {
			return nil, errors.New("That download folder can’t be found.")
		}
		e.mu.Lock()
		e.set.Dir, e.set.Down, e.set.Up, e.set.Mute, e.set.Asked, e.set.Hidden = s.Dir, max(0, s.Down), max(0, s.Up), s.Mute, s.Asked, s.Hidden
		e.set.Queue, e.set.NoPorts, e.set.Sleep = max(-1, s.Queue), s.NoPorts, s.Sleep
		e.set.Goal, e.set.NoNotes = min(1000, max(0, s.Goal)), s.NoNotes
		s.Sched.tidy()
		e.set.Sched, e.set.Choose = s.Sched, s.Choose
		if s.Home == "" || s.Home == "-" || isCountry(s.Home) {
			e.set.Home = s.Home
		}
		e.set.VPN, e.set.NoBar, e.set.NoNight = s.VPN, s.NoBar, s.NoNight
		if s.Area == "on" || s.Area == "off" {
			e.set.Area = s.Area
		}
		e.set.Remote = s.Remote
		if s.Pool && !e.set.Pool { // from now on
			e.stats.mu.Lock()
			e.stats.t.Pooled = e.stats.t.Up
			e.stats.mu.Unlock()
		}
		e.set.Pool, e.set.Compact, e.set.NoHeat, e.set.Globe = s.Pool, s.Compact, s.NoHeat, s.Globe
		if s.View == "" || s.View == "cards" {
			e.set.View = s.View
		}
		if s.Theme == "" || themes[s.Theme] {
			e.set.Theme = s.Theme
		}
		switch s.Sort {
		case "", "old", "name", "size", "progress", "speed", "queue":
			e.set.Sort = s.Sort
		}
		e.limits()
		e.mu.Unlock()
		if s.VPN != was.VPN {
			e.checkVPN()
			e.schedule(false)
		}
		if s.Remote != was.Remote {
			e.setRemote()
		}
		if s.NoPorts != was.NoPorts {
			e.ports.changed()
		}
		if s.slots() != was.slots() {
			e.schedule(s.slots() < was.slots())
		}
		if s.Hidden != was.Hidden || s.Area != was.Area {
			e.online.changed()
		}
		e.save()
		return map[string]bool{"ok": true}, nil
	})
	api("POST /api/action", func(r *http.Request) (any, error) {
		var q struct {
			Hash, Action string
			File         int
			Skip         []int
			TV           string
			Cat, Path    string
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		b, _ := hex.DecodeString(q.Hash)
		if len(b) != 20 {
			return nil, errors.New("Unknown torrent.")
		}
		e.mu.Lock()
		t := e.torrents[[20]byte(b)]
		e.mu.Unlock()
		if t == nil {
			return nil, errors.New("Unknown torrent.")
		}
		out := map[string]string{}
		switch q.Action {
		case "pause":
			t.stop()
		case "resume":
			t.resume()
		case "now":
			t.mu.Lock()
			t.force = true
			t.mu.Unlock()
			t.request()
		case "media":
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.info == nil {
				return nil, errors.New("Still getting this torrent ready. Try again in a moment.")
			}
			return t.info.mediaFiles(), nil
		case "files":
			return t.choices()
		case "choose":
			if err := t.choose(q.Skip); err != nil {
				return nil, err
			}
		case "watch":
			if q.TV != "" {
				return map[string]bool{"ready": true}, e.castTo(t, q.File, q.TV)
			}
			ready, err := e.play(t, q.File)
			return map[string]bool{"ready": ready}, err
		case "recheck":
			t.mu.Lock()
			ok := t.info != nil && !t.checking
			if ok {
				t.checking = true
				t.err = ""
			}
			t.mu.Unlock()
			if ok {
				go t.check(false)
			}
		case "magnet":
			t.mu.Lock()
			out["magnet"] = t.magnet()
			t.mu.Unlock()
		case "reveal":
			t.mu.Lock()
			st, dir := t.st, t.dir
			t.mu.Unlock()
			if st != nil && st.exists() {
				reveal(st.top(), true)
			} else if reveal(dir, false) != nil {
				return nil, errors.New("The download folder can’t be found.")
			}
		case "remove":
			if p := e.remove(t); p != "" {
				out["path"] = p
			}
		case "cat":
			e.mu.Lock()
			_, ok := e.catDir(q.Cat)
			e.mu.Unlock()
			if !ok && q.Cat != "" {
				return nil, errors.New("That category is no longer there.")
			}
			t.mu.Lock()
			t.cat = q.Cat
			t.mu.Unlock()
		case "open":
			opened, err := t.openIt()
			return map[string]bool{"opened": opened}, err
		case "locate":
			p, err := e.locate(t, q.Path)
			return map[string]string{"path": p}, err
		case "savefile":
			b, err := t.torrentFile()
			if err != nil {
				return nil, err
			}
			p, err := e.saveNew(t.view().Name, ".torrent", b)
			if err != nil {
				return nil, err
			}
			reveal(p, true)
		default:
			return nil, errors.New("Unknown action.")
		}
		e.save()
		return out, nil
	})
	return mux
}

// launch starts the engine and its local page, and returns the page's address.
func launch(data, dir string) (*Engine, string, error) {
	boot := []string{"router.bittorrent.com:6881", "dht.transmissionbt.com:6881", "router.utorrent.com:6881", "dht.libtorrent.org:25401"}
	if b, ok := os.LookupEnv("TAWRENTZ_BOOT"); ok {
		boot = strings.Fields(b)
	}
	e, err := newEngine(data, dir, boot)
	if err != nil {
		return nil, "", err
	}
	var tb [24]byte
	rand.Read(tb[:])
	token := hex.EncodeToString(tb[:])
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	e.base = "http://" + ln.Addr().String()
	var sk [16]byte
	rand.Read(sk[:])
	e.streamKey = hex.EncodeToString(sk[:])
	go e.keepPortsOpen()
	go e.stayAwake()
	go e.watchUpdates(15*time.Second, 12*time.Hour)
	e.online.report = e.checkIn
	e.setRemote()
	go e.online.run(func() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.set.Hidden })
	go (&http.Server{Handler: e.handler(token), ReadHeaderTimeout: 10 * time.Second}).Serve(ln)
	return e, fmt.Sprintf("http://%s/#%s", ln.Addr(), token), nil
}
