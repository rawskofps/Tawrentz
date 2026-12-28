package main

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Making a torrent out of files on this computer.

type making struct {
	Name  string `json:"name"`
	Total int64  `json:"total"`
	Done  int64  `json:"done"`
	Hash  string `json:"hash"` // set when it's ready
	Err   string `json:"err"`
	Busy  bool   `json:"busy"`
	stop  context.CancelFunc
}

type srcFile struct {
	path string
	rel  []string
	size int64
}

// gather lists what goes in, leaving out hidden files and shortcuts.
func gather(top string) (l []srcFile, total int64, err error) {
	st, err := os.Lstat(top)
	if err != nil {
		return nil, 0, errors.New("That file or folder can’t be found.")
	}
	ok := func(part string, first bool) error {
		if clean(part, first) != part {
			return fmt.Errorf("“%s” has a name that won’t work on other computers. Rename it and try again.", part)
		}
		return nil
	}
	if err := ok(filepath.Base(top), true); err != nil {
		return nil, 0, err
	}
	if st.Mode().IsRegular() {
		if st.Size() == 0 {
			return nil, 0, errors.New("That file is empty.")
		}
		return []srcFile{{top, nil, st.Size()}}, st.Size(), nil
	}
	if !st.IsDir() {
		return nil, 0, errors.New("Choose a file or a folder.")
	}
	err = filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return errors.New("Tawrentz isn’t allowed to read everything in that folder.")
		}
		if p == top {
			return nil
		}
		n := d.Name()
		if n[0] == '.' || strings.EqualFold(n, "Thumbs.db") || strings.EqualFold(n, "desktop.ini") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if err := ok(n, false); err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		i, err := d.Info()
		if err != nil {
			return errors.New("The files changed while Tawrentz was reading them. Try again.")
		}
		r, _ := filepath.Rel(top, p)
		l = append(l, srcFile{p, strings.Split(r, string(filepath.Separator)), i.Size()})
		total += i.Size()
		if len(l) > 50000 {
			return errors.New("That folder has too many files in it.")
		}
		return nil
	})
	if err == nil && total == 0 {
		err = errors.New("There’s nothing to share in that folder.")
	}
	return
}

func pieceSize(total int64) int64 {
	p := int64(32 << 10)
	for p < 16<<20 && total/p > 1500 {
		p *= 2
	}
	return p
}

// hashFiles reads every file in order and returns the info dictionary.
func hashFiles(ctx context.Context, name string, l []srcFile, total int64, private bool, did func(int64)) ([]byte, error) {
	pl := pieceSize(total)
	var sums []byte
	h, fill := sha1.New(), int64(0)
	buf := make([]byte, 256<<10)
	for _, f := range l {
		fh, err := os.Open(f.path)
		if err != nil {
			return nil, errors.New("Tawrentz isn’t allowed to read “" + filepath.Base(f.path) + "”.")
		}
		got := int64(0)
		for {
			if ctx.Err() != nil {
				fh.Close()
				return nil, ctx.Err()
			}
			n, err := fh.Read(buf[:min(int64(len(buf)), pl-fill)])
			h.Write(buf[:n])
			got += int64(n)
			did(int64(n))
			if fill += int64(n); fill == pl {
				sums = h.Sum(sums)
				h.Reset()
				fill = 0
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				fh.Close()
				return nil, errors.New("“" + filepath.Base(f.path) + "” couldn’t be read.")
			}
		}
		fh.Close()
		if got != f.size {
			return nil, errors.New("The files changed while Tawrentz was reading them. Try again.")
		}
	}
	if fill > 0 {
		sums = h.Sum(sums)
	}
	m := map[string]any{"name": name, "piece length": pl, "pieces": sums}
	if private {
		m["private"] = 1
	}
	if len(l) == 1 && l[0].rel == nil {
		m["length"] = total
	} else {
		var fs []any
		for _, f := range l {
			var p []any
			for _, x := range f.rel {
				p = append(p, x)
			}
			fs = append(fs, map[string]any{"length": f.size, "path": p})
		}
		m["files"] = fs
	}
	return bencode(m), nil
}

