package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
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
	"strconv"
	"strings"
	"time"
)

// The phone remote: a page for phones on the same network. It is off until
// turned on, and every request needs the key that is in the link or QR code.

//go:embed ui/phone.html
var phonePage []byte

//go:embed ui/touch.png
var touchPNG []byte

func newKey() string {
	var b [16]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// setRemote turns the remote on or off to match the settings.
func (e *Engine) setRemote() {
	e.remMu.Lock()
	defer e.remMu.Unlock()
	e.mu.Lock()
	on := e.set.Remote
	if on && e.set.RemoteKey == "" {
		e.set.RemoteKey = newKey()
	}
	port := e.set.RemotePort
	e.mu.Unlock()
	if !on {
		if e.rem != nil {
			e.rem.Close()
			e.rem = nil
		}
		return
	}
	if e.rem != nil {
		return
	}
	var ln net.Listener
	var err error
	for _, p := range []int{port, 0} {
		if ln, err = net.Listen("tcp4", fmt.Sprintf(":%d", p)); err == nil {
			break
		}
	}
	if err != nil {
		e.say("The phone remote couldn’t start.")
		return
	}
	e.mu.Lock()
	e.set.RemotePort = ln.Addr().(*net.TCPAddr).Port
	e.mu.Unlock()
	e.rem = &http.Server{Handler: e.phone(), ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 32 << 10}
	go e.rem.Serve(ln)
}

// remoteLinks gives the address to open, one for each local network.
func (e *Engine) remoteLinks() []string {
	e.mu.Lock()
	key, port := e.set.RemoteKey, e.set.RemotePort
	e.mu.Unlock()
	best := routeIP("udp4", "1.1.1.1:53")
	var out []string
	for _, ip := range localIPs() {
		s := fmt.Sprintf("http://%s:%d/#%s", ip, port, key)
		if ip == best {
			out = append([]string{s}, out...)
		} else {
			out = append(out, s)
		}
	}
	return out
}

func (e *Engine) fileSig(key, hash string, i int) string {
	m := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(m, "%s/%d", hash, i)
	return hex.EncodeToString(m.Sum(nil)[:16])
}

type phoneFile struct {
	Index    int     `json:"index"`
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
	Kind     string  `json:"kind"` // video, audio or ""
	URL      string  `json:"url"`
}

func (e *Engine) phone() http.Handler {
	mux := http.NewServeMux()
	key := func() string { e.mu.Lock(); defer e.mu.Unlock(); return e.set.RemoteKey }
	find := func(h string) (*Torrent, error) {
		for _, t := range e.list() {
			if t.hex() == h {
				return t, nil
			}
		}
		return nil, errors.New("That torrent is no longer in the list.")
	}
	api := func(pat string, fn func(r *http.Request) (any, error)) {
		mux.HandleFunc(pat, func(w http.ResponseWriter, r *http.Request) {
			if k := key(); k == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Key")), []byte(k)) != 1 {
				http.Error(w, "forbidden", 403)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxTorrent)
			v, err := fn(r)
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				s := err.Error()
				v = map[string]any{"error": strings.ToUpper(s[:1]) + s[1:]}
			}
			json.NewEncoder(w).Encode(v)
		})
	}
	yes := map[string]bool{"ok": true}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; media-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Write(phonePage)
	})
	mux.HandleFunc("GET /touch.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(touchPNG)
	})
	api("GET /r/state", func(r *http.Request) (any, error) {
		l := []view{}
		for _, t := range e.list() {
			l = append(l, t.view())
		}
		host, _ := os.Hostname()
		host, _, _ = strings.Cut(host, ".")
		return map[string]any{"torrents": l, "name": host, "hold": e.holding(), "cast": e.cast.now()}, nil
	})
	api("POST /r/add", func(r *http.Request) (any, error) {
		var q struct{ Text string }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		// Only magnet links: a phone can't make this computer visit web pages.
		if q.Text = strings.TrimSpace(q.Text); len(q.Text) < 8 || !strings.EqualFold(q.Text[:7], "magnet:") {
			return nil, errors.New("Paste a magnet link, or choose a .torrent file.")
		}
		_, err := e.addText(q.Text)
		return yes, err
	})
	api("POST /r/addfile", func(r *http.Request) (any, error) {
		b, err := io.ReadAll(r.Body)
		if err == nil {
			_, err = e.addFile(b)
		}
		return yes, err
	})
	// Playing on a TV: the computer sends the film, so the phone can be put away.
	api("GET /r/tvs", func(r *http.Request) (any, error) { return e.findTVs(r.Context()), nil })
	api("POST /r/cast", func(r *http.Request) (any, error) {
		var q struct {
			Hash, TV string
			File     int
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		t, err := find(q.Hash)
		if err != nil {
			return nil, err
		}
		return yes, e.castTo(t, q.File, q.TV)
	})
	api("POST /r/tv", func(r *http.Request) (any, error) {
		var q struct{ Cmd string }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		return yes, e.castCommand(q.Cmd)
	})
	api("POST /r/pauseall", func(r *http.Request) (any, error) {
		var q struct{ On bool }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		e.pauseAll(q.On)
		return yes, nil
	})
	api("POST /r/act", func(r *http.Request) (any, error) {
		var q struct{ Hash, Action string }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			return nil, err
		}
		t, err := find(q.Hash)
		if err != nil {
			return nil, err
		}
		switch q.Action {
		case "pause":
			t.stop()
		case "resume":
			t.resume()
		case "all": // it was waiting for a choice of files
			if err := t.choose(nil); err != nil {
				return nil, err
			}
		case "remove": // the files always stay on the computer
			e.remove(t)
		default:
			return nil, errors.New("Unknown action.")
		}
		e.save()
		return yes, nil
	})
	api("GET /r/files/{hash}", func(r *http.Request) (any, error) {
		t, err := find(r.PathValue("hash"))
		if err != nil {
			return nil, err
		}
		k := key()
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.err == missingFiles {
			return nil, errors.New("These files have been moved or deleted on your computer. Open Tawrentz there to find them.")
		}
		out := []phoneFile{}
		if t.info == nil {
			return out, nil
		}
		for i := range t.info.Files {
			f := &t.info.Files[i]
			if f.Pad || i < len(t.skip) && t.skip[i] {
				continue
			}
			kind, _, _ := strings.Cut(t.info.media(i), "/")
			out = append(out, phoneFile{i, joinName(f, t.info), f.Length, t.fileProgress(f), kind,
				"/f/" + e.fileSig(k, t.hex(), i) + "/" + t.hex() + "/" + strconv.Itoa(i) + "/" + url.PathEscape(t.info.fileName(i))})
			if len(out) == 500 {
				break
			}
		}
		return out, nil
	})
	mux.HandleFunc("GET /f/{sig}/{hash}/{file}/{name}", func(w http.ResponseWriter, r *http.Request) {
		i, err := strconv.Atoi(r.PathValue("file"))
		t, e2 := find(r.PathValue("hash"))
		k := key()
		if err != nil || e2 != nil || k == "" || !hmac.Equal([]byte(r.PathValue("sig")), []byte(e.fileSig(k, t.hex(), i))) {
			http.NotFound(w, r)
			return
		}
		t.mu.Lock()
		in := t.info
		ok := in != nil && i >= 0 && i < len(in.Files) && !in.Files[i].Pad
		done := ok && t.fileProgress(&in.Files[i]) >= 1
		t.mu.Unlock()
		if !ok || !done {
			http.NotFound(w, r)
			return
		}
		// Anything that isn't a video or song is only ever handed over as a download,
		// so a web page inside a torrent can't run here.
		if in.media(i) == "" || r.URL.Query().Has("save") {
			w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(in.fileName(i)))
		}
		if in.media(i) == "" {
			w.Header().Set("Content-Security-Policy", "sandbox")
		}
		serveMedia(w, r, t, in, i)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only devices on the local network, calling us by our address. A website
		// can't reach this by pointing a name of its own at it.
		from, err := netip.ParseAddrPort(r.RemoteAddr)
		host, _, e2 := net.SplitHostPort(r.Host)
		_, e3 := netip.ParseAddr(host)
		if a := from.Addr().Unmap(); err != nil || e2 != nil || e3 != nil || !a.IsPrivate() && !allowLocal {
			http.Error(w, "forbidden", 403)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

func (e *Engine) holding() string {
	switch h := e.hold.Load(); {
	case h&holdUser != 0:
		return "user"
	case h&holdVPN != 0:
		return "vpn"
	}
	return ""
}
