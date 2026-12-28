package main

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"net"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// A compact mainline DHT node (BEP 5, IPv4).
type dhtNode struct {
	id   [20]byte
	addr netip.AddrPort
	seen time.Time
	bad  int
}

type DHT struct {
	mute      atomic.Bool // the VPN is off, so say nothing
	mu        sync.Mutex
	id        [20]byte
	c         *net.UDPConn
	nodes     map[netip.AddrPort]*dhtNode
	pend      map[string]*dhtCall
	store     map[[20]byte]map[netip.AddrPort]time.Time
	secret    [16]byte
	tid       uint16
	bootstrap []string
	port      func() int
	utp       *utpMux
}

type dhtCall struct {
	addr netip.AddrPort
	ch   chan map[string]any
}

func newDHT(c *net.UDPConn, utp *utpMux, port func() int, saved []string, boot []string) *DHT {
	d := &DHT{c: c, utp: utp, port: port, nodes: map[netip.AddrPort]*dhtNode{}, pend: map[string]*dhtCall{},
		store: map[[20]byte]map[netip.AddrPort]time.Time{}, bootstrap: boot}
	rand.Read(d.id[:])
	rand.Read(d.secret[:])
	go d.read()
	go func() {
		for _, s := range saved {
			if a, err := netip.ParseAddrPort(s); err == nil {
				go d.query(a, "find_node", map[string]any{"target": d.id[:]})
			}
		}
		time.Sleep(3 * time.Second)
		for {
			if d.count() < 100 {
				d.lookup(context.Background(), d.id, false, nil)
			}
			d.expire()
			wait := 5 * time.Minute
			if d.count() < 8 {
				wait = 20 * time.Second
			}
			time.Sleep(wait)
		}
	}()
	return d
}

func (d *DHT) count() int { d.mu.Lock(); defer d.mu.Unlock(); return len(d.nodes) }

func (d *DHT) expire() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for a, n := range d.nodes {
		if time.Since(n.seen) > 30*time.Minute {
			delete(d.nodes, a)
		}
	}
	for h, m := range d.store {
		for a, t := range m {
			if time.Since(t) > 45*time.Minute {
				delete(m, a)
			}
		}
		if len(m) == 0 {
			delete(d.store, h)
		}
	}
}

func (d *DHT) saved() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := []string{}
	for a := range d.nodes {
		if out = append(out, a.String()); len(out) >= 100 {
			break
		}
	}
	return out
}

func (d *DHT) add(id string, a netip.AddrPort) { // caller holds mu
	if len(id) != 20 || a.Port() == 0 {
		return
	}
	n := d.nodes[a]
	if n == nil {
		if len(d.nodes) >= 1000 {
			for k := range d.nodes { // random eviction keeps the table spread out
				delete(d.nodes, k)
				break
			}
		}
		n = &dhtNode{addr: a}
		d.nodes[a] = n
	}
	copy(n.id[:], id)
	n.seen, n.bad = time.Now(), 0
}

func closer(a, b, target *[20]byte) bool {
	for i := range target {
		x, y := a[i]^target[i], b[i]^target[i]
		if x != y {
			return x < y
		}
	}
	return false
}

func (d *DHT) closest(target [20]byte, k int) []*dhtNode { // caller holds mu
	l := make([]*dhtNode, 0, len(d.nodes))
	for _, n := range d.nodes {
		l = append(l, n)
	}
	sort.Slice(l, func(i, j int) bool { return closer(&l[i].id, &l[j].id, &target) })
	return l[:min(k, len(l))]
}

func (d *DHT) token(a netip.Addr) string {
	h := sha1.Sum(append(d.secret[:], a.AsSlice()...))
	return string(h[:8])
}

