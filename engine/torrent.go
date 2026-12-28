package main

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	uploadSlots = 8
	maxPeers    = 60
	maxDialing  = 25
	maxBuffers  = 192 << 20
	maxAddrs    = 3000

	missingFiles = "The downloaded files can’t be found. Sharing will carry on by itself if they come back, such as when you reconnect a drive."
)

type pieceState struct {
	buf   []byte
	got   []bool
	req   []uint8
	n     int // blocks received
	free  int // blocks neither received nor requested
	since time.Time
	from  map[*Peer]bool
}

type addrInfo struct {
	next    time.Time
	fails   int
	busy    bool // dialing or connected
	banned  bool
	utp     bool // uTP worked last time
	enc     bool // needed encryption last time
	seed    bool // has everything, so no use to us once we do too
	strikes int
}

type Torrent struct {
	e                   *Engine
	mu                  sync.Mutex
	hash                [20]byte
	name                string // display name
	saveName            string
	dir                 string
	trackers            []string
	trErr               map[string]string
	track               map[string]*trackInfo
	speed               [][2]float64
	keep                bool   // share without a limit, whatever the goal
	goalMet             bool   // stopped because the goal was reached
	skip                []bool // files not wanted
	need                []bool // pieces that are
	nNeed, nGot         int
	needBytes, gotBytes int64
	selected            int64        // size of the chosen files
	askFirst            bool         // let the person choose files first
	cat                 string       // category
	order               atomic.Int64 // place in the queue
	kind                string       // what it is, for the icon
	roomy               bool         // try even if it looks too big for the disk
	counted             bool         // in the number of torrents finished
	choosing            bool         // waiting for them to do that
	rawInfo             []byte
	info                *Info
	st                  *Storage

	have     []bool
	nHave    int
	done     int64 // verified bytes
	avail    []int
	active   map[int]*pieceState
	buffered int64

	peers   map[*Peer]bool
	addrs   map[netip.AddrPort]*addrInfo
	dialing int

	paused, checking, removed bool
	checked                   int
	err                       string
	added, completed          time.Time
	downloaded, uploaded      int64
	dRate, uRate              float64
	ctx                       context.Context
	cancel                    context.CancelFunc
	kick                      chan string // announce events
	tick                      int
	optimistic                *Peer
	queued                    bool // waiting for a free slot
	force                     bool // started by hand, outside the queue
	lastFast                  time.Time
	watch                     *watching
	opening                   func(string) error // what to do once there is enough to play
	media                     int                // files that can be played
	lands                     map[string]Land    // where it has been, by country
	quiet                     bool               // was paused when its files went missing
}

func (t *Torrent) hex() string   { return hex.EncodeToString(t.hash[:]) }
func (t *Torrent) private() bool { return t.info != nil && t.info.Private }
func (t *Torrent) complete() bool {
	return t.info != nil && t.nGot == t.nNeed && !t.checking
}

func (t *Torrent) setInfo(raw []byte, in *Info) { // holds mu
	t.rawInfo, t.info = raw, in
	t.name = in.Name
	if t.saveName == "" {
		t.saveName = in.Name
	}
	t.st = &Storage{dir: t.dir, name: t.saveName, info: in, skip: t.skip, parts: t.partsFile()}
	t.have = make([]bool, in.N())
	t.avail = make([]int, in.N())
	t.nHave, t.done = 0, 0
	t.media = len(in.mediaFiles())
	t.kind = in.kind()
	t.recount()
}

// gotMeta is called when a magnet link's metadata has arrived and been verified.
func (t *Torrent) gotMeta(raw []byte) { // holds mu
	in, err := parseInfo(raw)
	if err != nil {
		go t.fail("This torrent can’t be used: " + err.Error())
		return
	}
	t.setInfo(raw, in)
	for p := range t.peers {
		p.have = make([]bool, in.N())
		p.meta, p.metaGot = nil, nil
		if p.early != nil {
			if len(p.early) != (in.N()+7)/8 {
				p.close()
				continue
			}
			t.bits(p, p.early)
		}
		for _, i := range p.earlyHave {
			if int(i) < in.N() && !p.have[i] {
				p.have[i] = true
				p.nHave++
				t.avail[i]++
			}
		}
		p.early, p.earlyHave = nil, nil
	}
	t.e.saveInfo(t.hash, raw)
	t.checking = true
	go t.check(true)
}

