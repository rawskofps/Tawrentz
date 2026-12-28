package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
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

func init() { allowLocal = true }

func mk(t *testing.T, boot ...string) (*Engine, string, string) {
	d, dl := t.TempDir(), t.TempDir()
	e, err := newEngine(d, dl, boot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { kill(e) })
	return e, d, dl
}
func kill(e *Engine) {
	e.ln.Close()
	e.dht.c.Close()
	for _, x := range e.list() {
		x.stop()
	}
}

type tf struct {
	path string
	data []byte
}

func rnd(n int) []byte { b := make([]byte, n); rand.Read(b); return b }

func build(name string, pl int, tr string, private bool, files ...tf) []byte {
	var all []byte
	info := map[string]any{"name": name, "piece length": pl}
	if len(files) == 1 && files[0].path == "" {
		all = files[0].data
		info["length"] = len(all)
	} else {
		var l []any
		for _, f := range files {
			var p []any
			for _, x := range strings.Split(f.path, "|") {
				p = append(p, x)
			}
			l = append(l, map[string]any{"length": len(f.data), "path": p})
			all = append(all, f.data...)
		}
		info["files"] = l
	}
	if private {
		info["private"] = 1
	}
	var h []byte
	for i := 0; i < len(all); i += pl {
		s := sha1.Sum(all[i:min(len(all), i+pl)])
		h = append(h, s[:]...)
	}
	info["pieces"] = h
	m := map[string]any{"info": info}
	if tr != "" {
		m["announce"] = tr
	}
	return bencode(m)
}

func tracker(t *testing.T) (string, *sync.Map) {
	var mu sync.Mutex
	sw := map[string]map[string][]byte{}
	ev := &sync.Map{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		defer mu.Unlock()
		h := q.Get("info_hash")
		if len(h) != 20 || len(q.Get("peer_id")) != 20 {
			t.Errorf("bad announce %q", r.URL)
		}
		if q.Get("event") != "" {
			ev.Store(q.Get("event"), true)
		}
		var peers []byte
		for id, p := range sw[h] {
			if id != q.Get("peer_id") {
				peers = append(peers, p...)
			}
		}
		if sw[h] == nil {
			sw[h] = map[string][]byte{}
		}
		sw[h][q.Get("peer_id")] = binary.BigEndian.AppendUint16([]byte{127, 0, 0, 1}, uint16(atoi(q.Get("port"))))
		w.Write(bencode(map[string]any{"interval": 60, "peers": peers}))
	}))
	t.Cleanup(s.Close)
	return s.URL + "/announce", ev
}

