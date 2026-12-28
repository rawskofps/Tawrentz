package main

import (
	"bytes"

	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func init() { tvPoll = 50 * time.Millisecond }

// fakeTV is a DLNA television that really downloads what it's told to play.
type fakeTV struct {
	mu    sync.Mutex
	state string
	uri   string
	meta  string
	got   []byte
	calls []string
	bad   bool
}

func (f *fakeTV) fetch(u string) {
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("Range", "bytes=0-")
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode == 206 && r.Header.Get("transferMode.dlna.org") == "Streaming" {
		f.mu.Lock()
		f.got = b
		f.mu.Unlock()
	}
}

func (f *fakeTV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		fmt.Fprint(w, `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device><friendlyName>Living Room &amp; TV</friendlyName><UDN>uuid:1</UDN><serviceList><service><serviceType>urn:schemas-upnp-org:service:RenderingControl:1</serviceType><controlURL>/rc</controlURL></service><service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><controlURL>/av</controlURL></service></serviceList></device></root>`)
		return
	}
	b, _ := io.ReadAll(r.Body)
	s := string(b)
	_, act, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
	tag := func(n string) string {
		_, v, _ := strings.Cut(s, "<"+n+">")
		v, _, _ = strings.Cut(v, "</"+n+">")
		return html.UnescapeString(v)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, act)
	if f.bad && act == "SetAVTransportURI" || act == "Stop" && f.state == "" {
		w.WriteHeader(500)
		return
	}
	switch act {
	case "SetAVTransportURI":
		f.uri, f.meta, f.state = tag("CurrentURI"), tag("CurrentURIMetaData"), "STOPPED"
	case "Play":
		if f.state == "STOPPED" {
			go f.fetch(f.uri)
		}
		f.state = "PLAYING"
	case "Pause":
		f.state = "PAUSED_PLAYBACK"
	case "Stop":
		f.state = "STOPPED"
	}
	fmt.Fprintf(w, `<s:Envelope xmlns:s="x"><s:Body><u:%sResponse><CurrentTransportState>%s</CurrentTransportState></u:%sResponse></s:Body></s:Envelope>`, act, f.state, act)
}

func answer(t *testing.T, addr *string, f func(q []byte) []byte) {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	old := *addr
	*addr = c.LocalAddr().String()
	t.Cleanup(func() { c.Close(); *addr = old })
	go func() {
		b := make([]byte, 2000)
		for {
			n, from, err := c.ReadFromUDP(b)
			if err != nil {
				return
			}
			c.WriteToUDP(f(b[:n]), from)
		}
	}()
}

func pick(t *testing.T, e *Engine, kind string) tv {
	for _, d := range e.findTVs(t.Context()) {
		if d.Kind == kind {
			return d
		}
	}
	t.Fatal("no " + kind + " found")
	return tv{}
}

func movie(t *testing.T) (e *Engine, x *Torrent, b []byte) {
	e, _, dir := mk(t)
	b = rnd(3000000)
	os.WriteFile(filepath.Join(dir, "Film & Co.mp4"), b, 0o644)
	x, err := e.addFile(build("Film & Co.mp4", 65536, "", false, tf{"", b}))
	must(t, x, err)
	until(t, "ready", 10, status(x, "seeding"))
	return
}

func TestDLNA(t *testing.T) {
	f := &fakeTV{}
	s := httptest.NewServer(f)
	defer s.Close()
	answer(t, &ssdpAddr, func([]byte) []byte { return []byte("HTTP/1.1 200 OK\r\nLOCATION: " + s.URL + "/d.xml\r\n\r\n") })
	answer(t, &mdnsAddr, func([]byte) []byte { return []byte("nonsense") })
	e, x, b := movie(t)
	d := pick(t, e, "TV")
	if d.Name != "Living Room & TV" {
		t.Fatal(d.Name)
	}
	if err := e.castTo(x, 0, d.ID); err != nil {
		t.Fatal(err)
	}
	is := func(s string) func() bool { return func() bool { v := e.cast.now(); return v != nil && v.State == s } }
	until(t, "playing", 10, is("playing"))
	until(t, "the whole film", 10, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return bytes.Equal(f.got, b) })
	f.mu.Lock()
	uri, meta := f.uri, f.meta
	f.mu.Unlock()
	if !strings.Contains(meta, "<dc:title>Film &amp; Co.mp4</dc:title>") || !strings.Contains(meta, "http-get:*:video/mp4:") || !strings.HasSuffix(uri, ".mp4") {
		t.Fatal(meta, uri)
	}
	if r, err := http.Get(uri[:len(uri)-6] + "00.mp4"); err != nil || r.StatusCode != 404 {
		t.Fatal("a guessed address worked", err)
	}
	if err := e.castCommand("pause"); err != nil {
		t.Fatal(err)
	}
	until(t, "paused", 5, is("paused"))
	if err := e.castCommand("play"); err != nil {
		t.Fatal(err)
	}
	until(t, "playing again", 5, is("playing"))
	e.castCommand("stop")
	if e.cast.now() != nil {
		t.Fatal("still showing")
	}
	f.mu.Lock()
	if f.state != "STOPPED" {
		t.Fatal(f.state)
	}
	f.mu.Unlock()
	until(t, "the file server to go", 5, func() bool { _, err := http.Get(uri); return err != nil })
	// Turning the TV off by its own remote is noticed.
	e.castTo(x, 0, d.ID)
	until(t, "playing", 10, is("playing"))
	time.Sleep(150 * time.Millisecond)
	f.mu.Lock()
	f.state = "NO_MEDIA_PRESENT"
	f.bad = true
	f.mu.Unlock()
	until(t, "noticed", 5, func() bool { return e.cast.now() == nil })
	e.castTo(x, 0, d.ID)
	until(t, "said it can't", 10, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return strings.Contains(e.notice, "couldn’t play") })
	if e.cast.now() != nil || e.castTo(x, 0, "nope") == nil {
		t.Fatal("wrong")
	}
}