func (t *Torrent) bits(p *Peer, b []byte) { // holds mu
	for i := range p.have {
		h := b[i/8]&(0x80>>(i%8)) != 0
		if h && !p.have[i] {
			p.have[i] = true
			p.nHave++
			t.avail[i]++
		}
	}
	t.review(p)
	t.fill(p)
}

// review recomputes whether we want anything from p.
func (t *Torrent) review(p *Peer) {
	if t.info == nil || t.checking {
		return
	}
	w := false
	if t.nGot < t.nNeed {
		for i, h := range p.have {
			if h && !t.have[i] && t.need[i] {
				w = true
				break
			}
		}
	}
	t.want(p, w)
}

func (t *Torrent) want(p *Peer, w bool) {
	if p.wanting == w || t.checking {
		return
	}
	p.wanting = w
	if w {
		p.send(mInterested)
	} else {
		p.send(mNotInterested)
	}
}

// check hashes what is on disk. With fresh set, data that belongs to something
// else is left alone and this torrent is saved under a new name.
func (t *Torrent) check(fresh bool) {
	t.mu.Lock()
	in, st := t.info, t.st
	t.checking, t.checked = true, 0
	t.release(nil)
	if !fresh {
		for p := range t.peers {
			p.close()
		}
	}
	t.mu.Unlock()
	have := make([]bool, in.N())
	n := 0
	taken := func(path string) bool { return t.e.pathTaken(t, path) }
	if st.exists() && !(fresh && taken(st.top())) {
		buf := make([]byte, in.PieceLen)
		for i := range have {
			b := buf[:in.Size(i)]
			if st.read(int64(i)*in.PieceLen, b) == nil && sha1.Sum(b) == [20]byte(in.Hashes[i*20:i*20+20]) {
				have[i] = true
				n++
			}
			t.mu.Lock()
			t.checked = i + 1
			gone := t.removed
			t.mu.Unlock()
			if gone {
				return
			}
		}
	}
	if fresh && n == 0 && (st.exists() || taken(st.top())) {
		ns := *st
		ns.unique(taken)
		st = &ns
	}
	if n == len(have) {
		st.finish()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.st, t.saveName = st, st.name
	t.have, t.nHave, t.done = have, n, 0
	for i, h := range have {
		if h {
			t.done += in.Size(i)
		}
	}
	t.recount()
	t.checking = false
	if t.askFirst {
		files := 0
		for i := range in.Files {
			if !in.Files[i].Pad {
				files++
			}
		}
		t.choosing = files > 1 && !t.complete()
		t.askFirst = t.choosing
	}
	go t.e.schedule(false)
	if t.complete() {
		if t.completed.IsZero() {
			t.completed = time.Now()
		}
	} else {
		t.completed = time.Time{}
	}
	for p := range t.peers {
		if n > 0 { // too late in the conversation for a bitfield
			for i, h := range have {
				if h {
					p.send(mHave, u32s(uint32(i))...)
				}
			}
		}
		t.review(p)
		t.fill(p)
	}
	t.e.dirty.Store(true)
}

func (t *Torrent) bitfield() []byte {
	b := make([]byte, (len(t.have)+7)/8)
	for i, h := range t.have {
		if h {
			b[i/8] |= 0x80 >> (i % 8)
		}
	}
	return b
}

// ---- start / stop

func (t *Torrent) start() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cancel != nil || t.removed {
		return
	}
	t.paused, t.queued, t.err = false, false, ""
	t.lastFast = time.Now()
	t.speed, t.goalMet = nil, false
	t.ctx, t.cancel = context.WithCancel(context.Background())
	for _, a := range t.addrs {
		a.next, a.fails = time.Time{}, 0
	}
	go t.loop(t.ctx)
	go t.dhtLoop(t.ctx)
	for _, tr := range t.trackers {
		go t.trackerLoop(t.ctx, tr)
	}
}

