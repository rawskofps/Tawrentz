package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// Watching while downloading: pieces are fetched in playing order, and a local
// address hands the file to a video player, waiting for parts not here yet.

var mediaTypes = map[string]string{".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".mkv": "video/x-matroska", ".webm": "video/webm",
	".avi": "video/x-msvideo", ".mpg": "video/mpeg", ".mpeg": "video/mpeg", ".ts": "video/mp2t", ".m2ts": "video/mp2t", ".wmv": "video/x-ms-wmv", ".flv": "video/x-flv", ".ogv": "video/ogg",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".flac": "audio/flac", ".ogg": "audio/ogg", ".wav": "audio/wav"}

const watchBuffer = 6 << 20 // what to have before opening the player

func (in *Info) fileName(i int) string {
	if p := in.Files[i].Path; len(p) > 0 {
		return p[len(p)-1]
	}
	return in.Name
}

func (in *Info) media(i int) string {
	if in.Files[i].Pad || in.Files[i].Length == 0 {
		return ""
	}
	return mediaTypes[strings.ToLower(path.Ext(in.fileName(i)))]
}

type mediaFile struct {
	Index int    `json:"index"`
	Name  string `json:"name"`
	Size  int64  `json:"size"`
}

func (in *Info) mediaFiles() []mediaFile {
	out := []mediaFile{}
	for i := range in.Files {
		if in.media(i) != "" {
			out = append(out, mediaFile{i, in.fileName(i), in.Files[i].Length})
		}
	}
	return out
}

// watching describes what is being played; guarded by t.mu.
type watching struct {
	file        int
	first, last int // pieces of the file
	at          int // the piece the player needs next
}

func (t *Torrent) setWatch(i int) { // holds mu
	f := &t.info.Files[i]
	if t.watch != nil && t.watch.file == i {
		return
	}
	a, b := int(f.Offset/t.info.PieceLen), int((f.Offset+f.Length-1)/t.info.PieceLen)
	t.watch = &watching{i, a, b, a}
}

// inOrder picks the next piece p can give us for what's being watched, or -1.
func (t *Torrent) inOrder(p *Peer) int {
	w := t.watch
	ok := func(i int) bool { return p.have[i] && !t.have[i] && t.need[i] && t.active[i] == nil }
	if ok(w.first) {
		return w.first
	}
	// Players look at the end of the file early on.
	tail := max(w.first, w.last-int(1<<20/t.info.PieceLen))
	for i := w.last; i >= tail; i-- {
		if ok(i) {
			return i
		}
	}
	for i := w.at; i <= w.last; i++ {
		if ok(i) {
			return i
		}
	}
	for i := w.first; i < w.at; i++ {
		if ok(i) {
			return i
		}
	}
	return -1
}

// hurry also asks p for blocks the player is waiting on that someone else is slow to send.
func (t *Torrent) hurry(p *Peer, target int) {
	for i := t.watch.at; i <= min(t.watch.at+2, t.watch.last); i++ {
		ps := t.active[i]
		if ps == nil || !p.have[i] || time.Since(ps.since) < 4*time.Second {
			continue
		}
		for b := range ps.got {
			if len(p.reqs) >= target {
				return
			}
			k := blockReq{uint32(i), uint32(b * blockSize), uint32(min(blockSize, len(ps.buf)-b*blockSize))}
			if _, mine := p.reqs[k]; !mine && !ps.got[b] && ps.req[b] < 2 {
				t.ask(p, i, b, ps)
			}
		}
	}
}

// buffered reports whether there is enough of the file to start playing.
func (t *Torrent) watchReady() bool { // holds mu
	w := t.watch
	f := &t.info.Files[w.file]
	end := int((f.Offset + min(f.Length, watchBuffer) - 1) / t.info.PieceLen)
	for i := w.first; i <= end; i++ {
		if !t.have[i] {
			return false
		}
	}
	return t.have[w.last]
}

// play opens file i in a player as soon as enough has arrived.
func (e *Engine) play(t *Torrent, i int) (ready bool, err error) {
	return e.playWith(t, i, openPlayer)
}

