package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

// Playing on a TV: DLNA (most smart TVs) and Chromecast. The TV fetches the file
// from a small server that exists only while something is playing, answers only
// that TV, and offers only that file.

type tv struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // "TV" or "Chromecast"
	addr netip.AddrPort
	svc  string // DLNA: service type and control address
	ctl  string
}

type player interface {
	load(ctx context.Context, addr, title, mime string) error
	pause(ctx context.Context, on bool) error
	stop(ctx context.Context)
	state(ctx context.Context) (string, error) // playing, paused, loading, stopped
}

type castView struct {
	Device string `json:"device"`
	Name   string `json:"name"`
	State  string `json:"state"`
}

type Cast struct {
	mu     sync.Mutex
	tvs    map[string]tv
	view   castView // State is empty when nothing is playing
	p      player
	cancel context.CancelFunc
}

func (c *Cast) now() *castView {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.view.State == "" {
		return nil
	}
	v := c.view
	return &v
}

// ---- finding TVs

func (e *Engine) findTVs(ctx context.Context) []tv {
	ctx, cancel := context.WithTimeout(ctx, 4500*time.Millisecond)
	defer cancel()
	var mu sync.Mutex
	got := map[string]tv{}
	add := func(d tv) { mu.Lock(); got[d.ID] = d; mu.Unlock() }
	var wg sync.WaitGroup
	wg.Go(func() {
		seen := map[string]bool{}
		var in sync.WaitGroup
		for f := range ssdpSearch(ctx, "urn:schemas-upnp-org:device:MediaRenderer:1", "urn:schemas-upnp-org:service:AVTransport:1") {
			if !seen[f.loc] {
				seen[f.loc] = true
				in.Go(func() {
					if d, err := describeTV(ctx, f.loc); err == nil {
						add(d)
					}
				})
			}
		}
		in.Wait()
	})
	wg.Go(func() { findChromecasts(ctx, add) })
	wg.Wait()
	l := make([]tv, 0, len(got))
	mu.Lock()
	for _, d := range got {
		l = append(l, d)
	}
	mu.Unlock()
	sort.Slice(l, func(i, j int) bool { return l[i].Name < l[j].Name || l[i].Name == l[j].Name && l[i].ID < l[j].ID })
	e.cast.mu.Lock()
	for _, d := range l {
		e.cast.tvs[d.ID] = d
	}
	e.cast.mu.Unlock()
	return l
}

func describeTV(ctx context.Context, loc string) (d tv, err error) {
	req, err := http.NewRequestWithContext(ctx, "GET", loc, nil)
	if err != nil {
		return
	}
	r, err := upnpHTTP.Do(req)
	if err != nil {
		return
	}
	defer r.Body.Close()
	var root struct {
		Device upnpDevice `xml:"device"`
	}
	if err = xml.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&root); err != nil {
		return
	}
	s := root.Device.service(":AVTransport:")
	base, _ := url.Parse(loc)
	if s == nil {
		return d, errors.New("it can't play video")
	}
	ctl, err := base.Parse(s.Control)
	if err != nil || ctl.Hostname() != base.Hostname() || ctl.Scheme != "http" {
		return d, errors.New("odd description")
	}
	ip, err := netip.ParseAddr(base.Hostname())
	if err != nil {
		return
	}
	d = tv{ID: "dlna:" + root.Device.UDN + ctl.Host, Name: cleanClient(root.Device.Name), Kind: "TV", addr: netip.AddrPortFrom(ip, 1), svc: s.Type, ctl: ctl.String()}
	if d.Name == "" {
		d.Name = "TV at " + ip.String()
	}
	return d, nil
}

var mdnsAddr = "224.0.0.251:5353"