// resume starts t because the person asked for it.
func (t *Torrent) resume() {
	t.mu.Lock()
	t.keep = t.keep || t.goalMet // they want more than the goal
	t.roomy = strings.HasPrefix(t.err, "Not enough space")
	failed := t.err != "" && t.info != nil && !t.checking
	if failed {
		t.checking = true
	}
	t.mu.Unlock()
	if failed {
		go t.check(false)
	}
	t.request()
}

// remove takes t off the list and returns where its files are, if it has any.
func (e *Engine) remove(t *Torrent) (path string) {
	t.stop()
	t.mu.Lock()
	t.removed = true
	if t.st != nil && !t.checking && t.done > 0 && t.st.exists() {
		path = t.st.top()
	}
	t.mu.Unlock()
	e.mu.Lock()
	delete(e.torrents, t.hash)
	e.mu.Unlock()
	os.Remove(e.infoFile(t.hash))
	os.Remove(t.partsFile())
	return
}

func (t *Torrent) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.force = false
	t.stopLocked()
}

func (t *Torrent) stopLocked() {
	t.paused, t.queued = true, false
	if t.cancel == nil {
		return
	}
	t.cancel()
	t.cancel = nil
	for p := range t.peers {
		p.close()
	}
	t.active, t.buffered = map[int]*pieceState{}, 0
	t.dRate, t.uRate = 0, 0
}

// readFailed decides what a failed read means: usually a passing problem, but
// if the files have really gone, sharing stops until they return.
func (t *Torrent) readFailed() {
	t.mu.Lock()
	st, have := t.st, t.have
	t.mu.Unlock()
	if !st.intact(have) {
		t.fail(missingFiles)
	}
}

// recover picks up again when files that had gone missing are back.
func (t *Torrent) recover() {
	t.mu.Lock()
	gone := t.err == missingFiles && t.st != nil && !t.checking && !t.removed
	st, have := t.st, t.have
	t.mu.Unlock()
	if !gone || !st.intact(have) {
		return
	}
	t.mu.Lock()
	still := t.err == missingFiles && !t.checking
	if still && t.quiet { // it was paused, so it stays that way
		t.err, t.quiet, still = "", false, false
	}
	t.mu.Unlock()
	if still {
		t.request()
	}
}

func (t *Torrent) fail(msg string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopLocked()
	t.err = msg
	t.e.dirty.Store(true)
}

// ---- peers

func (t *Torrent) known(a netip.AddrPort) *addrInfo {
	i := t.addrs[a]
	if i == nil {
		i = &addrInfo{}
		t.addrs[a] = i
	}
	return i
}

func public(a netip.Addr) bool {
	return allowLocal || a.IsGlobalUnicast() && !a.IsPrivate()
}

func (t *Torrent) addPeers(l []netip.AddrPort, trusted bool) { // holds mu
	for _, a := range l {
		if a.Port() == 0 || !a.Addr().IsValid() || !trusted && !public(a.Addr()) {
			continue
		}
		if t.addrs[a] == nil && len(t.addrs) >= maxAddrs {
			t.prune()
		}
		if len(t.addrs) < maxAddrs {
			t.known(a)
		}
	}
}

// prune makes room for new addresses by forgetting the least promising ones, so
// that a torrent shared for days keeps meeting new people.
func (t *Torrent) prune() {
	for worst := 3; worst >= 0 && len(t.addrs) > maxAddrs*3/4; worst-- {
		for a, i := range t.addrs {
			if len(t.addrs) <= maxAddrs*3/4 {
				return
			}
			if !i.busy && !i.banned && i.fails >= worst {
				delete(t.addrs, a)
			}
		}
	}
}

// backoff is how long to leave an address alone after a number of failures.
func backoff(fails int, step time.Duration) time.Duration {
	return min(time.Duration(fails)*step, 2*time.Hour)
}

