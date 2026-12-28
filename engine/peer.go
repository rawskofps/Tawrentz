package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

const (
	mChoke = iota
	mUnchoke
	mInterested
	mNotInterested
	mHave
	mBitfield
	mRequest
	mPiece
	mCancel
	mPort
	mExtended = 20

	extMeta = 1
	extPex  = 2
)

type blockReq struct{ piece, begin, length uint32 }

type Peer struct {
	t      *Torrent
	c      net.Conn
	addr   netip.AddrPort // address to dial (the listen port once known)
	remote netip.Addr
	in     bool
	ext    bool
	id     [20]byte
	out    chan []byte
	upSig  chan struct{}
	done   chan struct{}
	once   sync.Once

	// guarded by t.mu
	have         []bool // nil until the metadata is known
	early        []byte // bitfield received before the metadata
	earlyHave    []uint32
	nHave        int
	choked       bool // they choke us
	choking      bool // we choke them
	interested   bool // they want data
	wanting      bool // we told them we want data
	reqs         map[blockReq]time.Time
	upq          []blockReq
	lastBlock    time.Time
	since        time.Time
	client       string
	utMeta       int
	utPex        int
	meta         []byte
	metaGot      []bool
	metaAsked    time.Time
	pexSent      map[netip.AddrPort]bool
	down, up     int64
	dRate        float64
	uRate        float64
	lastD        int64
	lastU        int64
	cc           string // country, once known
	greeted      bool   // mentioned in the live feed
	tripped      bool   // counted as a delivery
	landD, landU int64  // how much of down and up is in the countries totals
}

func (p *Peer) close() {
	p.once.Do(func() { close(p.done); p.c.Close() })
}

func (p *Peer) send(id byte, payload ...byte) {
	b := make([]byte, 5, 5+len(payload))
	binary.BigEndian.PutUint32(b, uint32(1+len(payload)))
	b[4] = id
	select {
	case p.out <- append(b, payload...):
	case <-p.done:
	default: // not reading what we send
		p.close()
	}
}

func u32s(v ...uint32) []byte {
	var b []byte
	for _, x := range v {
		b = binary.BigEndian.AppendUint32(b, x)
	}
	return b
}

func (p *Peer) sendReq(id byte, r blockReq) { p.send(id, u32s(r.piece, r.begin, r.length)...) }

func handshake(hash, id [20]byte) []byte {
	b := append([]byte{19}, "BitTorrent protocol"...)
	b = append(b, 0, 0, 0, 0, 0, 0x10, 0, 0x01) // extensions, DHT
	return append(append(b, hash[:]...), id[:]...)
}

func readHandshake(c net.Conn) (hash, id [20]byte, ext bool, err error) {
	var b [68]byte
	if _, err = io.ReadFull(c, b[:]); err != nil {
		return
	}
	if string(b[:20]) != "\x13BitTorrent protocol" {
		err = errBencode
		return
	}
	copy(hash[:], b[28:48])
	copy(id[:], b[48:68])
	return hash, id, b[25]&0x10 != 0, nil
}

func (p *Peer) writer() {
	defer p.close()
	bw := bufio.NewWriterSize(p.c, 64<<10)
	ka := time.NewTicker(100 * time.Second)
	defer ka.Stop()
	put := func(b []byte) bool {
		p.c.SetWriteDeadline(time.Now().Add(60 * time.Second))
		_, err := bw.Write(b)
		return err == nil
	}
	for {
		select {
		case m := <-p.out:
			if !put(m) {
				return
			}
		case <-p.upSig:
		case <-ka.C:
			if !put([]byte{0, 0, 0, 0}) {
				return
			}
		case <-p.done:
			return
		}
		for more := true; more; {
			select {
			case m := <-p.out:
				if !put(m) {
					return
				}
				continue
			default:
			}
			p.t.mu.Lock()
			var r blockReq
			if more = len(p.upq) > 0; more {
				r = p.upq[0]
				p.upq = p.upq[1:]
			}
			st := p.t.st
			p.t.mu.Unlock()
			if !more || st == nil {
				break
			}
			b := make([]byte, 13+r.length)
			binary.BigEndian.PutUint32(b, 9+r.length)
			b[4] = mPiece
			binary.BigEndian.PutUint32(b[5:], r.piece)
			binary.BigEndian.PutUint32(b[9:], r.begin)
			if err := st.read(int64(r.piece)*st.info.PieceLen+int64(r.begin), b[13:]); err != nil {
				p.t.readFailed()
				return
			}
			if !p.t.e.upLim.wait(int(r.length), p.done) || !put(b) {
				return
			}
			p.t.mu.Lock()
			p.t.e.stats.add(0, int64(r.length), 0)
			p.up += int64(r.length)
			p.t.uploaded += int64(r.length)
			p.t.mu.Unlock()
		}
		if bw.Flush() != nil {
			return
		}
	}
}

