package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"
)

// uTP (BEP 29): reliable streams over the UDP port we already use for the DHT.
// Sequence numbers follow libutp where the text of the BEP is ambiguous: the
// reply to a SYN carries the number the first data packet will use.

const (
	utpData = iota
	utpFin
	utpState
	utpReset
	utpSyn

	utpHeader   = 20
	utpPayload  = 1232    // with headers this fits in 1280 bytes, so VPNs don't drop it
	utpRecvMax  = 1 << 20 // receive window
	utpSendMax  = 256 << 10
	utpMaxCwnd  = 4 << 20
	utpTarget   = 100000 // µs of queueing delay we allow ourselves
	utpGain     = 3000   // most the window grows per round trip, in bytes
	utpMaxConns = 600
)

type utpKey struct {
	addr netip.AddrPort
	id   uint16
}

type utpMux struct {
	c      *net.UDPConn
	mu     sync.Mutex
	conns  map[utpKey]*utpConn
	accept func(net.Conn)
	closed bool
}

type utpPkt struct {
	seq    uint16
	typ    byte
	data   []byte
	sent   time.Time
	tries  int
	acked  bool
	resend bool
}

type utpConn struct {
	m           *utpMux
	key         utpKey
	sendID      uint16
	mu          sync.Mutex
	cond        *sync.Cond
	seq, ack    uint16 // next to send, last received in order
	up          bool   // connected
	err         error
	closing     bool // the app closed it; we're only finishing off
	closeAt     time.Time
	finQueued   bool
	finSeq      uint16
	gotFin, eof bool

	queue    []byte // not yet packetised
	flight   []*utpPkt
	inflight int // bytes sent and not acknowledged
	cwnd     float64
	ssthresh float64
	slow     bool
	peerWnd  int
	dup      int
	lastCut  time.Time
	probe    time.Time

	rtt, rttVar time.Duration
	rto         time.Duration
	deadline    time.Time // retransmit timer
	timeouts    int

	buf       []byte
	ooo       map[uint16]utpPkt
	oooBytes  int
	pendAck   int
	advWnd    int
	theirDiff uint32 // echoed so the other side can measure delay
	base      [3]uint32
	baseN     int
	baseAt    time.Time

	rdl, wdl time.Time
}

func newUTP(c *net.UDPConn) *utpMux {
	c.SetReadBuffer(4 << 20)
	c.SetWriteBuffer(1 << 20)
	m := &utpMux{c: c, conns: map[utpKey]*utpConn{}}
	go func() {
		for range time.Tick(50 * time.Millisecond) {
			m.mu.Lock()
			if m.closed {
				m.mu.Unlock()
				return
			}
			l := make([]*utpConn, 0, len(m.conns))
			for _, c := range m.conns {
				l = append(l, c)
			}
			m.mu.Unlock()
			for _, c := range l {
				c.tick()
			}
		}
	}()
	return m
}

func (m *utpMux) close() { m.mu.Lock(); m.closed = true; m.mu.Unlock() }

func isUTP(b []byte) bool { return len(b) >= utpHeader && b[0]&15 == 1 && b[0]>>4 <= utpSyn }

func micros() uint32 { return uint32(time.Now().UnixMicro()) }

func (m *utpMux) newConn(k utpKey, sendID uint16) *utpConn {
	c := &utpConn{m: m, key: k, sendID: sendID, cwnd: 4 * utpPayload, ssthresh: utpMaxCwnd, slow: true, peerWnd: utpPayload,
		rto: time.Second, ooo: map[uint16]utpPkt{}, advWnd: utpRecvMax}
	c.cond = sync.NewCond(&c.mu)
	return c
}