func (t *Torrent) foundPeers(l []netip.AddrPort) {
	t.mu.Lock()
	t.addPeers(l, false)
	t.connect()
	t.mu.Unlock()
}

func (t *Torrent) connect() { // holds mu
	if t.cancel == nil || t.checking {
		return
	}
	now := time.Now()
	full := t.complete()
	for a, i := range t.addrs {
		if len(t.peers)+t.dialing >= maxPeers || t.dialing >= maxDialing || !t.e.dialSlot() {
			return
		}
		if i.busy || i.banned || t.e.isBlocked(a.Addr()) || t.e.no6.Load() && !a.Addr().Unmap().Is4() || now.Before(i.next) || i.seed && full {
			t.e.dialDone()
			continue
		}
		i.busy = true
		t.dialing++
		go t.dial(t.ctx, a)
	}
}

func (t *Torrent) dial(ctx context.Context, a netip.AddrPort) {
	t.mu.Lock()
	k := *t.known(a)
	t.mu.Unlock()
	var c net.Conn
	var id [20]byte
	var ext, self bool
	var err error
	// Most peers are happy without encryption. Those that insist on it hang up
	// on a plain greeting, so call again and use it.
	for n, enc := range []bool{k.enc, !k.enc} {
		var raw net.Conn
		if raw, k.utp, err = t.e.dialPeer(ctx, a, k.utp); err != nil {
			break
		}
		c, id, ext, self, err = t.greet(raw, enc)
		if err == nil {
			k.enc = enc
			break
		}
		raw.Close()
		if self || ctx.Err() != nil || n == 1 {
			break
		}
	}
	t.e.dialDone()
	t.mu.Lock()
	t.dialing--
	i := t.known(a)
	if err == nil {
		i.utp, i.enc = k.utp, k.enc
	} else {
		i.busy = false
		i.fails++
		i.next = time.Now().Add(backoff(i.fails*i.fails, 30*time.Second))
		i.banned = i.banned || self
	}
	t.mu.Unlock()
	if err != nil {
		return
	}
	newPeer(t, c, a, id, ext, false).run()
}

// greet exchanges handshakes. self is true if there's no point calling again.
func (t *Torrent) greet(c net.Conn, enc bool) (_ net.Conn, id [20]byte, ext, self bool, err error) {
	c.SetDeadline(time.Now().Add(10 * time.Second))
	hs := handshake(t.hash, t.e.peerID)
	if enc {
		if c, err = mseDial(c, t.hash, hs); err != nil {
			return
		}
	} else if t.e.plainOff.Load() {
		return nil, id, false, false, errMSE
	} else {
		c.Write(hs)
	}
	var h [20]byte
	if h, id, ext, err = readHandshake(c); err != nil {
		return
	}
	c.SetDeadline(time.Time{})
	if h != t.hash || id == t.e.peerID {
		return nil, id, false, true, errBencode
	}
	return c, id, ext, false, nil
}

func newPeer(t *Torrent, c net.Conn, a netip.AddrPort, id [20]byte, ext, in bool) *Peer {
	now := time.Now()
	return &Peer{t: t, c: c, addr: a, remote: a.Addr(), in: in, ext: ext, id: id, out: make(chan []byte, 2048),
		upSig: make(chan struct{}, 1), done: make(chan struct{}), choked: true, choking: true,
		reqs: map[blockReq]time.Time{}, lastBlock: now, since: now, pexSent: map[netip.AddrPort]bool{}}
}

