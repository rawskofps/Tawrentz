package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestKeepsSeeding(t *testing.T) {
	a, ad, da := mk(t)
	data := rnd(3<<20 + 1)
	f, away := filepath.Join(da, "s.bin"), filepath.Join(t.TempDir(), "s.bin")
	os.WriteFile(f, data, 0o644)
	tor := build("s.bin", 64<<10, "", false, tf{"", data})
	x, err := a.addFile(tor)
	must(t, x, err)
	until(t, "seed", 10, status(x, "seeding"))
	// a one-off read problem doesn't stop it
	x.readFailed()
	if s := x.view().Status; s != "seeding" {
		t.Fatal("stopped for nothing:", s)
	}
	// Thousands of dead addresses must not crowd out the living.
	x.mu.Lock()
	var junk []netip.AddrPort
	for i := range 5000 {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], 0xF0000000+uint32(i)) // unreachable
		junk = append(junk, netip.AddrPortFrom(netip.AddrFrom4(b), 9))
	}
	x.addPeers(junk[:2990], true)
	for _, i := range x.addrs {
		i.fails = 9
		i.next = time.Now().Add(time.Hour)
	}
	x.addPeers(junk[2990:], true)
	n := len(x.addrs)
	last := x.addrs[junk[4999]] != nil
	x.mu.Unlock()
	if n > maxAddrs || !last {
		t.Fatal("new people shut out:", n, last)
	}
	// The drive goes away while someone is downloading, and comes back.
	os.Rename(f, away)
	x.readFailed()
	if s := x.view(); s.Status != "error" || !s.Complete {
		t.Fatalf("%+v", s)
	}
	a.save()
	kill(a)
	a2, err := newEngine(ad, da, nil) // the app restarts with the drive still missing
	if err != nil {
		t.Fatal(err)
	}
	defer kill(a2)
	x = a2.list()[0]
	if s := x.view(); s.Status != "error" || s.Progress != 1 {
		t.Fatalf("%+v", s)
	}
	os.Rename(away, f)
	until(t, "carries on by itself", 15, status(x, "seeding"))
	b, _, db := mk(t)
	src, _ := parseTorrent(tor)
	src.Peers = []string{fmt.Sprintf("127.0.0.1:%d", a2.port)}
	y, err := b.add(src)
	must(t, y, err)
	until(t, "someone can download from it", 20, status(y, "seeding"))
	same(t, filepath.Join(db, "s.bin"), data)
	if backoff(1000, time.Minute) != 2*time.Hour {
		t.Fatal("gives up on people for too long")
	}
}

// A plain downloader written without our peer code: it must be greeted properly
// and be sent what it asks for.
func TestUploadsToStrangers(t *testing.T) {
	a, _, da := mk(t)
	data := rnd(1 << 20)
	os.WriteFile(filepath.Join(da, "g.bin"), data, 0o644)
	tor := build("g.bin", 256<<10, "", false, tf{"", data})
	x, err := a.addFile(tor)
	must(t, x, err)
	until(t, "seed", 10, status(x, "seeding"))
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", a.port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(15 * time.Second))
	c.Write([]byte("\x13BitTorrent protocol\x00\x00\x00\x00\x00\x10\x00\x00" + string(x.hash[:]) + "-XX0001-abcdefghijkl"))
	io.ReadFull(c, make([]byte, 68))
	be := binary.BigEndian
	next := func() []byte {
		for {
			var l [4]byte
			if _, err := io.ReadFull(c, l[:]); err != nil {
				t.Fatal(err)
			}
			if n := be.Uint32(l[:]); n > 0 {
				b := make([]byte, n)
				io.ReadFull(c, b)
				return b
			}
		}
	}
	if b := next(); b[0] != 5 || b[1] != 0xf0 {
		t.Fatalf("the first message must list the pieces, got % x", b[:2])
	}
	c.Write([]byte{0, 0, 0, 1, 2}) // interested
	for next()[0] != 1 {
	}
	got := make([]byte, len(data))
	for i := range 64 {
		r := []byte{0, 0, 0, 13, 6}
		for _, v := range []int{i / 16, i % 16 * 16384, 16384} {
			r = be.AppendUint32(r, uint32(v))
		}
		c.Write(r)
	}
	for n := 0; n < 64; {
		if b := next(); b[0] == 7 {
			copy(got[int(be.Uint32(b[1:]))*(256<<10)+int(be.Uint32(b[5:])):], b[9:])
			n++
		}
	}
	if !bytes.Equal(got, data) {
		t.Fatal("sent the wrong data")
	}
	if v := x.view(); v.Uploaded != int64(len(data)) || v.Takers != 1 {
		t.Fatalf("%+v", v)
	}
	// someone who already has it all isn't worth calling while we're sharing
	x.mu.Lock()
	s := netip.MustParseAddrPort("127.0.0.1:9")
	x.known(s).seed = true
	x.connect()
	busy := x.addrs[s].busy
	x.mu.Unlock()
	if busy {
		t.Fatal("called another seed")
	}
}