func (d *DHT) read() {
	buf := make([]byte, 65536)
	for {
		n, from, err := d.c.ReadFromUDPAddrPort(buf)
		if err != nil {
			if isClosed(err) {
				return
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
		if isUTP(buf[:n]) {
			d.utp.handle(buf[:n], from)
			continue
		}
		if n == 0 || buf[0] != 'd' || !from.Addr().Is4() {
			continue
		}
		v, _, _, err := bdecode(buf[:n])
		m, ok := v.(map[string]any)
		if err != nil || !ok {
			continue
		}
		switch bstr(m, "y") {
		case "r", "e":
			d.mu.Lock()
			c := d.pend[bstr(m, "t")]
			if c != nil && c.addr == from {
				delete(d.pend, bstr(m, "t"))
				if r := bmap(m, "r"); r != nil {
					d.add(bstr(r, "id"), from)
				}
				c.ch <- bmap(m, "r")
			}
			d.mu.Unlock()
		case "q":
			d.serve(m, from)
		}
	}
}

func nodesBytes(l []*dhtNode) []byte {
	var b []byte
	for _, n := range l {
		b = append(append(b, n.id[:]...), compactAddr(n.addr)...)
	}
	return b
}

func (d *DHT) serve(m map[string]any, from netip.AddrPort) {
	a := bmap(m, "a")
	if a == nil || len(bstr(a, "id")) != 20 || d.mute.Load() {
		return
	}
	r := map[string]any{"id": d.id[:]}
	d.mu.Lock()
	switch bstr(m, "q") {
	case "ping":
	case "find_node":
		if t := bstr(a, "target"); len(t) == 20 {
			r["nodes"] = nodesBytes(d.closest([20]byte([]byte(t)), 8))
		}
	case "get_peers":
		if t := bstr(a, "info_hash"); len(t) == 20 {
			h := [20]byte([]byte(t))
			r["token"] = d.token(from.Addr())
			r["nodes"] = nodesBytes(d.closest(h, 8))
			vals := []any{}
			for p := range d.store[h] {
				if vals = append(vals, compactAddr(p)); len(vals) >= 50 {
					break
				}
			}
			if len(vals) > 0 {
				r["values"] = vals
			}
		}
	case "announce_peer":
		t := bstr(a, "info_hash")
		if len(t) == 20 && bstr(a, "token") == d.token(from.Addr()) {
			h, p := [20]byte([]byte(t)), uint16(bint(a, "port"))
			if bint(a, "implied_port") == 1 {
				p = from.Port()
			}
			if d.store[h] == nil && len(d.store) < 2000 {
				d.store[h] = map[netip.AddrPort]time.Time{}
			}
			if s := d.store[h]; s != nil && len(s) < 500 && p != 0 {
				s[netip.AddrPortFrom(from.Addr(), p)] = time.Now()
			}
		}
	}
	if bint(m, "ro") != 1 && len(d.nodes) < 300 {
		d.add(bstr(a, "id"), from)
	}
	d.mu.Unlock()
	d.c.WriteToUDPAddrPort(bencode(map[string]any{"t": bstr(m, "t"), "y": "r", "r": r}), from)
}

func (d *DHT) query(to netip.AddrPort, q string, args map[string]any) map[string]any {
	if d.mute.Load() {
		return nil
	}
	args["id"] = d.id[:]
	d.mu.Lock()
	d.tid++
	t := string([]byte{byte(d.tid >> 8), byte(d.tid)})
	c := &dhtCall{to, make(chan map[string]any, 1)}
	d.pend[t] = c
	d.mu.Unlock()
	d.c.WriteToUDPAddrPort(bencode(map[string]any{"t": t, "y": "q", "q": q, "a": args}), to)
	select {
	case r := <-c.ch:
		return r
	case <-time.After(4 * time.Second):
		d.mu.Lock()
		if d.pend[t] == c {
			delete(d.pend, t)
		}
		if n := d.nodes[to]; n != nil {
			if n.bad++; n.bad >= 3 {
				delete(d.nodes, to)
			}
		}
		d.mu.Unlock()
		return nil
	}
}

type cand struct {
	id    [20]byte
	addr  netip.AddrPort
	state int // 0 new, 1 asked, 2 answered, 3 failed
	token string
}

// lookup walks towards target. With found set it asks for peers, and with
// ann set it then announces us to the closest nodes.
func (d *DHT) lookup(ctx context.Context, target [20]byte, ann bool, found func([]netip.AddrPort)) {
	var mu sync.Mutex
	var l []*cand
	seen := map[netip.AddrPort]bool{}
	add := func(id [20]byte, a netip.AddrPort) {
		if !seen[a] && a.Port() != 0 && id != d.id {
			seen[a] = true
			l = append(l, &cand{id: id, addr: a})
		}
	}
	var own []netip.AddrPort
	d.mu.Lock()
	for _, n := range d.closest(target, 16) {
		add(n.id, n.addr)
	}
	for a := range d.store[target] { // peers that announced to us
		own = append(own, a)
	}
	d.mu.Unlock()
	if found != nil && len(own) > 0 {
		found(own)
	}
	if len(l) < 8 {
		var far [20]byte
		for i := range far {
			far[i] = ^target[i]
		}
		for _, h := range d.bootstrap {
			if ua, err := net.ResolveUDPAddr("udp4", h); err == nil {
				ap := ua.AddrPort()
				add(far, netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()))
			}
		}
	}
	q, key := "find_node", "target"
	if found != nil {
		q, key = "get_peers", "info_hash"
	}
	wake := make(chan struct{}, 64)
	busy, asked := 0, 0
	for ctx.Err() == nil {
		mu.Lock()
		sort.SliceStable(l, func(i, j int) bool { return closer(&l[i].id, &l[j].id, &target) })
		good := 0
		for _, c := range l {
			if good >= 8 || busy >= 8 || asked >= 200 {
				break
			}
			if c.state == 2 {
				good++
			}
			if c.state != 0 {
				continue
			}
			c.state = 1
			busy++
			asked++
			go func() {
				r := d.query(c.addr, q, map[string]any{key: target[:]})
				mu.Lock()
				busy--
				if r == nil {
					c.state = 3
				} else {
					c.state = 2
					c.token = bstr(r, "token")
					if id := bstr(r, "id"); len(id) == 20 {
						copy(c.id[:], id)
					}
					for nb := []byte(bstr(r, "nodes")); len(nb) >= 26; nb = nb[26:] {
						if a := compact(nb[20:26], 4)[0]; public(a.Addr()) {
							add([20]byte(nb[:20]), a)
						}
					}
				}
				mu.Unlock()
				if vals, ok := r["values"].([]any); ok && found != nil {
					var ps []netip.AddrPort
					for _, v := range vals {
						if s, ok := v.(string); ok && len(s) == 6 {
							ps = append(ps, compact([]byte(s), 4)...)
						}
					}
					found(ps)
				}
				wake <- struct{}{}
			}()
		}
		b := busy
		mu.Unlock()
		if b == 0 {
			break
		}
		select {
		case <-wake:
		case <-ctx.Done():
			// let the outstanding queries finish without blocking them
			go func() {
				for range b {
					<-wake
				}
			}()
			return
		}
	}
	if !ann {
		return
	}
	n := 0
	for _, c := range l {
		if c.state == 2 && c.token != "" {
			go d.query(c.addr, "announce_peer", map[string]any{"info_hash": target[:], "port": d.port(), "token": c.token, "implied_port": 0})
			if n++; n >= 8 {
				break
			}
		}
	}
}