func findChromecasts(ctx context.Context, add func(tv)) {
	dst, err := net.ResolveUDPAddr("udp4", mdnsAddr)
	if err != nil {
		return
	}
	// one question: who offers _googlecast._tcp.local? Please answer me directly.
	q := []byte{0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, l := range []string{"_googlecast", "_tcp", "local"} {
		q = append(append(q, byte(len(l))), l...)
	}
	q = append(q, 0, 0, 12, 0x80, 1)
	var wg sync.WaitGroup
	for _, ip := range localIPs() {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip.AsSlice()})
		if err != nil {
			continue
		}
		context.AfterFunc(ctx, func() { c.Close() })
		wg.Go(func() {
			go func() {
				for range 3 {
					c.WriteToUDP(q, dst)
					select {
					case <-ctx.Done():
						return
					case <-time.After(time.Second):
					}
				}
			}()
			b := make([]byte, 9000)
			for {
				n, from, err := c.ReadFromUDPAddrPort(b)
				if err != nil {
					return
				}
				a := from.Addr().Unmap()
				if !a.IsPrivate() && !allowLocal {
					continue
				}
				if name, id, port := parseCast(b[:n]); port != 0 {
					if name == "" {
						name = "Chromecast"
					}
					add(tv{ID: "cast:" + id + a.String(), Name: name, Kind: "Chromecast", addr: netip.AddrPortFrom(a, port)})
				}
			}
		})
	}
	wg.Wait()
}

// parseCast reads a multicast DNS answer for a Chromecast's name and port.
func parseCast(b []byte) (name, id string, port uint16) {
	be := binary.BigEndian
	if len(b) < 12 {
		return
	}
	skip := func(i int) int { // past a domain name
		for i < len(b) {
			switch n := int(b[i]); {
			case n == 0:
				return i + 1
			case n >= 0xc0:
				return i + 2
			default:
				i += n + 1
			}
		}
		return len(b)
	}
	i, qs := 12, int(be.Uint16(b[4:]))
	for ; qs > 0; qs-- {
		i = skip(i) + 4
	}
	for n := int(be.Uint16(b[6:])) + int(be.Uint16(b[8:])) + int(be.Uint16(b[10:])); n > 0; n-- {
		i = skip(i)
		if i+10 > len(b) {
			return
		}
		typ, l := be.Uint16(b[i:]), int(be.Uint16(b[i+8:]))
		i += 10
		if i+l > len(b) {
			return
		}
		d := b[i : i+l]
		i += l
		switch typ {
		case 33:
			if l > 6 {
				port = be.Uint16(d[4:])
			}
		case 16:
			for len(d) > 0 && len(d) > int(d[0]) {
				k, v, _ := strings.Cut(string(d[1:1+int(d[0])]), "=")
				d = d[1+int(d[0]):]
				if k == "fn" {
					name = cleanClient(v)
				} else if k == "id" {
					id = cleanClient(v)
				}
			}
		}
	}
	return
}

// ---- playing

var tvPlays = map[string]bool{".mp4": true, ".m4v": true, ".webm": true, ".mp3": true, ".m4a": true, ".wav": true, ".ogg": true, ".flac": true}

