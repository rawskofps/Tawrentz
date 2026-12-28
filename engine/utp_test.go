package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func utpNode(t *testing.T) (*utpMux, netip.AddrPort, chan net.Conn) {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	m := newUTP(c)
	in := make(chan net.Conn, 50)
	m.accept = func(c net.Conn) { in <- c }
	go func() {
		b := make([]byte, 65536)
		for {
			n, from, err := c.ReadFromUDPAddrPort(b)
			if isClosed(err) {
				return
			}
			if err == nil && isUTP(b[:n]) {
				m.handle(b[:n], from)
			}
		}
	}()
	t.Cleanup(func() { m.close(); c.Close() })
	return m, c.LocalAddr().(*net.UDPAddr).AddrPort(), in
}

// badNet relays between two nodes, dropping, delaying, repeating and reordering.
func badNet(t *testing.T, to netip.AddrPort, loss float64, lag time.Duration) netip.AddrPort {
	c, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	c.SetReadBuffer(4 << 20)
	t.Cleanup(func() { c.Close() })
	var other atomic.Pointer[netip.AddrPort]
	go func() {
		b := make([]byte, 65536)
		for {
			n, from, err := c.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			dst := to
			if from == to {
				if p := other.Load(); p != nil {
					dst = *p
				}
			} else {
				other.Store(&from)
			}
			d := append([]byte(nil), b[:n]...)
			for k := 0; k < 1+rand.IntN(50)/49; k++ {
				if rand.Float64() >= loss {
					time.AfterFunc(lag+time.Duration(rand.IntN(4000))*time.Microsecond, func() { c.WriteToUDPAddrPort(d, dst) })
				}
			}
		}
	}()
	return c.LocalAddr().(*net.UDPAddr).AddrPort()
}

func swap(t *testing.T, a, b net.Conn, n int) {
	t.Helper()
	x, y := rnd(n), rnd(n/3+1)
	errs := make(chan error, 4)
	send := func(c net.Conn, d []byte) {
		for len(d) > 0 {
			k := min(len(d), 1+rand.IntN(40000))
			if _, err := c.Write(d[:k]); err != nil {
				errs <- err
				return
			}
			d = d[k:]
		}
		errs <- nil
	}
	recv := func(c net.Conn, want []byte) {
		g := make([]byte, len(want))
		c.SetReadDeadline(time.Now().Add(90 * time.Second))
		_, err := io.ReadFull(c, g)
		if err == nil && !bytes.Equal(g, want) {
			err = io.ErrNoProgress
		}
		errs <- err
	}
	go send(a, x)
	go send(b, y)
	go recv(b, x)
	go recv(a, y)
	for range 4 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

func TestUTPStream(t *testing.T) {
	for _, tc := range []struct {
		name string
		loss float64
		lag  time.Duration
		n    int
	}{{"clean", 0, 0, 30 << 20}, {"slow", 0, 40 * time.Millisecond, 6 << 20}, {"lossy", 0.02, 10 * time.Millisecond, 2 << 20}, {"awful", 0.12, 5 * time.Millisecond, 200 << 10}} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := utpNode(t)
			b, to, in := utpNode(t)
			if tc.loss+float64(tc.lag) > 0 {
				to = badNet(t, to, tc.loss, tc.lag)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			x, err := a.dial(ctx, to)
			if err != nil {
				t.Fatal(err)
			}
			y := <-in
			st := time.Now()
			swap(t, x, y, tc.n)
			d := time.Since(st).Seconds()
			t.Logf("%.1f MB/s", float64(tc.n)*4/3/1e6/d)
			x.Write([]byte("last words"))
			x.Close() // what was written must still arrive, then a clean end
			y.SetReadDeadline(time.Now().Add(20 * time.Second))
			if g, err := io.ReadAll(y); err != nil || string(g) != "last words" {
				t.Fatalf("%q %v", g, err)
			}
			y.Close()
			until(t, "both ends tidy up", 25, func() bool {
				a.mu.Lock()
				b.mu.Lock()
				defer a.mu.Unlock()
				defer b.mu.Unlock()
				return len(a.conns)+len(b.conns) == 0
			})
		})
	}
}

func TestUTPFailures(t *testing.T) {
	a, _, _ := utpNode(t)
	quiet, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer quiet.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
	defer cancel()
	if _, err := a.dial(ctx, quiet.LocalAddr().(*net.UDPAddr).AddrPort()); err == nil {
		t.Fatal("connected to nobody")
	}
	b, to, in := utpNode(t)
	x, err := a.dial(t.Context(), to)
	if err != nil {
		t.Fatal(err)
	}
	y := <-in
	x.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, err := x.Read(make([]byte, 1)); err != os.ErrDeadlineExceeded {
		t.Fatal(err)
	}
	// A reader that stops must hold the sender back, and carry on afterwards.
	big := rnd(3 << 20)
	go x.Write(big)
	time.Sleep(700 * time.Millisecond)
	c := y.(*utpConn)
	c.mu.Lock()
	held := len(c.buf) + c.oooBytes
	c.mu.Unlock()
	if held > utpRecvMax {
		t.Fatal("window ignored", held)
	}
	g := make([]byte, len(big))
	y.SetReadDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.ReadFull(y, g); err != nil || !bytes.Equal(g, big) {
		t.Fatal("after a pause:", err)
	}
	// The other side forgets us: our next packet gets a reset.
	b.mu.Lock()
	clear(b.conns)
	b.mu.Unlock()
	x.Write([]byte("hello?"))
	x.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := x.Read(g); err == nil || err == os.ErrDeadlineExceeded {
		t.Fatal("no reset:", err)
	}
	for range 20000 { // junk must not crash it
		j := rnd(rand.IntN(60))
		if len(j) > 1 {
			j[0] = byte(rand.IntN(6))<<4 | 1
			j[1] = byte(rand.IntN(3))
		}
		if isUTP(j) {
			a.handle(j, to)
		}
	}
}