func (e *Engine) makeTorrent(top, trackers string, private bool) error {
	top = filepath.Clean(top)
	if !filepath.IsAbs(top) || filepath.Dir(top) == top {
		return errors.New("Choose a file or a folder.")
	}
	var trs []string
	for _, s := range strings.Fields(strings.ReplaceAll(trackers, ",", " ")) {
		if !okTracker(s) {
			return errors.New("“" + s + "” isn’t a tracker address.")
		}
		trs = mergeStr(trs, s)
	}
	if private && len(trs) == 0 {
		return errors.New("A private torrent needs a tracker.")
	}
	l, total, err := gather(top)
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(context.Background())
	e.makeMu.Lock()
	if e.make.Busy {
		e.makeMu.Unlock()
		stop()
		return errors.New("Another torrent is still being made.")
	}
	e.make = making{Name: filepath.Base(top), Total: total, Busy: true, stop: stop}
	e.makeMu.Unlock()
	go func() {
		defer stop()
		raw, err := hashFiles(ctx, filepath.Base(top), l, total, private, func(n int64) {
			e.makeMu.Lock()
			e.make.Done += n
			e.makeMu.Unlock()
		})
		var t *Torrent
		if err == nil {
			t, err = e.addMade(raw, trs, filepath.Dir(top))
		}
		e.makeMu.Lock()
		defer e.makeMu.Unlock()
		e.make.Busy = false
		if ctx.Err() != nil {
			e.make = making{}
		} else if err != nil {
			e.make.Err = err.Error()
		} else {
			e.make.Hash = t.hex()
		}
	}()
	return nil
}

// addMade shares a torrent whose files are already in place in dir.
func (e *Engine) addMade(raw []byte, trackers []string, dir string) (*Torrent, error) {
	in, err := parseInfo(raw)
	if err != nil {
		return nil, errors.New("Those files can’t be made into a torrent.")
	}
	h := sha1.Sum(raw)
	e.mu.Lock()
	if e.torrents[h] != nil {
		e.mu.Unlock()
		return nil, errDup
	}
	t := e.newTorrent(h, in.Name, dir)
	t.trackers = trackers
	t.mu.Lock()
	t.setInfo(raw, in)
	for i := range t.have {
		t.have[i] = true
		t.done += in.Size(i)
	}
	t.nHave = in.N()
	t.recount()
	t.completed, t.counted = time.Now(), true
	t.mu.Unlock()
	e.torrents[h] = t
	e.mu.Unlock()
	e.saveInfo(h, raw)
	t.request()
	e.save()
	return t, nil
}

// torrentFile is the .torrent file for t.
func (t *Torrent) torrentFile() ([]byte, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.info == nil {
		return nil, errors.New("Still getting this torrent ready. Try again in a moment.")
	}
	b := []byte("d")
	if len(t.trackers) > 0 {
		b = append(b, "8:announce"...)
		b = append(b, bencode(t.trackers[0])...)
		var tiers []any
		for _, x := range t.trackers {
			tiers = append(tiers, []any{x})
		}
		b = append(append(b, "13:announce-list"...), bencode(tiers)...)
	}
	b = append(append(b, "10:created by"...), bencode("Tawrentz "+appVersion)...)
	b = append(append(b, "4:info"...), t.rawInfo...)
	return append(b, 'e'), nil
}

// saveNew writes b into the download folder without replacing anything.
func (e *Engine) saveNew(name, ext string, b []byte) (string, error) {
	e.mu.Lock()
	dir := e.set.Dir
	e.mu.Unlock()
	name = clean(name, true)
	for i := 1; i < 1000; i++ {
		p := filepath.Join(dir, name+ext)
		if i > 1 {
			p = filepath.Join(dir, fmt.Sprintf("%s %d%s", name, i, ext))
		}
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err == nil {
			_, err = f.Write(b)
			if e2 := f.Close(); err == nil {
				err = e2
			}
		}
		if err != nil {
			return "", errors.New("Couldn’t save to your download folder.")
		}
		return p, nil
	}
	return "", errors.New("Couldn’t save to your download folder.")
}