func (t *Torrent) join(p *Peer) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	ok := t.cancel != nil && !t.checking && len(t.peers) < maxPeers+10 && !t.e.isBlocked(p.remote)
	for q := range t.peers {
		ok = ok && q.id != p.id
	}
	i := t.addrs[p.addr]
	for a, x := range t.addrs {
		ok = ok && !(x.banned && a.Addr() == p.remote && !allowLocal)
	}
	if !ok {
		if i != nil && !p.in {
			i.busy = false
			i.next = time.Now().Add(2 * time.Minute)
		}
		return false
	}
	t.peers[p] = true
	if t.info != nil {
		p.have = make([]bool, t.info.N())
	}
	if t.nHave > 0 {
		p.send(mBitfield, t.bitfield()...)
	}
	if p.ext {
		m := map[string]any{"m": map[string]any{"ut_metadata": extMeta, "ut_pex": extPex}, "v": clientName, "reqq": 500, "p": t.e.pubPort()}
		if t.private() {
			m["m"] = map[string]any{"ut_metadata": extMeta}
		}
		if t.rawInfo != nil {
			m["metadata_size"] = len(t.rawInfo)
		}
		p.sendExt(0, m)
	}
	return true
}

func (t *Torrent) leave(p *Peer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.release(p)
	t.tally(p)
	delete(t.peers, p)
	if len(t.avail) == len(p.have) {
		for i, h := range p.have {
			if h {
				t.avail[i]--
			}
		}
	}
	if i := t.addrs[p.addr]; i != nil {
		i.busy = false
		i.seed = len(p.have) > 0 && p.nHave == len(p.have)
		i.next = time.Now().Add(time.Minute)
		if p.down+p.up == 0 {
			i.fails++
			i.next = time.Now().Add(backoff(i.fails, 2*time.Minute))
		} else {
			i.fails = 0
		}
	}
}

// ban drops p for good, along with everything it sent that isn't verified yet.
func (t *Torrent) ban(p *Peer) {
	t.known(p.addr).banned = true
	p.close()
	for _, ps := range t.active {
		if !ps.from[p] || ps.n == len(ps.got) {
			continue
		}
		clear(ps.got)
		clear(ps.from)
		ps.n, ps.free = 0, 0
		for _, r := range ps.req {
			if r == 0 {
				ps.free++
			}
		}
	}
}

// ---- downloading

// release returns p's outstanding requests to the pool; nil means every peer's.
func (t *Torrent) release(p *Peer) {
	if p == nil {
		for q := range t.peers {
			clear(q.reqs)
		}
		t.active, t.buffered = map[int]*pieceState{}, 0
		return
	}
	for r := range p.reqs {
		t.unreq(r)
	}
	clear(p.reqs)
}

func (t *Torrent) unreq(r blockReq) {
	if ps := t.active[int(r.piece)]; ps != nil {
		b := r.begin / blockSize
		if ps.req[b] > 0 {
			ps.req[b]--
			if ps.req[b] == 0 && !ps.got[b] {
				ps.free++
			}
		}
	}
}

func (t *Torrent) ask(p *Peer, i, b int, ps *pieceState) {
	r := blockReq{uint32(i), uint32(b * blockSize), uint32(min(blockSize, len(ps.buf)-b*blockSize))}
	if ps.req[b] == 0 {
		ps.free--
	}
	ps.req[b]++
	p.reqs[r] = time.Now()
	p.sendReq(mRequest, r)
}