// The packets a libutp peer would send, byte by byte, written without using our code.
func TestUTPWire(t *testing.T) {
	_, to, in := utpNode(t)
	c, _ := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(to))
	defer c.Close()
	be := binary.BigEndian
	pkt := func(typ byte, id, seq, ack uint16, d string) {
		b := make([]byte, 20)
		b[0] = typ<<4 | 1
		be.PutUint16(b[2:], id)
		be.PutUint32(b[4:], 12345)
		be.PutUint32(b[12:], 100000)
		be.PutUint16(b[16:], seq)
		be.PutUint16(b[18:], ack)
		c.Write(append(b, d...))
	}
	buf := make([]byte, 2000)
	next := func() []byte {
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		n, err := c.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		return buf[:n]
	}
	pkt(4, 65535, 1, 0, "") // SYN, with an id that wraps round
	r := next()
	if r[0] != 0x21 || be.Uint16(r[2:]) != 65535 || be.Uint16(r[18:]) != 1 {
		t.Fatalf("syn reply % x", r)
	}
	s := be.Uint16(r[16:])
	pkt(0, 0, 4, s-1, "cc") // third packet first
	r = next()
	if r[0] != 0x21 || r[1] != 1 || be.Uint16(r[18:]) != 1 || r[20] != 0 || r[21] != 4 || r[22] != 2 {
		t.Fatalf("selective ack % x", r)
	}
	pkt(0, 0, 2, s-1, "aa")
	pkt(0, 0, 3, s-1, "bb")
	y := <-in
	g := make([]byte, 6)
	if io.ReadFull(y, g); string(g) != "aabbcc" {
		t.Fatalf("%q", g)
	}
	y.Write([]byte("reply"))
	for {
		if r = next(); r[0]>>4 == 0 {
			break
		}
	}
	if be.Uint16(r[16:]) != s || be.Uint16(r[2:]) != 65535 || be.Uint16(r[18:]) != 4 || string(r[20:]) != "reply" {
		t.Fatalf("first data must reuse the reply's number: % x", r)
	}
	pkt(1, 0, 5, s, "") // FIN
	y.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := y.Read(g); err != io.EOF {
		t.Fatal(err)
	}
}

func TestUTPSwarm(t *testing.T) {
	r, _, _ := mk(t)
	boot := "127.0.0.1:" + itoa(r.port)
	a, _, da := mk(t, boot)
	b, _, db := mk(t, boot)
	b.noTCP.Store(true)
	a.ln.Close() // nobody can reach the seed over TCP
	data := rnd(25<<20 + 99)
	os.WriteFile(filepath.Join(da, "u.iso"), data, 0o644)
	x, err := a.addFile(build("u.iso", 256<<10, "", false, tf{"", data}))
	must(t, x, err)
	until(t, "seed", 10, status(x, "seeding"))
	y, err := b.addText("magnet:?xt=urn:btih:" + x.hex())
	must(t, y, err)
	until(t, "download over uTP alone", 90, status(y, "seeding"))
	same(t, filepath.Join(db, "u.iso"), data)
}

// One packet goes missing while everything after it fills the whole window.
func TestUTPMissingHead(t *testing.T) {
	a, _, _ := utpNode(t)
	_, to, in := utpNode(t)
	c, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer c.Close()
	c.SetReadBuffer(4 << 20)
	var victim, tries, passed int
	go func() {
		b := make([]byte, 2000)
		var from netip.AddrPort
		for {
			n, f, err := c.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			dst := from
			if f != to {
				from, dst = f, to
				seq := int(binary.BigEndian.Uint16(b[16:]))
				if b[0]>>4 == utpData {
					if passed++; passed == 1500 {
						victim = seq
					}
					if victim != 0 && seq == victim {
						if tries++; tries < 4 { // lose it, and the first few repeats
							continue
						}
					}
				}
			}
			c.WriteToUDPAddrPort(b[:n], dst)
		}
	}()
	x, err := a.dial(t.Context(), c.LocalAddr().(*net.UDPAddr).AddrPort())
	if err != nil {
		t.Fatal(err)
	}
	y := <-in
	big := rnd(8 << 20)
	go x.Write(big)
	g := make([]byte, len(big))
	y.SetReadDeadline(time.Now().Add(25 * time.Second))
	if n, err := io.ReadFull(y, g); err != nil || !bytes.Equal(g, big) {
		t.Fatal("froze after", n, err)
	}
}