func until(t *testing.T, what string, sec int, f func() bool) {
	t.Helper()
	for i := 0; i < sec*20; i++ {
		if f() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("timed out: " + what)
}
func status(x *Torrent, s string) func() bool { return func() bool { return x.view().Status == s } }

func must(t *testing.T, x *Torrent, err error) *Torrent {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return x
}
func same(t *testing.T, p string, b []byte) {
	t.Helper()
	g, err := os.ReadFile(p)
	if err != nil || !bytes.Equal(g, b) {
		t.Fatalf("%s differs: %v (%d vs %d bytes)", p, err, len(g), len(b))
	}
}

func TestSwarm(t *testing.T) {
	tr, ev := tracker(t)
	a, _, da := mk(t)
	b, bd, db := mk(t)
	c, _, dc := mk(t)
	big, small := rnd(40<<20+12345), rnd(777)
	tor := build("My Files", 256<<10, tr, false, tf{"one.bin", big}, tf{"empty", nil}, tf{"sub|two.txt", small})
	os.MkdirAll(filepath.Join(da, "My Files/sub"), 0o755)
	os.WriteFile(filepath.Join(da, "My Files/one.bin"), big, 0o644)
	os.WriteFile(filepath.Join(da, "My Files/sub/two.txt"), small, 0o644)
	x, err := a.addFile(tor)
	must(t, x, err)
	until(t, "seed", 20, status(x, "seeding"))
	if _, err := a.addFile(tor); err != errDup {
		t.Fatal("duplicate not caught")
	}
	// b joins by magnet, over the tracker; an unrelated "My Files" is in the way
	os.MkdirAll(filepath.Join(db, "My Files"), 0o755)
	os.WriteFile(filepath.Join(db, "My Files/one.bin"), []byte("precious"), 0o644)
	y, err := b.addText(x.magnet())
	must(t, y, err)
	until(t, "magnet download", 60, status(y, "seeding"))
	same(t, filepath.Join(db, "My Files/one.bin"), []byte("precious"))
	same(t, filepath.Join(db, "My Files 2/one.bin"), big)
	same(t, filepath.Join(db, "My Files 2/sub/two.txt"), small)
	same(t, filepath.Join(db, "My Files 2/empty"), nil)
	z, err := c.addFile(tor)
	must(t, z, err)
	until(t, "second download", 60, status(z, "seeding"))
	same(t, filepath.Join(dc, "My Files/one.bin"), big)
	until(t, "completed event", 5, func() bool { _, ok := ev.Load("completed"); return ok })
	// restart b: still complete, and it notices missing files
	b.save()
	kill(b)
	b2, err := newEngine(bd, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := b2.list()[0].view(); v.Status != "seeding" || v.Progress != 1 {
		t.Fatalf("after restart: %+v", v)
	}
	b2.save()
	kill(b2)
	os.RemoveAll(filepath.Join(db, "My Files 2"))
	b3, _ := newEngine(bd, db, nil)
	defer kill(b3)
	if v := b3.list()[0].view(); v.Status != "error" {
		t.Fatalf("missing files: %+v", v)
	}
}

func TestDHTAndResume(t *testing.T) {
	r, _, _ := mk(t) // bootstrap node
	boot := fmt.Sprintf("127.0.0.1:%d", r.port)
	a, _, da := mk(t, boot)
	b, bd, db := mk(t, boot)
	data := rnd(12 << 20)
	os.WriteFile(filepath.Join(da, "f.iso"), data, 0o644)
	x, err := a.addFile(build("f.iso", 64<<10, "", false, tf{"", data}))
	must(t, x, err)
	until(t, "seed", 10, status(x, "seeding"))
	b.set.Down = 3000
	b.limits()
	y, err := b.addText("magnet:?xt=urn:btih:" + x.hex())
	must(t, y, err)
	until(t, "partial over DHT", 80, func() bool { return y.view().Progress > 0.4 })
	y.stop()
	time.Sleep(300 * time.Millisecond)
	p := y.view().Progress
	if p >= 1 {
		t.Fatal("limiter had no effect")
	}
	b.save()
	kill(b)
	b2, _ := newEngine(bd, db, []string{boot})
	defer kill(b2)
	y = b2.list()[0]
	if v := y.view(); v.Status != "paused" || v.Progress < p {
		t.Fatalf("resume state %+v, wanted %v", v, p)
	}
	b2.set.Down = 0
	b2.limits()
	y.mu.Lock()
	y.addPeers([]netip.AddrPort{netip.MustParseAddrPort(fmt.Sprintf("127.0.0.1:%d", a.port))}, true)
	y.mu.Unlock()
	y.start()
	until(t, "finish", 60, status(y, "seeding"))
	same(t, filepath.Join(db, "f.iso"), data)
	if y.view().Name != "f.iso" {
		t.Fatal("name")
	}
}

// A hand-rolled peer that shares no code with the client's peer logic.
func fakeSeed(t *testing.T, hash [20]byte, data []byte, pl int, corrupt bool) netip.AddrPort {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				hs := make([]byte, 68)
				if _, err := io.ReadFull(c, hs); err != nil || hs[0] != 19 || !bytes.Equal(hs[28:48], hash[:]) {
					t.Error("bad handshake")
					return
				}
				c.Write([]byte("\x13BitTorrent protocol\x00\x00\x00\x00\x00\x00\x00\x00" + string(hash[:]) + "-FK0001-" + string(rnd(12))))
				n := (len(data) + pl - 1) / pl
				bf := make([]byte, (n+7)/8)
				for i := 0; i < n; i++ {
					bf[i/8] |= 128 >> (i % 8)
				}
				msg := func(id byte, b []byte) {
					c.Write(append(append(binary.BigEndian.AppendUint32(nil, uint32(len(b)+1)), id), b...))
				}
				msg(5, bf)
				for {
					var l uint32
					if binary.Read(c, binary.BigEndian, &l) != nil {
						return
					}
					if l == 0 {
						continue
					}
					b := make([]byte, l)
					if _, err := io.ReadFull(c, b); err != nil {
						return
					}
					switch b[0] {
					case 20:
						t.Error("extended message to a peer without extensions")
					case 2:
						msg(1, nil)
					case 6:
						i, o, ln := binary.BigEndian.Uint32(b[1:]), binary.BigEndian.Uint32(b[5:]), binary.BigEndian.Uint32(b[9:])
						s := int(i)*pl + int(o)
						d := append([]byte(nil), data[s:s+int(ln)]...)
						if corrupt {
							d[0] ^= 1
						}
						msg(7, append(append([]byte(nil), b[1:9]...), d...))
					}
				}
			}()
		}
	}()
	return netip.MustParseAddrPort(ln.Addr().String())
}