// playWith gets file i ready and hands its local address to open.
func (e *Engine) playWith(t *Torrent, i int, open func(string) error) (ready bool, err error) {
	t.mu.Lock()
	if t.info == nil || t.checking {
		t.mu.Unlock()
		return false, errors.New("Still getting this torrent ready. Try again in a moment.")
	}
	if i < 0 || i >= len(t.info.Files) || t.info.media(i) == "" {
		t.mu.Unlock()
		return false, errors.New("There’s nothing to play in this torrent.")
	}
	if i < len(t.skip) && t.skip[i] || t.choosing { // they want it after all
		var out []int
		for j := range t.info.Files {
			if j != i && (t.choosing || j < len(t.skip) && t.skip[j]) {
				out = append(out, j)
			}
		}
		t.mu.Unlock()
		if err := t.choose(out); err != nil {
			return false, err
		}
		t.mu.Lock()
	}
	if t.err == missingFiles || t.complete() && t.st != nil && !t.st.exists() {
		t.mu.Unlock()
		return false, errors.New("This file has been moved or deleted, so it can’t be played.")
	}
	t.setWatch(i)
	w := t.watch
	name := t.info.fileName(i)
	ready = t.watchReady()
	idle := t.cancel == nil
	t.force = t.force || !t.complete()
	t.mu.Unlock()
	addr := e.base + "/stream/" + e.streamKey + "/" + t.hex() + "/" + strconv.Itoa(i) + "/" + url.PathEscape(name)
	if ready {
		return true, open(addr)
	}
	if idle {
		t.request()
	}
	t.mu.Lock()
	again := t.opening != nil
	t.opening = open
	t.mu.Unlock()
	if again {
		return false, nil
	}
	go func() {
		defer func() { t.mu.Lock(); t.opening = nil; t.mu.Unlock() }()
		for {
			time.Sleep(300 * time.Millisecond)
			t.mu.Lock()
			gone := t.removed || t.paused || t.watch != w
			ok := !gone && !t.checking && t.watchReady()
			open := t.opening
			t.mu.Unlock()
			if gone {
				return
			}
			if ok {
				if err := open(addr); err != nil {
					e.say(err.Error())
				}
				return
			}
		}
	}()
	return false, nil
}

func (e *Engine) say(s string) { e.mu.Lock(); e.notice = s; e.mu.Unlock() }

// streamReader reads a file from the torrent, waiting for each piece it needs.
type streamReader struct {
	ctx context.Context
	t   *Torrent
	f   File
	i   int
	pos int64
}

func (s *streamReader) Seek(o int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		o += s.pos
	case io.SeekEnd:
		o += s.f.Length
	}
	if o < 0 {
		return 0, errors.New("bad position")
	}
	s.pos = o
	return o, nil
}

func (s *streamReader) Read(b []byte) (int, error) {
	if s.pos >= s.f.Length {
		return 0, io.EOF
	}
	t := s.t
	off := s.f.Offset + s.pos
	for {
		t.mu.Lock()
		pl := t.info.PieceLen
		p := int(off / pl)
		have := p < len(t.have) && t.have[p]
		if t.watch != nil && t.watch.file == s.i && !t.complete() && p != t.watch.last {
			t.watch.at = p
			if have { // look a little ahead of what's being read
				t.watch.at = min(p+1, t.watch.last)
			}
		}
		st, gone := t.st, t.removed || t.err != ""
		t.mu.Unlock()
		if gone {
			return 0, io.ErrUnexpectedEOF
		}
		if have {
			n := min(int64(len(b)), int64(p+1)*pl-off, s.f.Length-s.pos)
			if err := st.read(off, b[:n]); err != nil {
				return 0, err
			}
			s.pos += n
			return int(n), nil
		}
		select {
		case <-s.ctx.Done():
			return 0, s.ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// earlyHeaders sends the reply's headers at once, so a player doesn't give up
// while we wait for the data.
type earlyHeaders struct{ http.ResponseWriter }

func (w earlyHeaders) WriteHeader(c int) {
	w.ResponseWriter.WriteHeader(c)
	http.NewResponseController(w.ResponseWriter).Flush()
}

func (e *Engine) stream(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("key") != e.streamKey {
		http.NotFound(w, r)
		return
	}
	var t *Torrent
	for _, x := range e.list() {
		if x.hex() == r.PathValue("hash") {
			t = x
		}
	}
	i, err := strconv.Atoi(r.PathValue("file"))
	if t == nil || err != nil {
		http.NotFound(w, r)
		return
	}
	t.mu.Lock()
	in := t.info
	t.mu.Unlock()
	if in == nil || i < 0 || i >= len(in.Files) || in.media(i) == "" {
		http.NotFound(w, r)
		return
	}
	serveMedia(w, r, t, in, i)
}

func serveMedia(w http.ResponseWriter, r *http.Request, t *Torrent, in *Info, i int) {
	ct := in.media(i)
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(earlyHeaders{w}, r, "", time.Time{}, &streamReader{ctx: r.Context(), t: t, f: in.Files[i], i: i})
}
