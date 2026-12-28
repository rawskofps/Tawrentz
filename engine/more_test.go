package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEncryption(t *testing.T) {
	hash := [20]byte(rnd(20))
	find := func(m func([20]byte) bool) ([20]byte, bool) {
		for _, h := range [][20]byte{[20]byte(rnd(20)), hash} {
			if m(h) {
				return h, true
			}
		}
		return hash, false
	}
	pair := func() (net.Conn, net.Conn) {
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		defer ln.Close()
		a, _ := net.Dial("tcp", ln.Addr().String())
		b, _ := ln.Accept()
		for _, c := range []net.Conn{a, b} {
			c.SetDeadline(time.Now().Add(20 * time.Second))
			t.Cleanup(func() { c.Close() })
		}
		return a, b
	}
	for range 30 { // the padding is random, so try plenty
		a, b := pair()
		type r struct {
			c   net.Conn
			err error
		}
		ch := make(chan r, 1)
		go func() {
			st := make([]byte, 20)
			io.ReadFull(b, st)
			c, err := mseAccept(b, st, find)
			ch <- r{c, err}
		}()
		x, err := mseDial(a, hash, []byte("first words"))
		if err != nil {
			t.Fatal(err)
		}
		y := <-ch
		if y.err != nil {
			t.Fatal(y.err)
		}
		g := make([]byte, 11)
		if io.ReadFull(y.c, g); string(g) != "first words" {
			t.Fatalf("%q", g)
		}
		swap(t, x, y.c, 50000)
	}
	a, b := pair() // someone asking for a torrent we don't have, and plain noise
	go func(a net.Conn) { mseDial(a, [20]byte(rnd(20)), nil); a.Close() }(a)
	st := make([]byte, 20)
	io.ReadFull(b, st)
	if _, err := mseAccept(b, st, find); err == nil {
		t.Fatal("accepted an unknown torrent")
	}
	a, b = pair()
	go func() { a.Write(rnd(3000)) }()
	if _, err := mseAccept(b, nil, find); err == nil {
		t.Fatal("accepted noise")
	}
}

func TestEncryptedSwarm(t *testing.T) {
	for _, utp := range []bool{false, true} {
		a, _, da := mk(t)
		b, _, db := mk(t)
		a.plainOff.Store(true)
		b.noTCP.Store(utp) // the seed hangs up on anything unencrypted
		data := rnd(6<<20 + 5)
		os.WriteFile(filepath.Join(da, "e.bin"), data, 0o644)
		tor := build("e.bin", 128<<10, "", false, tf{"", data})
		x, err := a.addFile(tor)
		must(t, x, err)
		until(t, "seed", 10, status(x, "seeding"))
		src, _ := parseTorrent(tor)
		src.Peers = []string{fmt.Sprintf("127.0.0.1:%d", a.port)}
		y, err := b.add(src)
		must(t, y, err)
		until(t, fmt.Sprint("encrypted download, utp=", utp), 40, status(y, "seeding"))
		same(t, filepath.Join(db, "e.bin"), data)
	}
}