func TestCorruptPeer(t *testing.T) {
	a, _, da := mk(t)
	data := rnd(5<<20 + 17)
	tor := build("x.bin", 128<<10, "", false, tf{"", data})
	src, _ := parseTorrent(tor)
	bad, good := fakeSeed(t, src.Hash, data, 128<<10, true), fakeSeed(t, src.Hash, data, 128<<10, false)
	src.Peers = []string{bad.String()}
	x, err := a.add(src)
	must(t, x, err)
	until(t, "ban", 20, func() bool { x.mu.Lock(); defer x.mu.Unlock(); return x.known(bad).banned })
	if x.view().Done != 0 {
		t.Fatal("accepted corrupt data")
	}
	x.mu.Lock()
	x.addPeers([]netip.AddrPort{good}, true)
	x.mu.Unlock()
	until(t, "finish from good peer", 30, status(x, "seeding"))
	same(t, filepath.Join(da, "x.bin"), data)
}

func TestHostileNames(t *testing.T) {
	a, _, da := mk(t)
	out := t.TempDir()
	os.Symlink(out, filepath.Join(da, "link"))
	data := rnd(40000)
	tor := build("../../evil", 16384, "", false, tf{"..|..|a", data[:20000]}, tf{"/etc|b", data[20000:]})
	src, err := parseTorrent(tor)
	if err != nil {
		t.Fatal(err)
	}
	src.Peers = []string{fakeSeed(t, src.Hash, data, 16384, false).String()}
	x, err := a.add(src)
	must(t, x, err)
	until(t, "finish", 20, status(x, "seeding"))
	same(t, filepath.Join(da, src.Info.Name, "_", "_", "a"), data[:20000])
	if strings.Contains(src.Info.Name, "/") {
		t.Fatal(src.Info.Name)
	}
	st := &Storage{dir: da, name: "link", info: src.Info}
	if st.write(0, data) == nil {
		t.Fatal("wrote through a symlink out of the folder")
	}
	for _, s := range []string{"", "d", "d4:infod", "i", "l", "99999999999:", "d4:infoi5ee", "d4:infod6:lengthi-5e12:piece lengthi0e6:pieces0:ee"} {
		if _, err := parseTorrent([]byte(s)); err == nil {
			t.Fatalf("accepted %q", s)
		}
	}
}

func TestUDPTracker(t *testing.T) {
	c, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer c.Close()
	go func() {
		b := make([]byte, 2048)
		for {
			n, from, err := c.ReadFromUDP(b)
			if err != nil {
				return
			}
			if n == 16 && binary.BigEndian.Uint64(b) == 0x41727101980 {
				c.WriteToUDP(append(append([]byte{0, 0, 0, 0}, b[12:16]...), "CONNID00"...), from)
			} else if n >= 98 && string(b[:8]) == "CONNID00" && binary.BigEndian.Uint32(b[80:]) == 2 && binary.BigEndian.Uint16(b[96:]) == 7777 {
				r := append([]byte{0, 0, 0, 1}, b[12:16]...)
				r = append(r, 0, 0, 7, 8, 0, 0, 0, 1, 0, 0, 0, 1, 5, 6, 7, 8, 0x1a, 0xe1)
				c.WriteToUDP(r, from)
			}
		}
	}()
	p, iv, err := announce(t.Context(), "udp://"+c.LocalAddr().String()+"/announce", announceReq{port: 7777, event: "started", want: 50})
	if err != nil || len(p) != 1 || p[0].String() != "5.6.7.8:6881" || iv != 1800*time.Second {
		t.Fatal(p, iv, err)
	}
}

func TestMagnet(t *testing.T) {
	h := rnd(20)
	s, err := parseMagnet("magnet:?xt=urn:btih:" + strings.ToUpper(hex.EncodeToString(h)) + "&dn=A+B&tr=udp%3A%2F%2Fx.y%3A80&tr=file%3A%2F%2F%2Fetc")
	if err != nil || !bytes.Equal(s.Hash[:], h) || s.Name != "A B" || len(s.Trackers) != 1 {
		t.Fatal(s, err)
	}
	for _, b := range []string{"magnet:?xt=urn:btih:123", "magnet:", "http://x", "magnet:?xt=urn:btmh:1220aa"} {
		if _, err := parseMagnet(b); err == nil {
			t.Fatal("accepted " + b)
		}
	}
}