func (e *Engine) castTo(t *Torrent, i int, id string) error {
	e.cast.mu.Lock()
	d, ok := e.cast.tvs[id]
	e.cast.mu.Unlock()
	if !ok {
		return errors.New("That TV can’t be found any more. Search again.")
	}
	t.mu.Lock()
	in := t.info
	if in == nil || i < 0 || i >= len(in.Files) || in.media(i) == "" {
		t.mu.Unlock()
		return errors.New("There’s nothing to play in this torrent.")
	}
	name, mime := in.fileName(i), in.media(i)
	t.mu.Unlock()
	if ext := strings.ToLower(path.Ext(name)); d.Kind == "Chromecast" && !tvPlays[ext] {
		return errors.New("Chromecast can’t play " + strings.TrimPrefix(ext, ".") + " files. An MP4 will work.")
	}
	e.stopCast()
	ctx, cancel := context.WithCancel(context.Background())
	e.cast.mu.Lock()
	e.cast.cancel, e.cast.p = cancel, nil
	e.cast.view = castView{d.Name, name, "waiting"}
	e.cast.mu.Unlock()
	alive := func(state string, p player) bool {
		e.cast.mu.Lock()
		defer e.cast.mu.Unlock()
		if ctx.Err() != nil {
			return false
		}
		if e.cast.view.State = state; p != nil {
			e.cast.p = p
		}
		return true
	}
	end := func(msg string) {
		if alive("", nil) {
			if cancel(); msg != "" {
				e.say(msg)
			}
		}
	}
	_, err := e.playWith(t, i, func(string) error {
		if !alive("starting", nil) {
			return nil
		}
		go func() {
			addr, err := e.serveTV(ctx, d, t, in, i)
			if err != nil {
				end("Your TV can’t be reached. Check it’s on the same network as this computer.")
				return
			}
			var p player
			if d.Kind == "Chromecast" {
				p, err = newChromecast(ctx, d)
			} else {
				p = &dlna{d}
			}
			if err == nil {
				c, stop := context.WithTimeout(ctx, 30*time.Second)
				err = p.load(c, addr, name, mime)
				stop()
			}
			if err != nil {
				end(d.Name + " couldn’t play this file. It may not support this type of video.")
				return
			}
			alive("playing", p)
			e.followTV(ctx, p, alive, end, d.Name)
		}()
		return nil
	})
	if err != nil {
		end("")
	}
	return err
}

// followTV keeps our view of the TV up to date, and notices when it stops.
func (e *Engine) followTV(ctx context.Context, p player, alive func(string, player) bool, end func(string), name string) {
	played, lost, idle := false, 0, 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(tvPoll):
		}
		c, stop := context.WithTimeout(ctx, 6*time.Second)
		s, err := p.state(c)
		stop()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			if lost++; lost >= 4 {
				end("Lost touch with " + name + ".")
				return
			}
		case s == "stopped":
			lost = 0
			if idle++; played || idle > 6 {
				if played {
					end("")
				} else {
					end(name + " didn’t start playing. It may not support this type of video.")
				}
				return
			}
		default:
			lost, idle = 0, 0
			played = played || s == "playing"
			alive(map[string]string{"loading": "starting"}[s]+map[bool]string{true: s}[s != "loading"], nil)
		}
	}
}

var tvPoll = 2 * time.Second

func (e *Engine) castCommand(cmd string) error {
	e.cast.mu.Lock()
	p, on := e.cast.p, e.cast.view.State != ""
	e.cast.mu.Unlock()
	if !on {
		return errors.New("Nothing is playing on a TV.")
	}
	if cmd == "stop" {
		e.stopCast()
		return nil
	}
	if p == nil {
		return errors.New("It hasn’t started yet.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if err := p.pause(ctx, cmd == "pause"); err != nil {
		return errors.New("Your TV didn’t respond.")
	}
	e.cast.mu.Lock()
	if e.cast.view.State != "" {
		e.cast.view.State = map[bool]string{true: "paused", false: "playing"}[cmd == "pause"]
	}
	e.cast.mu.Unlock()
	return nil
}

func (e *Engine) stopCast() {
	e.cast.mu.Lock()
	p, cancel := e.cast.p, e.cast.cancel
	e.cast.p, e.cast.cancel, e.cast.view = nil, nil, castView{}
	e.cast.mu.Unlock()
	if p != nil {
		ctx, done := context.WithTimeout(context.Background(), 2*time.Second)
		p.stop(ctx)
		done()
	}
	if cancel != nil {
		cancel()
	}
}

// serveTV offers one file to one device until ctx ends.
func (e *Engine) serveTV(ctx context.Context, d tv, t *Torrent, in *Info, i int) (string, error) {
	c, err := net.Dial("udp4", netip.AddrPortFrom(d.addr.Addr(), 9).String()) // which of our addresses can it see?
	if err != nil {
		return "", err
	}
	me := c.LocalAddr().(*net.UDPAddr).IP.String()
	c.Close()
	ln, err := net.Listen("tcp4", net.JoinHostPort(me, "0"))
	if err != nil {
		return "", err
	}
	var k [16]byte
	rand.Read(k[:])
	where := "/" + hex.EncodeToString(k[:]) + strings.ToLower(path.Ext(in.fileName(i)))
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || a.Addr().Unmap() != d.addr.Addr() || r.URL.Path != where || r.Method != "GET" && r.Method != "HEAD" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("transferMode.dlna.org", "Streaming")
		w.Header().Set("contentFeatures.dlna.org", dlnaFlags)
		w.Header().Set("Access-Control-Allow-Origin", "*")
		serveMedia(w, r, t, in, i)
	})}
	context.AfterFunc(ctx, func() { srv.Close() })
	go srv.Serve(ln)
	return "http://" + ln.Addr().String() + where, nil
}