func (m *utpMux) dial(ctx context.Context, a netip.AddrPort) (net.Conn, error) {
	if !a.Addr().Is4() {
		return nil, errors.New("utp: IPv4 only")
	}
	m.mu.Lock()
	var c *utpConn
	for try := 0; try < 20 && c == nil; try++ {
		id := uint16(rand.Uint32())
		k := utpKey{a, id}
		if m.conns[k] == nil && m.conns[utpKey{a, id + 1}] == nil && !m.closed && len(m.conns) < utpMaxConns {
			c = m.newConn(k, id+1)
			m.conns[k] = c
		}
	}
	m.mu.Unlock()
	if c == nil {
		return nil, errors.New("utp: too many connections")
	}
	stop := context.AfterFunc(ctx, func() { c.fail(context.Cause(ctx)) })
	defer stop()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq = 2
	p := &utpPkt{seq: 1, typ: utpSyn}
	c.flight = []*utpPkt{p}
	c.transmit(p)
	for !c.up && c.err == nil {
		c.cond.Wait()
	}
	if c.err != nil {
		return nil, c.err
	}
	return c, nil
}

// handle takes one packet from the shared socket. b is only valid during the call.
func (m *utpMux) handle(b []byte, from netip.AddrPort) {
	be := binary.BigEndian
	typ, id := b[0]>>4, be.Uint16(b[2:])
	var sack []byte
	body := b[utpHeader:]
	for ext := b[1]; ext != 0; {
		if len(body) < 2 || len(body) < 2+int(body[1]) {
			return
		}
		n := int(body[1])
		if ext == 1 {
			sack = body[2 : 2+n]
		}
		ext, body = body[0], body[2+n:]
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if typ == utpSyn {
		k := utpKey{from, id + 1}
		c := m.conns[k]
		if c == nil {
			if m.accept == nil || len(m.conns) >= utpMaxConns {
				m.mu.Unlock()
				return
			}
			c = m.newConn(k, id)
			c.up = true
			c.seq = uint16(rand.Uint32())
			c.ack = be.Uint16(b[16:])
			c.peerWnd = int(min(be.Uint32(b[12:]), 1<<30))
			m.conns[k] = c
			go m.accept(c)
		}
		m.mu.Unlock()
		c.mu.Lock()
		if c.sendID == id { // also answers a repeated SYN whose reply got lost
			c.theirDiff = micros() - be.Uint32(b[4:])
			c.sendState()
		}
		c.mu.Unlock()
		return
	}
	c := m.conns[utpKey{from, id}]
	if typ == utpReset && c == nil { // may name either end's number
		for _, d := range []uint16{1, 0xffff} {
			if x := m.conns[utpKey{from, id + d}]; x != nil && x.sendID == id {
				c = x
			}
		}
	}
	m.mu.Unlock()
	if c == nil {
		if typ != utpReset {
			r := make([]byte, utpHeader)
			r[0] = utpReset<<4 | 1
			be.PutUint16(r[2:], id)
			be.PutUint32(r[4:], micros())
			be.PutUint16(r[16:], uint16(rand.Uint32()))
			be.PutUint16(r[18:], be.Uint16(b[16:]))
			m.c.WriteToUDPAddrPort(r, from)
		}
		return
	}
	if typ == utpReset {
		c.fail(errors.New("utp: connection reset"))
		return
	}
	c.receive(typ, b, sack, body)
}

func (c *utpConn) fail(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.cond.Broadcast()
	c.mu.Unlock()
	c.m.mu.Lock()
	if c.m.conns[c.key] == c {
		delete(c.m.conns, c.key)
	}
	c.m.mu.Unlock()
}

func before(a, b uint16) bool { return int16(a-b) < 0 }

func (c *utpConn) receive(typ byte, b, sack, body []byte) {
	be := binary.BigEndian
	seq, ack := be.Uint16(b[16:]), be.Uint16(b[18:])
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	// An acknowledgement of something never sent, or long gone, isn't from our peer.
	// Older ones are fine: the packet was just overtaken, and its data still counts.
	last := c.seq - 1
	if before(last, ack) || before(ack, last-uint16(len(c.flight))-1000) {
		return
	}
	stale := before(ack, last-uint16(len(c.flight)))
	if !c.up {
		if typ != utpState {
			return
		}
		c.up = true
		c.ack = seq - 1
		c.cond.Broadcast()
	}
	c.theirDiff = micros() - be.Uint32(b[4:])
	wnd := int(min(be.Uint32(b[12:]), 1<<30))
	if !stale {
		c.acked(ack, sack, be.Uint32(b[8:]), typ == utpState && wnd == c.peerWnd)
		c.peerWnd = wnd
	}

	if typ == utpData || typ == utpFin {
		c.pendAck++
		d := seq - c.ack
		switch {
		case d == 0 || d > 1<<15:
			c.pendAck = 9 // a repeat, so our acknowledgement was lost
		case d == 1 && len(c.buf) < utpRecvMax: // always take the one everything else is waiting for
			c.take(typ, body)
			c.unhold()
			c.cond.Broadcast()
		case int(d) > utpRecvMax/utpPayload*8 || c.room() < len(body) || d == 1:
			// too far ahead or no space: they will send it again
		default:
			if _, ok := c.ooo[seq]; !ok {
				c.ooo[seq] = utpPkt{seq: seq, typ: typ, data: append([]byte(nil), body...)}
				c.oooBytes += len(body)
			}
			c.pendAck = 9
		}
		if typ == utpFin {
			c.pendAck = 9
		}
	}
	c.flush()
	if c.pendAck >= 2 {
		c.sendState()
	}
}

// unhold delivers packets that arrived early and are now in order.
func (c *utpConn) unhold() {
	for {
		p, ok := c.ooo[c.ack+1]
		if !ok {
			return
		}
		delete(c.ooo, p.seq)
		c.oooBytes -= len(p.data)
		c.take(p.typ, p.data)
		c.pendAck = 9
	}
}

func (c *utpConn) take(typ byte, d []byte) {
	c.ack++
	if c.gotFin {
		return
	}
	if typ == utpFin {
		c.gotFin, c.eof = true, true
	} else if !c.closing {
		c.buf = append(c.buf, d...)
	}
}

func (c *utpConn) room() int { return max(0, utpRecvMax-len(c.buf)-c.oooBytes) }

func (c *utpConn) acked(ack uint16, sack []byte, delay uint32, pure bool) {
	now := time.Now()
	bytes, fresh := 0, false
	was := c.inflight
	mark := func(p *utpPkt) {
		if p.acked {
			return
		}
		p.acked, fresh = true, true
		if p.tries > 0 && !p.resend {
			c.inflight -= len(p.data)
		}
		bytes += len(p.data)
		if p.tries == 1 {
			s := now.Sub(p.sent)
			if c.rtt == 0 {
				c.rtt, c.rttVar = s, s/2
			} else {
				d := c.rtt - s
				c.rttVar += (d.Abs() - c.rttVar) / 4
				c.rtt += (s - c.rtt) / 8
			}
			c.rto = max(c.rtt+4*c.rttVar, 500*time.Millisecond)
		}
	}
	oldest := uint16(0)
	if len(c.flight) > 0 {
		oldest = c.flight[0].seq
	}
	for len(c.flight) > 0 && !before(ack, c.flight[0].seq) {
		mark(c.flight[0])
		c.flight = c.flight[1:]
	}
	after := 0 // selectively acknowledged packets beyond the first gap
	if len(sack) > 0 {
		has := func(s uint16) bool {
			i := int(s - ack - 2)
			return i >= 0 && i < len(sack)*8 && sack[i/8]>>(i%8)&1 == 1
		}
		for _, p := range c.flight {
			if has(p.seq) {
				mark(p)
			}
		}
		lost := false
		for i := len(c.flight) - 1; i >= 0; i-- {
			p := c.flight[i]
			if p.acked {
				after++
			} else if after >= 3 && !p.resend && p.tries > 0 && now.Sub(p.sent) > c.late() {
				p.resend, lost = true, true
				c.inflight -= len(p.data)
			}
		}
		if lost {
			c.cut(now)
		}
	} else if pure && len(c.flight) > 0 && ack == oldest-1 {
		if c.dup++; c.dup >= 3 {
			if p := c.flight[0]; !p.resend && p.tries > 0 && now.Sub(p.sent) > c.late() {
				p.resend = true
				c.inflight -= len(p.data)
				c.cut(now)
			}
		}
	}
	if !fresh {
		return
	}
	c.dup, c.timeouts = 0, 0
	c.deadline = now.Add(c.rto)
	c.grow(now, bytes, was, delay)
	if c.finQueued && len(c.flight) == 0 && c.closing {
		c.closeAt = now // everything arrived
	}
	c.cond.Broadcast()
}

// grow is LEDBAT: speed up while the path is quiet, back off as queues build.
func (c *utpConn) grow(now time.Time, bytes, was int, delay uint32) {
	if bytes == 0 {
		return
	}
	var our float64
	if delay != 0 {
		if c.baseN == 0 || now.Sub(c.baseAt) > time.Minute { // lowest delay of the last few minutes
			copy(c.base[1:], c.base[:2])
			c.base[0] = delay
			c.baseN = min(c.baseN+1, 3)
			c.baseAt = now
		} else if int32(delay-c.base[0]) < 0 {
			c.base[0] = delay
		}
		lo := c.base[0]
		for _, x := range c.base[1:c.baseN] {
			if int32(x-lo) < 0 {
				lo = x
			}
		}
		our = float64(delay - lo)
	}
	if c.slow && (our > utpTarget*0.9 || c.cwnd >= c.ssthresh) {
		c.slow = false
		c.ssthresh = c.cwnd
	}
	f := max(-1, (utpTarget-our)/utpTarget)
	switch {
	case f > 0 && float64(was) < c.cwnd/2: // not using what we have, so don't ask for more
	case c.slow:
		c.cwnd += float64(bytes)
	default:
		c.cwnd += utpGain * f * min(1, float64(bytes)/c.cwnd)
	}
	c.cwnd = min(utpMaxCwnd, max(2*utpPayload, c.cwnd))
}

// late is how long to wait for a packet that others have overtaken.
func (c *utpConn) late() time.Duration {
	return c.rtt + max(c.rtt/4, 2*c.rttVar, 8*time.Millisecond)
}

func (c *utpConn) cut(now time.Time) {
	if now.Sub(c.lastCut) < max(c.rtt, 100*time.Millisecond) {
		return
	}
	c.lastCut, c.slow = now, false
	c.cwnd = max(2*utpPayload, c.cwnd/2)
	c.ssthresh = c.cwnd
}

func (c *utpConn) header(b []byte, typ byte, id, seq uint16) {
	be := binary.BigEndian
	b[0] = typ<<4 | 1
	be.PutUint16(b[2:], id)
	be.PutUint32(b[4:], micros())
	be.PutUint32(b[8:], c.theirDiff)
	c.advWnd = c.room()
	be.PutUint32(b[12:], uint32(c.advWnd))
	be.PutUint16(b[16:], seq)
	be.PutUint16(b[18:], c.ack)
}

func (c *utpConn) transmit(p *utpPkt) {
	id := c.sendID
	if p.typ == utpSyn {
		id = c.key.id
	}
	b := make([]byte, utpHeader+len(p.data))
	c.header(b, p.typ, id, p.seq)
	copy(b[utpHeader:], p.data)
	if p.tries == 0 && c.inflight == 0 || c.deadline.IsZero() {
		c.deadline = time.Now().Add(c.rto)
	}
	p.sent = time.Now()
	p.tries++
	p.resend = false
	c.inflight += len(p.data)
	if len(c.ooo) == 0 {
		c.pendAck = 0
	}
	c.m.c.WriteToUDPAddrPort(b, c.key.addr)
}

func (c *utpConn) sendState() {
	c.pendAck = 0
	b := make([]byte, utpHeader, utpHeader+34)
	c.header(b, utpState, c.sendID, c.seq)
	if len(c.ooo) > 0 {
		var m [32]byte
		top := 0
		for s := range c.ooo {
			if i := int(s - c.ack - 2); i >= 0 && i < len(m)*8 {
				m[i/8] |= 1 << (i % 8)
				top = max(top, i/8)
			}
		}
		n := top/4*4 + 4
		b[1] = 1
		b = append(append(b, 0, byte(n)), m[:n]...)
	}
	c.m.c.WriteToUDPAddrPort(b, c.key.addr)
}

// flush sends whatever the windows allow: lost packets first, then new data.
func (c *utpConn) flush() {
	if !c.up || c.err != nil {
		return
	}
	limit := min(int(c.cwnd), c.peerWnd)
	fits := func(n int) bool { return c.inflight+n <= limit || c.inflight == 0 && c.peerWnd >= n }
	for _, p := range c.flight {
		if p.resend {
			// The other side already made room for these, so only our own pace matters.
			if c.inflight > 0 && c.inflight+len(p.data) > int(c.cwnd) {
				return
			}
			c.transmit(p)
		}
	}
	moved := false
	for len(c.queue) > 0 && len(c.flight) < 8000 {
		n := min(utpPayload, len(c.queue))
		if !fits(n) {
			break
		}
		p := &utpPkt{seq: c.seq, typ: utpData, data: append([]byte(nil), c.queue[:n]...)}
		c.queue = c.queue[n:]
		c.seq++
		c.flight = append(c.flight, p)
		c.transmit(p)
		moved = true
	}
	if len(c.queue) == 0 {
		c.queue = nil
		if c.closing && !c.finQueued {
			c.finQueued, c.finSeq = true, c.seq
			p := &utpPkt{seq: c.seq, typ: utpFin}
			c.seq++
			c.flight = append(c.flight, p)
			c.transmit(p)
		}
	}
	if moved {
		c.cond.Broadcast()
	}
}

func (c *utpConn) tick() {
	now := time.Now()
	c.mu.Lock()
	var dead error
	if len(c.flight) > 0 && now.After(c.deadline) {
		c.timeouts++
		limit := 7
		if !c.up {
			limit = 4
		} else if c.closing {
			limit = 3
		}
		if c.timeouts >= limit {
			dead = os.ErrDeadlineExceeded
		} else {
			c.rto = min(c.rto*2, 15*time.Second)
			c.deadline = now.Add(c.rto)
			c.ssthresh = max(2*utpPayload, c.cwnd/2)
			c.cwnd, c.slow = utpPayload, true
			c.inflight = 0
			for _, p := range c.flight {
				p.resend = !p.acked
			}
			for _, p := range c.flight {
				if p.resend {
					c.transmit(p)
					break
				}
			}
		}
	}
	// The other side said it was full. Nudge it now and then in case the good news got lost.
	if c.peerWnd < utpPayload && len(c.queue) > 0 && len(c.flight) == 0 {
		if c.probe.IsZero() {
			c.probe = now.Add(3 * time.Second)
		} else if now.After(c.probe) {
			c.probe = time.Time{}
			c.peerWnd = utpPayload
		}
	} else {
		c.probe = time.Time{}
	}
	if dead == nil {
		c.flush()
		if c.pendAck > 0 {
			c.sendState()
		}
	}
	if c.closing && now.After(c.closeAt) {
		dead = net.ErrClosed
	}
	c.mu.Unlock()
	if dead != nil {
		c.fail(dead)
	}
}

// ---- net.Conn

// wait sleeps until something changes or t passes. It reports whether t passed.
func (c *utpConn) wait(t time.Time) bool {
	if !t.IsZero() {
		d := time.Until(t)
		if d <= 0 {
			return true
		}
		defer time.AfterFunc(d, func() { c.mu.Lock(); c.cond.Broadcast(); c.mu.Unlock() }).Stop()
	}
	c.cond.Wait()
	return false
}

func (c *utpConn) Read(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.buf) == 0 {
		switch {
		case c.closing:
			return 0, net.ErrClosed
		case c.eof:
			return 0, io.EOF
		case c.err != nil:
			return 0, c.err
		}
		if c.wait(c.rdl) {
			return 0, os.ErrDeadlineExceeded
		}
	}
	n := copy(b, c.buf)
	c.buf = c.buf[n:]
	if len(c.buf) == 0 && cap(c.buf) < 64<<10 {
		c.buf = nil
	}
	if c.advWnd < utpRecvMax/4 && c.room() > utpRecvMax/2 && c.err == nil {
		c.sendState() // there's room again
	}
	return n, nil
}