func (t *Torrent) fill(p *Peer) { // holds mu
	if t.info == nil || t.checking || p.choked || !p.wanting || t.cancel == nil || t.choosing || t.nGot == t.nNeed {
		return
	}
	target := min(250, max(8, int(p.dRate*3/blockSize)+8))
	if time.Since(p.lastBlock) > 20*time.Second {
		target = 1
	}
	if len(p.reqs) > target*3/4 {
		return
	}
	free := 0
	for i, ps := range t.active {
		if ps.free > 0 && p.have[i] {
			for b := 0; b < len(ps.got) && ps.free > 0 && len(p.reqs) < target; b++ {
				if !ps.got[b] && ps.req[b] == 0 {
					t.ask(p, i, b, ps)
				}
			}
		}
		free += ps.free
	}
	for len(p.reqs) < target {
		if t.buffered >= maxBuffers && len(p.reqs) > 0 {
			return
		}
		i := -1
		if t.watch != nil {
			i = t.inOrder(p)
		}
		if i < 0 {
			i = t.rarest(p)
		}
		if i < 0 {
			break
		}
		size := t.info.Size(i)
		n := int((size + blockSize - 1) / blockSize)
		ps := &pieceState{buf: make([]byte, size), got: make([]bool, n), req: make([]uint8, n), free: n, since: time.Now(), from: map[*Peer]bool{}}
		t.active[i] = ps
		t.buffered += size
		for b := 0; b < n && len(p.reqs) < target; b++ {
			t.ask(p, i, b, ps)
		}
		free += ps.free
	}
	if t.watch != nil {
		t.hurry(p, target)
	}
	// Endgame: everything left is already requested, so ask a second peer too.
	left := t.nNeed - t.nGot
	for i := range t.active {
		if t.need[i] {
			left--
		}
	}
	if free == 0 && left == 0 {
		for i, ps := range t.active {
			if !p.have[i] {
				continue
			}
			for b := range ps.got {
				if len(p.reqs) >= min(target, 16) {
					return
				}
				k := blockReq{uint32(i), uint32(b * blockSize), uint32(min(blockSize, len(ps.buf)-b*blockSize))}
				if _, mine := p.reqs[k]; !mine && !ps.got[b] && ps.req[b] < 3 {
					t.ask(p, i, b, ps)
				}
			}
		}
	}
}

func (t *Torrent) rarest(p *Peer) int {
	best, ba, ties := -1, 0, 0
	for i, h := range p.have {
		if !h || t.have[i] || !t.need[i] || t.active[i] != nil {
			continue
		}
		a := t.avail[i]
		if best < 0 || a < ba {
			best, ba, ties = i, a, 1
		} else if a == ba {
			if ties++; rand.IntN(ties) == 0 {
				best = i
			}
		}
	}
	return best
}

func (t *Torrent) onBlock(p *Peer, r blockReq, data []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p.down += int64(len(data))
	t.e.stats.add(int64(len(data)), 0, 0)
	t.downloaded += int64(len(data))
	p.lastBlock = time.Now()
	_, mine := p.reqs[r]
	delete(p.reqs, r)
	ps := t.active[int(r.piece)]
	b := int(r.begin / blockSize)
	if ps == nil || r.begin%blockSize != 0 || b >= len(ps.got) || len(data) != min(blockSize, len(ps.buf)-b*blockSize) {
		t.fill(p)
		return
	}
	if mine && ps.req[b] > 0 {
		ps.req[b]--
		if ps.req[b] == 0 && !ps.got[b] {
			ps.free++
		}
	}
	if !ps.got[b] {
		if ps.req[b] == 0 {
			ps.free--
		}
		ps.got[b] = true
		ps.n++
		ps.from[p] = true
		copy(ps.buf[r.begin:], data)
		if ps.req[b] > 0 {
			for q := range t.peers {
				if _, ok := q.reqs[r]; ok {
					delete(q.reqs, r)
					ps.req[b]--
					q.sendReq(mCancel, r)
				}
			}
		}
		if ps.n == len(ps.got) {
			go t.finishPiece(int(r.piece), ps, t.st)
		}
	}
	t.fill(p)
}

func (t *Torrent) finishPiece(i int, ps *pieceState, st *Storage) {
	good := sha1.Sum(ps.buf) == [20]byte(st.info.Hashes[i*20:i*20+20])
	if good {
		if err := st.write(int64(i)*st.info.PieceLen, ps.buf); err != nil {
			t.fail("Can’t save to disk: " + diskErr(err))
			return
		}
	}
	t.mu.Lock()
	if t.active[i] != ps { // stopped or rechecked meanwhile
		t.mu.Unlock()
		return
	}
	delete(t.active, i)
	t.buffered -= int64(len(ps.buf))
	if !good {
		for q := range ps.from {
			k := t.known(q.addr)
			if k.strikes++; len(ps.from) == 1 || k.strikes >= 5 {
				t.ban(q)
			}
		}
		t.mu.Unlock()
		return
	}
	t.have[i] = true
	t.nHave++
	t.done += int64(len(ps.buf))
	if t.st != st { // the choice of files changed while this was being saved
		t.st.write(int64(i)*st.info.PieceLen, ps.buf)
		st = t.st
	}
	fin := false
	if t.need[i] {
		t.nGot++
		t.gotBytes += int64(len(ps.buf))
		fin = t.nGot == t.nNeed
	}
	for p := range t.peers {
		if !p.have[i] {
			p.send(mHave, u32s(uint32(i))...)
		}
		if fin {
			t.want(p, false)
		} else {
			t.fill(p)
		}
	}
	if fin {
		t.completed = time.Now()
		st.finish()
		go t.e.chime()
		if !t.counted { // once each, even if more files are chosen later
			t.counted = true
			t.e.stats.add(0, 0, 1)
		}
		go t.e.finished(t.name)
		for range t.trackers {
			select {
			case t.kick <- "completed":
			default:
			}
		}
	}
	t.mu.Unlock()
	t.e.dirty.Store(true)
}