func TestQueue(t *testing.T) {
	a, ad, da := mk(t)
	b, bd, db := mk(t)
	a.upLim.set(1500000)
	b.set.Queue = 2
	var l []*Torrent
	for i := range 4 {
		data := rnd(2 << 20)
		n := fmt.Sprintf("q%d.bin", i)
		os.WriteFile(filepath.Join(da, n), data, 0o644)
		tor := build(n, 64<<10, "", false, tf{"", data})
		x, err := a.addFile(tor)
		must(t, x, err)
		until(t, "seed", 10, status(x, "seeding"))
		src, _ := parseTorrent(tor)
		src.Peers = []string{fmt.Sprintf("127.0.0.1:%d", a.port)}
		y, err := b.add(src)
		must(t, y, err)
		l = append(l, y)
		time.Sleep(20 * time.Millisecond)
	}
	st := func() string {
		s := ""
		for _, x := range l {
			s += x.view().Status[:1]
		}
		return s
	}
	until(t, "two run and two wait", 5, func() bool { return st() == "ddqq" })
	l[2].mu.Lock()
	l[2].force = true
	l[2].mu.Unlock()
	l[2].request()
	until(t, "download now jumps the line", 3, func() bool { return st() == "dddq" })
	l[3].stop()
	b.set.Queue = 1
	b.schedule(true)
	if s := st(); s != "dqdp" {
		t.Fatal("after lowering the limit:", s)
	}
	l[3].request()
	b.save()
	kill(b)
	b2, _ := newEngine(bd, db, nil)
	defer kill(b2)
	n := map[string]int{}
	for _, x := range b2.list() {
		n[x.view().Status]++
		x.mu.Lock()
		x.addPeers([]netip.AddrPort{netip.MustParseAddrPort(fmt.Sprintf("127.0.0.1:%d", a.port))}, true)
		x.mu.Unlock()
	}
	if n["downloading"] != 1 || n["queued"] != 3 {
		t.Fatal("after a restart:", n)
	}
	a.upLim.set(0)
	until(t, "all finish in turn", 60, func() bool {
		for _, x := range b2.list() {
			if x.view().Status != "seeding" {
				return false
			}
		}
		return true
	})
	_ = ad
}

func TestWatch(t *testing.T) {
	a, _, da := mk(t)
	b, _, _ := mk(t)
	film := rnd(16 << 20)
	other := rnd(8 << 20)
	os.MkdirAll(filepath.Join(da, "Film"), 0o755)
	os.WriteFile(filepath.Join(da, "Film/extras.zip"), other, 0o644)
	os.WriteFile(filepath.Join(da, "Film/film.mkv"), film, 0o644)
	tor := build("Film", 256<<10, "", false, tf{"extras.zip", other}, tf{"film.mkv", film})
	x, err := a.addFile(tor)
	must(t, x, err)
	until(t, "seed", 10, status(x, "seeding"))
	b.downLim.set(4000000)
	src, _ := parseTorrent(tor)
	src.Peers = []string{fmt.Sprintf("127.0.0.1:%d", a.port)}
	y, err := b.add(src)
	must(t, y, err)
	until(t, "ready", 5, status(y, "downloading"))
	old := openPlayer
	defer func() { openPlayer = old }()
	opened := make(chan string, 5)
	openPlayer = func(u string) error { opened <- u; return nil }
	srv := httptest.NewServer(b.handler("tok"))
	defer srv.Close()
	b.base, b.streamKey = srv.URL, "secret"
	if _, err := b.play(y, 0); err == nil {
		t.Fatal("offered to play a zip")
	}
	b.play(y, 1)
	b.play(y, 1) // clicking twice opens it once
	var u string
	select {
	case u = <-opened:
	case <-time.After(20 * time.Second):
		t.Fatal("player never opened")
	}
	if p := y.view().Progress; p > 0.75 {
		t.Fatal("opened too late", p)
	}
	get := func(u, rng string) (*http.Response, []byte) {
		q, _ := http.NewRequest("GET", u, nil)
		if rng != "" {
			q.Header.Set("Range", rng)
		}
		r, err := http.DefaultClient.Do(q)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		g, _ := io.ReadAll(r.Body)
		return r, g
	}
	r, g := get(u, "bytes=12000000-12999999") // skip ahead
	if r.StatusCode != 206 || !bytes.Equal(g, film[12000000:13000000]) || r.Header.Get("Content-Type") != "video/x-matroska" {
		t.Fatal(r.Status, len(g), r.Header)
	}
	if y.view().Complete {
		t.Fatal("skipping ahead waited for everything")
	}
	if _, g = get(u, ""); !bytes.Equal(g, film) {
		t.Fatal("whole film differs")
	}
	for _, bad := range []string{strings.Replace(u, "secret", "guess", 1), strings.Replace(u, "/1/", "/0/", 1), strings.Replace(u, "/1/", "/9/", 1)} {
		if r, _ := get(bad, ""); r.StatusCode != 404 {
			t.Fatal(bad, r.Status)
		}
	}
	until(t, "everything else arrives too", 30, status(y, "seeding"))
	if len(opened) != 0 {
		t.Fatal("opened twice")
	}
}