func (c *utpConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for len(b) > 0 {
		for len(c.queue) >= utpSendMax && c.err == nil && !c.closing {
			if c.wait(c.wdl) {
				return n, os.ErrDeadlineExceeded
			}
		}
		if c.closing {
			return n, net.ErrClosed
		}
		if c.err != nil {
			return n, c.err
		}
		k := min(len(b), utpSendMax)
		c.queue = append(c.queue, b[:k]...)
		b = b[k:]
		n += k
		c.flush()
	}
	return n, nil
}

func (c *utpConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closing {
		c.closing = true
		c.buf = nil
		c.closeAt = time.Now().Add(8 * time.Second)
		c.flush()
		c.cond.Broadcast()
	}
	return nil
}

func (c *utpConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.rdl = t
	c.cond.Broadcast()
	c.mu.Unlock()
	return nil
}
func (c *utpConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.wdl = t
	c.cond.Broadcast()
	c.mu.Unlock()
	return nil
}
func (c *utpConn) SetDeadline(t time.Time) error { c.SetReadDeadline(t); return c.SetWriteDeadline(t) }
func (c *utpConn) LocalAddr() net.Addr           { return c.m.c.LocalAddr() }
func (c *utpConn) RemoteAddr() net.Addr          { return net.UDPAddrFromAddrPort(c.key.addr) }