// ---- upkeep

func (t *Torrent) unchokedCount() int {
	n := 0
	for p := range t.peers {
		if !p.choking && p.interested {
			n++
		}
	}
	return n
}

func (t *Torrent) setChoke(p *Peer, c bool) {
	if p.choking == c {
		return
	}
	p.choking = c
	if c {
		p.upq = nil
		p.send(mChoke)
	} else {
		p.send(mUnchoke)
	}
}

func (t *Torrent) rechoke() {
	var l []*Peer
	for p := range t.peers {
		if p.interested {
			l = append(l, p)
		} else {
			t.setChoke(p, true)
		}
	}
	seed := t.complete()
	sort.Slice(l, func(i, j int) bool {
		if seed {
			return l[i].uRate > l[j].uRate
		}
		return l[i].dRate > l[j].dRate
	})
	if len(l) > uploadSlots {
		if t.tick%30 == 0 || t.optimistic == nil || !t.peers[t.optimistic] {
			t.optimistic = l[uploadSlots-1+rand.IntN(len(l)-uploadSlots+1)]
		}
	}
	n := 0
	for _, p := range l {
		up := n < uploadSlots-1 || p == t.optimistic || len(l) <= uploadSlots
		if up && p != t.optimistic {
			n++
		}
		t.setChoke(p, !up)
	}
}

func (t *Torrent) loop(ctx context.Context) {
	tk := time.NewTicker(time.Second)
	defer tk.Stop()
	for {
		t.mu.Lock()
		if ctx.Err() != nil {
			t.mu.Unlock()
			return
		}
		t.second()
		t.mu.Unlock()
		select {
		case <-tk.C:
		case <-ctx.Done():
			return
		}
	}
}

func (t *Torrent) second() {
	t.tick++
	now := time.Now()
	var d, u float64
	for p := range t.peers {
		p.dRate = p.dRate*0.8 + float64(p.down-p.lastD)*0.2
		p.uRate = p.uRate*0.8 + float64(p.up-p.lastU)*0.2
		p.lastD, p.lastU = p.down, p.up
		d += p.dRate
		u += p.uRate
		if len(p.reqs) > 0 && now.Sub(p.lastBlock) > 25*time.Second {
			t.release(p) // stalled: let someone else fetch these
			if now.Sub(p.lastBlock) > 90*time.Second && t.downloading() {
				p.close()
			}
		}
		if p.meta != nil && t.info == nil && now.Sub(p.metaAsked) > 10*time.Second {
			p.askMeta()
		}
		t.fill(p)
		if t.tick%5 == 0 {
			t.tally(p)
		}
		if t.tick%10 == 0 {
			t.review(p)
			useless := now.Sub(p.since) > 5*time.Second && t.complete() && p.nHave == len(p.have)
			idle := now.Sub(p.since) > 3*time.Minute && now.Sub(p.lastBlock) > 3*time.Minute && !p.interested && !p.wanting && len(t.peers) > maxPeers/2
			if useless || idle {
				p.close()
			}
		}
		if t.tick%60 == 0 && p.utPex != 0 && !t.private() {
			t.sendPex(p)
		}
	}
	if d < 1 {
		d = 0
	}
	if u < 1 {
		u = 0
	}
	if t.tick%15 == 2 {
		t.room()
	}
	if t.tick%30 == 1 && len(t.peers) > 0 && !allowLocal {
		go t.e.geo.ready() // needed for the countries totals
	}
	t.dRate, t.uRate = d, u
	t.sample()
	if d > 2000 || t.checking {
		t.lastFast = now
	}
	if t.tick%10 == 0 {
		t.rechoke()
	}
	t.connect()
}