// ---- DLNA

const dlnaFlags = "DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000"

type dlna struct{ d tv }

func esc(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (p *dlna) load(ctx context.Context, addr, title, mime string) error {
	class := "object.item.videoItem"
	if strings.HasPrefix(mime, "audio/") {
		class = "object.item.audioItem"
	}
	meta := `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/"><item id="1" parentID="0" restricted="1"><dc:title>` +
		esc(title) + `</dc:title><upnp:class>` + class + `</upnp:class><res protocolInfo="http-get:*:` + mime + `:` + dlnaFlags + `">` + esc(addr) + `</res></item></DIDL-Lite>`
	p.call(ctx, "Stop") // some TVs insist on this first; others object, which is fine
	if _, err := p.call(ctx, "SetAVTransportURI", "CurrentURI", addr, "CurrentURIMetaData", meta); err != nil {
		return err
	}
	var err error
	for range 5 { // it may still be opening the file
		if _, err = p.call(ctx, "Play", "Speed", "1"); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(700 * time.Millisecond):
		}
	}
	return err
}

func (p *dlna) call(ctx context.Context, action string, args ...string) (string, error) {
	return soap(ctx, p.d.ctl, p.d.svc, action, append([]string{"InstanceID", "0"}, args...)...)
}

func (p *dlna) pause(ctx context.Context, on bool) error {
	if on {
		_, err := p.call(ctx, "Pause")
		return err
	}
	_, err := p.call(ctx, "Play", "Speed", "1")
	return err
}

func (p *dlna) stop(ctx context.Context) { p.call(ctx, "Stop") }

func (p *dlna) state(ctx context.Context) (string, error) {
	out, err := p.call(ctx, "GetTransportInfo")
	if err != nil {
		return "", err
	}
	_, s, _ := strings.Cut(out, "<CurrentTransportState>")
	s, _, _ = strings.Cut(s, "<")
	switch s {
	case "PLAYING":
		return "playing", nil
	case "PAUSED_PLAYBACK":
		return "paused", nil
	case "TRANSITIONING":
		return "loading", nil
	}
	return "stopped", nil
}

// ---- Chromecast

type castMsg struct {
	from, to, ns, body string
}

// The wire format is a protocol buffer with six fields, all but two of them text.
func (m castMsg) encode() []byte {
	b := []byte{0x08, 0}
	for i, s := range []string{m.from, m.to, m.ns} {
		b = append(binary.AppendUvarint(append(b, byte((i+2)<<3|2)), uint64(len(s))), s...)
	}
	b = append(b, 0x28, 0)
	b = append(binary.AppendUvarint(append(b, 0x32), uint64(len(m.body))), m.body...)
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...)
}

func decodeCast(b []byte) (m castMsg, err error) {
	for len(b) > 0 {
		k, n := binary.Uvarint(b)
		if n <= 0 {
			return m, errBencode
		}
		b = b[n:]
		v, n := binary.Uvarint(b)
		if n <= 0 {
			return m, errBencode
		}
		b = b[n:]
		if k&7 == 0 {
			continue
		}
		if k&7 != 2 || v > uint64(len(b)) {
			return m, errBencode
		}
		s := string(b[:v])
		b = b[v:]
		switch k >> 3 {
		case 2:
			m.from = s
		case 3:
			m.to = s
		case 4:
			m.ns = s
		case 6:
			m.body = s
		}
	}
	return m, nil
}