func fakeCast(t *testing.T) (addr string, got chan []byte, sent chan string) {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tm := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tm, tm, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: k}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got, sent = make(chan []byte, 9), make(chan string, 99)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				open, st := false, ""
				for {
					var l [4]byte
					if _, err := io.ReadFull(c, l[:]); err != nil {
						return
					}
					b := make([]byte, binary.BigEndian.Uint32(l[:]))
					io.ReadFull(c, b)
					m, err := decodeCast(b)
					var q struct {
						Type      string
						RequestID int
						AppID     string
						Media     struct{ ContentID, ContentType string }
					}
					if err != nil || json.Unmarshal([]byte(m.body), &q) != nil {
						return
					}
					say := func(ns, s string) { c.Write(castMsg{m.to, m.from, ns, s}.encode()) }
					media := func() {
						say(nsMedia, fmt.Sprintf(`{"type":"MEDIA_STATUS","requestId":%d,"status":[{"mediaSessionId":7,"playerState":"%s"}]}`, q.RequestID, st))
					}
					if q.Type != "PING" {
						sent <- q.Type + ">" + m.to
					}
					switch q.Type {
					case "PING":
						say(nsBeat, `{"type":"PONG"}`)
						say(nsBeat, `{"type":"PING"}`)
					case "LAUNCH":
						say(nsRecv, fmt.Sprintf(`{"type":"RECEIVER_STATUS","requestId":%d,"status":{}}`, q.RequestID))
						open = q.AppID == "CC1AD845"
					case "GET_STATUS":
						if open {
							say(nsRecv, fmt.Sprintf(`{"type":"RECEIVER_STATUS","requestId":%d,"status":{"applications":[{"appId":"CC1AD845","transportId":"web-1","sessionId":"s1"}]}}`, q.RequestID))
						}
					case "LOAD":
						st = "PLAYING"
						if r, err := http.Get(q.Media.ContentID); err == nil {
							b, _ := io.ReadAll(r.Body)
							r.Body.Close()
							got <- b
						}
						media()
					case "PAUSE":
						st = "PAUSED"
						media()
					case "PLAY":
						st = "PLAYING"
						media()
					}
				}
			}()
		}
	}()
	return ln.Addr().String(), got, sent
}

func TestChromecast(t *testing.T) {
	addr, got, sent := fakeCast(t)
	_, port, _ := net.SplitHostPort(addr)
	var pn uint16
	fmt.Sscan(port, &pn)
	answer(t, &ssdpAddr, func([]byte) []byte { return nil })
	answer(t, &mdnsAddr, func(q []byte) []byte {
		if !bytes.Contains(q, []byte("\x0b_googlecast\x04_tcp\x05local\x00\x00\x0c")) {
			return nil
		}
		b := []byte{0, 0, 0x84, 0, 0, 0, 0, 1, 0, 0, 0, 2}
		rr := func(name []byte, typ byte, d []byte) {
			b = append(append(b, name...), 0, typ, 0x80, 1, 0, 0, 0, 120, byte(len(d)>>8), byte(len(d)))
			b = append(b, d...)
		}
		rr([]byte("\x0b_googlecast\x04_tcp\x05local\x00"), 12, []byte("\x04cast\xc0\x0c"))
		rr([]byte("\x04cast\xc0\x0c"), 16, []byte("\x05id=ab\x10fn=Bedroom telly"))
		rr([]byte("\x04cast\xc0\x0c"), 33, append([]byte{0, 0, 0, 0, byte(pn >> 8), byte(pn)}, "\x04host\x05local\x00"...))
		return b
	})
	e, x, b := movie(t)
	d := pick(t, e, "Chromecast")
	if d.Name != "Bedroom telly" || d.addr.Port() != pn {
		t.Fatal(d)
	}
	if err := e.castTo(x, 0, d.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-got:
		if !bytes.Equal(v, b) {
			t.Fatal("wrong film", len(v))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("never fetched it")
	}
	is := func(s string) func() bool { return func() bool { v := e.cast.now(); return v != nil && v.State == s } }
	until(t, "playing", 10, is("playing"))
	if err := e.castCommand("pause"); err != nil {
		t.Fatal(err)
	}
	until(t, "paused", 5, is("paused"))
	if err := e.castCommand("play"); err != nil {
		t.Fatal(err)
	}
	e.castCommand("stop")
	all := ""
	until(t, "told to stop", 5, func() bool {
		for len(sent) > 0 {
			all += <-sent + " "
		}
		return strings.Contains(all, "STOP>receiver-0")
	})
	if !strings.Contains(all, "CONNECT>web-1 LOAD>web-1 PAUSE>web-1 PLAY>web-1") {
		t.Fatal(all)
	}
	for i := range 3000 { // junk from the network must never crash us
		q := rnd(i % 90)
		parseCast(q)
		decodeCast(q)
	}

}

func TestPickedSound(t *testing.T) {
	e, _, _ := mk(t)
	if e.setSound("x", rnd(500)) == nil || e.chosenSound() != "" {
		t.Fatal("took rubbish")
	}
	w := append([]byte("RIFF\x00\x00\x00\x00WAVEfmt "), rnd(500)...)
	if err := e.setSound("Neon Arp", w); err != nil {
		t.Fatal(err)
	}
	same(t, e.chosenSound(), w)
	if e.setSound("Chime", []byte("{}")); e.chosenSound() != "" {
		t.Fatal("should be built in again")
	}
}