// run handles the connection after both handshakes.
func (p *Peer) run() {
	t := p.t
	defer p.close()
	if !t.join(p) {
		return
	}
	defer t.leave(p)
	go p.writer()
	br := bufio.NewReaderSize(p.c, 64<<10)
	var hdr [4]byte
	for {
		p.c.SetReadDeadline(time.Now().Add(150 * time.Second))
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n == 0 {
			continue
		}
		if n > 4<<20 {
			return
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		if b[0] == mPiece && !t.e.downLim.wait(int(n), p.done) {
			return
		}
		if !p.handle(b[0], b[1:]) {
			return
		}
	}
}

func (p *Peer) handle(id byte, b []byte) bool {
	t := p.t
	be := binary.BigEndian
	if id == mPiece {
		if len(b) < 8 {
			return false
		}
		t.onBlock(p, blockReq{be.Uint32(b), be.Uint32(b[4:]), uint32(len(b) - 8)}, b[8:])
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch id {
	case mChoke:
		p.choked = true
		t.release(p)
	case mUnchoke:
		p.choked = false
		p.lastBlock = time.Now()
		t.fill(p)
	case mInterested:
		p.interested = true
		if t.unchokedCount() < uploadSlots && p.choking {
			t.setChoke(p, false)
		}
	case mNotInterested:
		p.interested = false
	case mHave:
		if len(b) != 4 {
			return false
		}
		i := be.Uint32(b)
		if t.info == nil {
			if len(p.earlyHave) < 100000 {
				p.earlyHave = append(p.earlyHave, i)
			}
			return true
		}
		if int(i) >= len(p.have) {
			return false
		}
		if !p.have[i] {
			p.have[i] = true
			p.nHave++
			t.avail[i]++
			if !t.have[i] && t.need[i] {
				t.want(p, true)
				t.fill(p)
			}
		}
	case mBitfield:
		if t.info == nil {
			if len(b) > 1<<20 {
				return false
			}
			p.early = append([]byte(nil), b...)
			return true
		}
		if len(b) != (len(p.have)+7)/8 {
			return false
		}
		t.bits(p, b)
	case mRequest:
		if len(b) != 12 {
			return false
		}
		r := blockReq{be.Uint32(b), be.Uint32(b[4:]), be.Uint32(b[8:])}
		if p.choking || t.info == nil || int64(r.piece) >= int64(len(t.have)) || !t.have[r.piece] {
			return true
		}
		if r.length == 0 || r.length > 128<<10 || int64(r.begin)+int64(r.length) > t.info.Size(int(r.piece)) || len(p.upq) > 1000 {
			return false
		}
		p.upq = append(p.upq, r)
		select {
		case p.upSig <- struct{}{}:
		default:
		}
	case mCancel:
		if len(b) == 12 {
			r := blockReq{be.Uint32(b), be.Uint32(b[4:]), be.Uint32(b[8:])}
			for i := range p.upq {
				if p.upq[i] == r {
					p.upq = append(p.upq[:i:i], p.upq[i+1:]...)
					break
				}
			}
		}
	case mPort:
		if len(b) == 2 && t.e.dht != nil && p.remote.Is4() {
			go t.e.dht.query(netip.AddrPortFrom(p.remote, be.Uint16(b)), "ping", map[string]any{})
		}
	case mExtended:
		if len(b) > 0 {
			return p.extended(b[0], b[1:])
		}
	}
	return true
}

func (p *Peer) sendExt(id int, m map[string]any, tail ...byte) {
	p.send(mExtended, append(append([]byte{byte(id)}, bencode(m)...), tail...)...)
}

func (p *Peer) extended(id byte, b []byte) bool { // holds t.mu
	t := p.t
	v, n, _, err := bdecode(b)
	m, ok := v.(map[string]any)
	if err != nil || !ok {
		return true
	}
	switch id {
	case 0:
		mm := bmap(m, "m")
		if v := cleanClient(bstr(m, "v")); v != "" {
			p.client = v
		}
		p.utMeta, p.utPex = int(bint(mm, "ut_metadata"))&255, int(bint(mm, "ut_pex"))&255
		if port := bint(m, "p"); p.in && port > 0 && port < 65536 {
			p.addr = netip.AddrPortFrom(p.remote, uint16(port))
			t.known(p.addr).busy = true
		}
		if sz := bint(m, "metadata_size"); t.info == nil && p.utMeta != 0 && sz > 0 && sz <= 32<<20 && p.meta == nil {
			p.meta = make([]byte, sz)
			p.metaGot = make([]bool, (sz+blockSize-1)/blockSize)
			p.askMeta()
		}
	case extMeta:
		i := int(bint(m, "piece"))
		switch bint(m, "msg_type") {
		case 0:
			if p.utMeta == 0 {
				return true
			}
			if t.rawInfo == nil || i < 0 || i*blockSize >= len(t.rawInfo) {
				p.sendExt(p.utMeta, map[string]any{"msg_type": 2, "piece": i})
				return true
			}
			p.sendExt(p.utMeta, map[string]any{"msg_type": 1, "piece": i, "total_size": len(t.rawInfo)},
				t.rawInfo[i*blockSize:min(len(t.rawInfo), (i+1)*blockSize)]...)
		case 1:
			if t.info != nil || i < 0 || i >= len(p.metaGot) || p.metaGot[i] {
				return true
			}
			end := min(len(p.meta), (i+1)*blockSize)
			if len(b)-n != end-i*blockSize {
				return false
			}
			copy(p.meta[i*blockSize:], b[n:])
			p.metaGot[i] = true
			for _, g := range p.metaGot {
				if !g {
					p.askMeta()
					return true
				}
			}
			if sha1.Sum(p.meta) != t.hash {
				t.ban(p)
				return false
			}
			t.gotMeta(p.meta)
		}
	case extPex:
		if !t.private() {
			for _, k := range []struct {
				key  string
				size int
			}{{"added", 4}, {"added6", 16}} {
				l, f := compact([]byte(bstr(m, k.key)), k.size), bstr(m, k.key+".f")
				t.addPeers(l, false)
				for i, a := range l {
					if x := t.addrs[a]; x != nil && i < len(f) && f[i]&2 != 0 && !x.busy {
						x.seed = true
					}
				}
			}
		}
	}
	return true
}

func (p *Peer) askMeta() { // holds t.mu
	p.metaAsked = time.Now()
	for i, g := range p.metaGot {
		if !g {
			p.sendExt(p.utMeta, map[string]any{"msg_type": 0, "piece": i})
			return
		}
	}
}