const (
	nsConn  = "urn:x-cast:com.google.cast.tp.connection"
	nsBeat  = "urn:x-cast:com.google.cast.tp.heartbeat"
	nsRecv  = "urn:x-cast:com.google.cast.receiver"
	nsMedia = "urn:x-cast:com.google.cast.media"
	castApp = "CC1AD845" // Google's standard media player
)

type castReply struct {
	Type      string `json:"type"`
	RequestID int    `json:"requestId"`
	Status    json.RawMessage
}

type chromecast struct {
	c       net.Conn
	mu      sync.Mutex
	next    int
	wait    map[int]chan castReply
	app     string // where the player listens
	session string
	media   int
	st      string
	err     error
}

var dialCast = func(ctx context.Context, addr string) (net.Conn, error) {
	// Chromecasts use certificates of their own making, so there's nothing to check.
	return (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}}).DialContext(ctx, "tcp", addr)
}

func newChromecast(ctx context.Context, d tv) (*chromecast, error) {
	c, err := dialCast(ctx, d.addr.String())
	if err != nil {
		return nil, err
	}
	p := &chromecast{c: c, wait: map[int]chan castReply{}, st: "loading"}
	context.AfterFunc(ctx, func() { c.Close() })
	go p.listen()
	go func() {
		for p.send("receiver-0", nsBeat, map[string]any{"type": "PING"}) == nil {
			time.Sleep(5 * time.Second)
		}
	}()
	return p, p.send("receiver-0", nsConn, map[string]any{"type": "CONNECT"})
}

func (p *chromecast) send(to, ns string, v map[string]any) error {
	b, _ := json.Marshal(v)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := p.c.Write(castMsg{"sender-tawrentz", to, ns, string(b)}.encode())
	return err
}

// ask sends a request and waits for its answer.
func (p *chromecast) ask(ctx context.Context, to, ns string, v map[string]any) (castReply, error) {
	ch := make(chan castReply, 1)
	p.mu.Lock()
	p.next++
	id := p.next
	p.wait[id] = ch
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.wait, id); p.mu.Unlock() }()
	v["requestId"] = id
	if err := p.send(to, ns, v); err != nil {
		return castReply{}, err
	}
	select {
	case r, ok := <-ch:
		if !ok {
			return r, io.ErrUnexpectedEOF
		}
		return r, nil
	case <-ctx.Done():
		return castReply{}, ctx.Err()
	}
}

func (p *chromecast) listen() {
	var err error
	for {
		p.c.SetReadDeadline(time.Now().Add(20 * time.Second))
		var l [4]byte
		if _, err = io.ReadFull(p.c, l[:]); err != nil {
			break
		}
		n := binary.BigEndian.Uint32(l[:])
		if n > 1<<20 {
			err = errBencode
			break
		}
		b := make([]byte, n)
		if _, err = io.ReadFull(p.c, b); err != nil {
			break
		}
		m, e := decodeCast(b)
		var r castReply
		if e != nil || json.Unmarshal([]byte(m.body), &r) != nil {
			continue
		}
		switch r.Type {
		case "PING":
			p.send(m.from, nsBeat, map[string]any{"type": "PONG"})
			continue
		case "MEDIA_STATUS":
			p.mediaStatus(r.Status)
		case "CLOSE":
			p.mu.Lock()
			if m.from == p.app {
				p.st = "stopped"
			}
			p.mu.Unlock()
		}
		p.mu.Lock()
		if ch := p.wait[r.RequestID]; ch != nil && r.RequestID != 0 {
			select {
			case ch <- r:
			default:
			}
		}
		p.mu.Unlock()
	}
	p.c.Close()
	p.mu.Lock()
	p.err = err
	for id, ch := range p.wait {
		close(ch)
		delete(p.wait, id)
	}
	p.mu.Unlock()
}

