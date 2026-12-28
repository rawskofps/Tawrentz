package main

import (
	"crypto/sha1"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Noticing when finished files have been moved or deleted, and finding them again.

// gone reports whether something that was downloaded isn't there any more. Files
// that can't be read for another reason, such as permission, don't count.
func (s *Storage) gone() bool {
	for i := range s.info.Files {
		f := &s.info.Files[i]
		if f.Pad || f.Length == 0 || i < len(s.skip) && s.skip[i] {
			continue
		}
		st, err := os.Stat(filepath.Join(s.dir, s.rel(f)))
		if errors.Is(err, fs.ErrNotExist) || err == nil && st.Size() < f.Length {
			return true
		}
	}
	return false
}

// checkLost looks for finished torrents whose files have gone.
func (e *Engine) checkLost(tick int) {
	var names []string
	for _, t := range e.list() {
		t.mu.Lock()
		look := t.complete() && t.st != nil && !t.checking && t.err == "" && !t.removed && (len(t.info.Files) < 500 || tick%60 == 0)
		st := t.st
		t.mu.Unlock()
		if !look || !st.gone() {
			continue
		}
		t.mu.Lock()
		if t.st == st && t.err == "" && !t.checking && !t.removed {
			t.quiet = t.paused
			t.stopLocked()
			t.err = missingFiles
			names = append(names, t.name)
			e.dirty.Store(true)
		}
		t.mu.Unlock()
	}
	switch len(names) {
	case 0:
	case 1:
		e.say("“" + names[0] + "” has been moved or deleted.")
	default:
		e.say("The files of several torrents have been moved or deleted.")
	}
}

// matches reports whether the torrent's files could be the ones at p, going by
// their names and sizes, and then by reading some of them.
func (t *Torrent) matches(st *Storage, have []bool, p string) bool {
	s := *st
	s.dir, s.name = filepath.Dir(p), filepath.Base(p)
	if s.gone() {
		return false
	}
	if one := &s.info.Files[0]; !s.info.Multi {
		if fi, err := os.Stat(p); err != nil || fi.IsDir() || fi.Size() != one.Length {
			return false
		}
	}
	var l []int
	for i, h := range have {
		if h {
			l = append(l, i)
		}
	}
	if len(l) == 0 {
		return false
	}
	for k := range 9 {
		i := l[(len(l)-1)*k/8]
		b := make([]byte, s.info.Size(i))
		if s.read(int64(i)*s.info.PieceLen, b) != nil || sha1.Sum(b) != [20]byte(s.info.Hashes[i*20:i*20+20]) {
			return false
		}
	}
	return true
}

// locate finds the torrent's files again: at p, which the person picked, or with
// no p by looking around the folders that Tawrentz saves to. It returns where
// they are, or "" if they weren't found.
func (e *Engine) locate(t *Torrent, p string) (string, error) {
	t.mu.Lock()
	st, have, name, dir := t.st, append([]bool{}, t.have...), t.saveName, t.dir
	ok := t.err == missingFiles && st != nil && !t.checking
	t.mu.Unlock()
	if !ok {
		return "", errors.New("This torrent’s files aren’t missing.")
	}
	found := ""
	try := func(c string) bool {
		if !e.pathTaken(t, c) && t.matches(st, have, c) {
			found = c
		}
		return found != ""
	}
	// look tries everything in d that could be it.
	left := 30000
	var look func(d string, deep int) bool
	look = func(d string, deep int) bool {
		if try(filepath.Join(d, name)) {
			return true
		}
		l, err := os.ReadDir(d)
		if err != nil {
			return false
		}
		var in []string
		for _, x := range l {
			if left--; left < 0 {
				return false
			}
			q := filepath.Join(d, x.Name())
			if strings.HasPrefix(x.Name(), ".") {
				continue
			}
			if x.IsDir() {
				if st.info.Multi && try(q) {
					return true
				}
				in = append(in, q)
			} else if !st.info.Multi {
				if fi, err := x.Info(); err == nil && fi.Mode().IsRegular() && fi.Size() == st.info.Files[0].Length && try(q) {
					return true
				}
			}
		}
		if deep > 0 {
			for _, q := range in {
				if look(q, deep-1) {
					return true
				}
			}
		}
		return false
	}
	if p != "" {
		fi, err := os.Stat(p)
		if err != nil || !filepath.IsAbs(p) {
			return "", errors.New("That can’t be found.")
		}
		if !try(p) {
			if fi.IsDir() {
				look(p, 3)
			} else if st.info.Multi { // a file from inside the folder
				for d, i := filepath.Dir(p), 0; i < 4 && d != filepath.Dir(d); d, i = filepath.Dir(d), i+1 {
					if try(d) {
						break
					}
				}
			}
		}
		if found == "" {
			return "", errors.New("Those aren’t the files from this torrent, or they’ve been changed.")
		}
	} else {
		e.mu.Lock()
		dirs := []string{dir, e.set.Dir}
		for _, c := range e.set.Cats {
			dirs = append(dirs, c.Dir)
		}
		e.mu.Unlock()
		seen := map[string]bool{"": true}
		for _, d := range dirs {
			if !seen[d] {
				if seen[d] = true; look(d, 2) {
					break
				}
			}
		}
		if found == "" {
			return "", nil
		}
	}
	t.mu.Lock()
	if t.err != missingFiles || t.checking || t.removed {
		t.mu.Unlock()
		return "", errors.New("Please try that again.")
	}
	ns := *st
	ns.dir, ns.name = filepath.Dir(found), filepath.Base(found)
	t.st, t.dir, t.saveName = &ns, ns.dir, ns.name
	t.err, t.checking = "", true
	quiet := t.quiet
	t.quiet = false
	t.mu.Unlock()
	go func() {
		t.check(false)
		t.mu.Lock()
		whole := t.complete()
		t.mu.Unlock()
		if whole && !quiet { // never download over something they've changed
			t.request()
		}
	}()
	e.dirty.Store(true)
	return found, nil
}
