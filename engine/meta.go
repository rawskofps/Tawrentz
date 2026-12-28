package main

import (
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"
)

const blockSize = 16384

type File struct {
	Path   []string // below the torrent's top-level name; empty for a single file
	Length int64
	Offset int64
	Pad    bool
}

type Info struct {
	Name     string
	PieceLen int64
	Hashes   []byte
	Files    []File
	Total    int64
	Multi    bool
	Private  bool
}

func (in *Info) N() int { return len(in.Hashes) / 20 }
func (in *Info) Size(i int) int64 {
	if i == in.N()-1 {
		return in.Total - int64(i)*in.PieceLen
	}
	return in.PieceLen
}

var isWindows = runtime.GOOS == "windows"

// cleanWindows replaces what Windows doesn't allow in file names.
func cleanWindows(s string) string {
	s = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"\|?*`, r) {
			return '_'
		}
		return r
	}, s)
	if t := strings.TrimRight(s, ". "); t != s {
		s = t + "_"
	}
	base, _, _ := strings.Cut(s, ".")
	base = strings.ToUpper(strings.TrimSpace(base))
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return "_" + s
	}
	if r := []rune(base); len(r) == 4 && (string(r[:3]) == "COM" || string(r[:3]) == "LPT") && strings.ContainsRune("0123456789¹²³", r[3]) {
		return "_" + s
	}
	return s
}

// clean makes one path component from a torrent safe to use as a file name.
func clean(s string, top bool) string {
	s = strings.Map(func(r rune) rune {
		if r == '/' || r < 32 || r == 127 {
			return '_'
		}
		return r
	}, strings.ToValidUTF8(s, "_"))
	if isWindows {
		s = cleanWindows(s)
	}
	if s == "" || s == "." || s == ".." {
		return "_"
	}
	if top && s[0] == '.' {
		s = "_" + s[1:]
	}
	if len(s) > 240 {
		ext := filepath.Ext(s)
		if len(ext) > 20 {
			ext = ""
		}
		s = s[:240-len(ext)]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		s += ext
	}
	return s
}

func parseInfo(b []byte) (*Info, error) {
	v, n, _, err := bdecode(b)
	if err != nil || n != len(b) {
		return nil, errBencode
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errBencode
	}
	in := &Info{PieceLen: bint(m, "piece length"), Hashes: []byte(bstr(m, "pieces")), Private: bint(m, "private") == 1}
	name := bstr(m, "name.utf-8")
	if name == "" {
		name = bstr(m, "name")
	}
	in.Name = clean(name, true)
	if len(in.Hashes) == 0 && bint(m, "meta version") == 2 {
		return nil, errors.New("this is a v2-only torrent, which isn't supported")
	}
	if in.PieceLen <= 0 || in.PieceLen > 256<<20 || len(in.Hashes) == 0 || len(in.Hashes)%20 != 0 {
		return nil, errors.New("the torrent's piece information is invalid")
	}
	if fl, ok := m["files"].([]any); ok {
		in.Multi = true
		for _, f := range fl {
			fm, ok := f.(map[string]any)
			if !ok {
				return nil, errBencode
			}
			parts, _ := fm["path.utf-8"].([]any)
			if len(parts) == 0 {
				parts, _ = fm["path"].([]any)
			}
			if len(parts) == 0 {
				return nil, errBencode
			}
			var p []string
			for _, x := range parts {
				s, _ := x.(string)
				p = append(p, clean(s, false))
			}
			l := bint(fm, "length")
			if l < 0 || l > 1<<50 || in.Total > 1<<50 {
				return nil, errBencode
			}
			in.Files = append(in.Files, File{p, l, in.Total, strings.Contains(bstr(fm, "attr"), "p")})
			in.Total += l
		}
	} else {
		in.Total = bint(m, "length")
		in.Files = []File{{nil, in.Total, 0, false}}
	}
	if in.Total <= 0 || in.Total > 1<<50 || (in.Total+in.PieceLen-1)/in.PieceLen != int64(in.N()) {
		return nil, errors.New("the torrent's size doesn't match its pieces")
	}
	return in, nil
}

// Source is what we know about a torrent when it is added.
type Source struct {
	Hash     [20]byte
	Name     string
	Trackers []string
	Peers    []string
	RawInfo  []byte
	Cat      string // category to put it in
	Info     *Info
}

func okTracker(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https" || u.Scheme == "udp")
}

func parseTorrent(b []byte) (*Source, error) {
	v, _, ri, err := bdecode(b)
	m, ok := v.(map[string]any)
	if err != nil || !ok || ri == nil {
		return nil, errors.New("that isn't a valid torrent file")
	}
	in, err := parseInfo(ri)
	if err != nil {
		return nil, err
	}
	s := &Source{Hash: sha1.Sum(ri), Name: in.Name, RawInfo: append([]byte(nil), ri...), Info: in}
	add := func(x any) {
		if t, ok := x.(string); ok {
			s.Trackers = mergeStr(s.Trackers, t)
		}
	}
	add(m["announce"])
	if al, ok := m["announce-list"].([]any); ok {
		for _, tier := range al {
			if tl, ok := tier.([]any); ok {
				for _, x := range tl {
					add(x)
				}
			}
		}
	}
	return s, nil
}

func mergeStr(l []string, t string) []string {
	t = strings.TrimSpace(t)
	if !okTracker(t) || len(l) >= 60 {
		return l
	}
	for _, x := range l {
		if x == t {
			return l
		}
	}
	return append(l, t)
}

func parseMagnet(s string) (*Source, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || strings.ToLower(u.Scheme) != "magnet" {
		return nil, errors.New("that isn't a valid magnet link")
	}
	q := u.Query()
	src := &Source{}
	found, v2 := false, false
	for k, vs := range q {
		if k != "xt" && !strings.HasPrefix(k, "xt.") {
			continue
		}
		for _, x := range vs {
			lx := strings.ToLower(x)
			if strings.HasPrefix(lx, "urn:btmh:") {
				v2 = true
			}
			if !strings.HasPrefix(lx, "urn:btih:") {
				continue
			}
			h := x[9:]
			var b []byte
			if len(h) == 40 {
				b, err = hex.DecodeString(h)
			} else if len(h) == 32 {
				b, err = base32.StdEncoding.DecodeString(strings.ToUpper(h))
			}
			if err == nil && len(b) == 20 {
				copy(src.Hash[:], b)
				found = true
			}
		}
	}
	if !found {
		if v2 {
			return nil, errors.New("this magnet link is for a v2-only torrent, which isn't supported")
		}
		return nil, errors.New("that magnet link has no valid torrent ID")
	}
	src.Name = strings.TrimSpace(q.Get("dn"))
	if src.Name == "" {
		src.Name = hex.EncodeToString(src.Hash[:])
	}
	for _, t := range q["tr"] {
		src.Trackers = mergeStr(src.Trackers, t)
	}
	src.Peers = q["x.pe"]
	return src, nil
}