// ---- choosing between TCP and uTP

// dialPeer tries TCP, and uTP as well if TCP hasn't answered quickly. The first
// to connect wins. With utpFirst it goes the other way round.
func (e *Engine) dialPeer(ctx context.Context, a netip.AddrPort, utpFirst bool) (net.Conn, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 9*time.Second)
	defer cancel()
	type res struct {
		c   net.Conn
		utp bool
		err error
	}
	ch := make(chan res, 2)
	try := func(utp bool) {
		var r res
		r.utp = utp
		if utp {
			r.c, r.err = e.utp.dial(ctx, a)
		} else if e.noTCP.Load() {
			r.err = errors.New("tcp is off")
		} else {
			r.c, r.err = (&net.Dialer{}).DialContext(ctx, "tcp", a.String())
		}
		if r.err != nil {
			r.c = nil
		}
		ch <- r
	}
	left := 1
	go try(utpFirst)
	second := a.Addr().Is4() || utpFirst
	t := time.NewTimer(1200 * time.Millisecond)
	defer t.Stop()
	var last error
	for left > 0 || second {
		select {
		case <-t.C:
			if second {
				second = false
				left++
				go try(!utpFirst)
			}
		case r := <-ch:
			left--
			if r.err == nil {
				if left > 0 { // tidy up the slower one if it gets through as well
					go func() {
						if r := <-ch; r.c != nil {
							r.c.Close()
						}
					}()
				}
				return r.c, r.utp, nil
			}
			last = r.err
			if second && ctx.Err() == nil {
				second = false
				left++
				go try(!utpFirst)
			} else {
				second = false
			}
		}
	}
	return nil, false, last
}