func TestNATPMP(t *testing.T) {
	c, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer c.Close()
	var mu sync.Mutex
	var log []string
	refuse := false
	go func() {
		b := make([]byte, 100)
		for {
			n, from, err := c.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			be := binary.BigEndian
			mu.Lock()
			log = append(log, fmt.Sprint(n, b[1], be.Uint16(b[4:]), be.Uint16(b[6:]), be.Uint32(b[8:])))
			r := make([]byte, 16)
			r[1] = 128 + b[1]
			if refuse {
				r[3] = 2
			}
			mu.Unlock()
			copy(r[8:], b[4:6])
			be.PutUint16(r[10:], 7001) // a different port from the one asked for
			c.WriteToUDPAddrPort(r, from)
		}
	}()
	gw := c.LocalAddr().(*net.UDPAddr).AddrPort()
	if p, err := natPMP(t.Context(), gw, 5000, 5000, time.Hour); p != 7001 || err != nil {
		t.Fatal(p, err)
	}
	natPMP(t.Context(), gw, 5000, 0, 0)
	mu.Lock()
	if s := strings.Join(log, "; "); s != "12 2 5000 5000 3600; 12 1 5000 7001 3600; 12 2 5000 0 0; 12 1 5000 0 0" {
		t.Fatal(s)
	}
	refuse = true
	mu.Unlock()
	if _, err := natPMP(t.Context(), gw, 5000, 5000, time.Hour); err == nil {
		t.Fatal("a refusal counted as success")
	}
}

func TestUPnP(t *testing.T) {
	var mu sync.Mutex
	maps := map[string]string{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/desc.xml" {
			io.WriteString(w, `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device><deviceList><device><deviceList><device><serviceList><service><serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType><controlURL>/ctl</controlURL></service></serviceList></device></deviceList></device></deviceList></device></root>`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		tag := func(n string) string {
			_, x, _ := strings.Cut(string(b), "<"+n+">")
			x, _, _ = strings.Cut(x, "<")
			return x
		}
		mu.Lock()
		defer mu.Unlock()
		k := tag("NewProtocol") + tag("NewExternalPort")
		switch r.Header.Get("SOAPAction") {
		case `"urn:schemas-upnp-org:service:WANIPConnection:1#AddPortMapping"`:
			if tag("NewLeaseDuration") != "0" { // a router that only does permanent ones
				w.WriteHeader(500)
				io.WriteString(w, "<errorCode>725</errorCode>")
				return
			}
			maps[k] = tag("NewInternalClient") + ":" + tag("NewInternalPort")
		case `"urn:schemas-upnp-org:service:WANIPConnection:1#DeletePortMapping"`:
			delete(maps, k)
		default:
			w.WriteHeader(400)
		}
	}))
	defer s.Close()
	c, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer c.Close()
	old := ssdpAddr
	ssdpAddr = c.LocalAddr().String()
	defer func() { ssdpAddr = old }()
	go func() {
		b := make([]byte, 2000)
		for {
			n, from, err := c.ReadFromUDP(b)
			if err != nil {
				return
			}
			if strings.HasPrefix(string(b[:n]), "M-SEARCH * HTTP/1.1\r\n") {
				c.WriteToUDP([]byte("HTTP/1.1 200 OK\r\nLOCATION: http://203.0.113.9/evil.xml\r\n\r\n"), from) // not itself: must be ignored
				c.WriteToUDP([]byte("HTTP/1.1 200 OK\r\nLOCATION: "+s.URL+"/desc.xml\r\n\r\n"), from)
			}
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p, undo, err := upnp(ctx, 6001)
	if err != nil || p != 6001 {
		t.Fatal(p, err)
	}
	mu.Lock()
	if len(maps) != 2 || !strings.HasSuffix(maps["TCP6001"], ":6001") || maps["TCP6001"] != maps["UDP6001"] {
		t.Fatal(maps)
	}
	mu.Unlock()
	undo(t.Context())
	mu.Lock()
	defer mu.Unlock()
	if len(maps) != 0 {
		t.Fatal("left open:", maps)
	}
}