func (t *Torrent) downloading() bool { return t.info != nil && t.nGot < t.nNeed }

func (t *Torrent) sendPex(p *Peer) {
	var a4, a6, f4, f6 []byte
	n := 0
	for q := range t.peers {
		if q == p || p.pexSent[q.addr] || q.addr.Port() == 0 || q.in && t.addrs[q.addr] == nil || n >= 50 {
			continue
		}
		p.pexSent[q.addr] = true
		n++
		flag := byte(0)
		if len(q.have) > 0 && q.nHave == len(q.have) {
			flag = 2 // has everything
		}
		if q.addr.Addr().Is4() {
			a4, f4 = append(a4, compactAddr(q.addr)...), append(f4, flag)
		} else {
			a6, f6 = append(a6, compactAddr(q.addr)...), append(f6, flag)
		}
	}
	if n > 0 {
		p.sendExt(p.utPex, map[string]any{"added": a4, "added.f": f4, "added6": a6, "added6.f": f6, "dropped": "", "dropped6": ""})
	}
}

func (t *Torrent) dhtLoop(ctx context.Context) {
	for t.e.dht != nil {
		t.mu.Lock()
		skip := t.private() || t.checking
		few, seeding := len(t.peers) < 10, t.complete()
		t.mu.Unlock()
		if !skip {
			t.e.dht.lookup(ctx, t.hash, true, t.foundPeers)
		}
		wait := 10 * time.Minute
		if skip || t.e.dht.count() < 8 {
			wait = 5 * time.Second
		} else if few && seeding {
			wait = 3 * time.Minute
		} else if few {
			wait = time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (t *Torrent) trackerLoop(ctx context.Context, tr string) {
	event, fails := "started", 0
	for {
		t.mu.Lock()
		r := announceReq{hash: t.hash, id: t.e.peerID, port: t.e.pubPort(), up: t.uploaded, down: t.downloaded, left: 1, event: event, want: 100}
		if t.info != nil {
			r.left = t.info.Total - t.done
		}
		t.mu.Unlock()
		t.mu.Lock()
		in := t.track[tr]
		if in == nil {
			in = &trackInfo{seeds: -1}
			t.track[tr] = in
		}
		in.busy = true
		t.mu.Unlock()
		seeds := -1
		r.seeds = &seeds
		peers, iv, err := announce(ctx, tr, r)
		if ctx.Err() != nil {
			break
		}
		t.mu.Lock()
		if err != nil {
			t.trErr[tr] = err.Error()
			fails++
			iv = min(30*time.Minute, time.Duration(fails*fails)*15*time.Second)
		} else {
			delete(t.trErr, tr)
			fails, event = 0, ""
			iv = min(2*time.Hour, max(time.Minute, iv))
			in.found, in.seeds = len(peers), seeds
		}
		in.busy, in.next = false, time.Now().Add(iv)
		t.addPeers(peers, false)
		t.connect()
		t.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-time.After(iv):
		case ev := <-t.kick:
			if event == "" {
				event = ev
			}
		}
		if ctx.Err() != nil {
			break
		}
	}
	if event != "started" && t.e.hold.Load()&holdVPN == 0 { // without the VPN, say nothing
		t.mu.Lock()
		r := announceReq{hash: t.hash, id: t.e.peerID, port: t.e.pubPort(), up: t.uploaded, down: t.downloaded, event: "stopped"}
		if t.info != nil {
			r.left = t.info.Total - t.done
		}
		t.mu.Unlock()
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		announce(c, tr, r)
		cancel()
	}
}