func (p *chromecast) mediaStatus(b json.RawMessage) {
	var l []struct {
		ID    int    `json:"mediaSessionId"`
		State string `json:"playerState"`
		Idle  string `json:"idleReason"`
	}
	if json.Unmarshal(b, &l) != nil || len(l) == 0 {
		return
	}
	p.mu.Lock()
	p.media = l[0].ID
	switch l[0].State {
	case "PLAYING":
		p.st = "playing"
	case "PAUSED":
		p.st = "paused"
	case "BUFFERING":
		p.st = "loading"
	case "IDLE":
		if l[0].Idle != "" {
			p.st = "stopped"
		}
	}
	p.mu.Unlock()
}

func (p *chromecast) load(ctx context.Context, addr, title, mime string) error {
	if _, err := p.ask(ctx, "receiver-0", nsRecv, map[string]any{"type": "LAUNCH", "appId": castApp}); err != nil {
		return err
	}
	for p.app == "" { // the player takes a moment to open
		r, err := p.ask(ctx, "receiver-0", nsRecv, map[string]any{"type": "GET_STATUS"})
		if err != nil {
			return err
		}
		var s struct {
			Applications []struct {
				AppID       string `json:"appId"`
				TransportID string `json:"transportId"`
				SessionID   string `json:"sessionId"`
			} `json:"applications"`
		}
		json.Unmarshal(r.Status, &s)
		for _, a := range s.Applications {
			if a.AppID == castApp && a.TransportID != "" {
				p.mu.Lock()
				p.app, p.session = a.TransportID, a.SessionID
				p.mu.Unlock()
			}
		}
		if p.app == "" {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	if err := p.send(p.app, nsConn, map[string]any{"type": "CONNECT"}); err != nil {
		return err
	}
	r, err := p.ask(ctx, p.app, nsMedia, map[string]any{"type": "LOAD", "autoplay": true, "media": map[string]any{
		"contentId": addr, "contentType": mime, "streamType": "BUFFERED", "metadata": map[string]any{"metadataType": 0, "title": title}}})
	if err == nil && r.Type != "MEDIA_STATUS" {
		err = errors.New(r.Type)
	}
	return err
}

func (p *chromecast) pause(ctx context.Context, on bool) error {
	p.mu.Lock()
	app, id := p.app, p.media
	p.mu.Unlock()
	r, err := p.ask(ctx, app, nsMedia, map[string]any{"type": map[bool]string{true: "PAUSE", false: "PLAY"}[on], "mediaSessionId": id})
	if err == nil && r.Type != "MEDIA_STATUS" {
		err = errors.New(r.Type)
	}
	return err
}

func (p *chromecast) stop(ctx context.Context) {
	p.mu.Lock()
	s := p.session
	p.mu.Unlock()
	if s != "" {
		p.ask(ctx, "receiver-0", nsRecv, map[string]any{"type": "STOP", "sessionId": s})
	}
}

func (p *chromecast) state(context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.st, p.err
}

// ---- the completion sound the person picked

const soundMax = 2 << 20

func (e *Engine) soundFile() string { return e.data + "/sound.wav" }

// setSound saves a sound made by the page; no data means the built-in one.
func (e *Engine) setSound(name string, wav []byte) error {
	if name == "Chime" { // the one that comes with the app
		wav = nil
	}
	if len(wav) > 0 && (len(wav) < 100 || len(wav) > soundMax || !bytes.HasPrefix(wav, []byte("RIFF")) || string(wav[8:16]) != "WAVEfmt ") {
		return errors.New("That sound couldn’t be saved.")
	}
	if len(wav) == 0 {
		name = ""
	} else if err := writeFile(e.soundFile(), wav); err != nil {
		return errors.New("That sound couldn’t be saved.")
	}
	e.mu.Lock()
	e.set.Sound = cleanClient(name)
	e.mu.Unlock()
	e.save()
	return nil
}

// chosenSound is the file to play, or "" for the built-in sound.
func (e *Engine) chosenSound() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.set.Sound == "" {
		return ""
	}
	return e.soundFile()
}
