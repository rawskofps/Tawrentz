package main

import (
	"errors"
	"os"
	"path/filepath"
)

// Choosing files. A piece is needed if any chosen file has data in it. Pieces
// on the edge of a skipped file hold some of that file too; that part is kept
// in a side file, so nothing unwanted turns up in the download folder.

// aside reports whether file i's data belongs in the side file.
func (s *Storage) aside(root *os.Root, i int) bool {
	if i >= len(s.skip) || !s.skip[i] {
		return false
	}
	_, err := root.Stat(s.rel(&s.info.Files[i]))
	return err != nil // a file that's already there carries on being used
}

func (t *Torrent) partsFile() string {
	return filepath.Join(t.e.data, "torrents", t.hex()+".parts")
}

// recount works out what is needed and how much of it we have.
func (t *Torrent) recount() { // holds mu
	in := t.info
	t.need = make([]bool, in.N())
	t.nNeed, t.nGot, t.needBytes, t.gotBytes, t.selected = 0, 0, 0, 0, 0
	for i := range in.Files {
		f := &in.Files[i]
		if f.Pad || i < len(t.skip) && t.skip[i] {
			continue
		}
		t.selected += f.Length
		if f.Length == 0 {
			continue
		}
		for p := f.Offset / in.PieceLen; p <= (f.Offset+f.Length-1)/in.PieceLen; p++ {
			t.need[p] = true
		}
	}
	for i, n := range t.need {
		if n {
			t.nNeed++
			t.needBytes += in.Size(i)
			if t.have[i] {
				t.nGot++
				t.gotBytes += in.Size(i)
			}
		}
	}
}

type choice struct {
	Index    int     `json:"index"`
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
	Skip     bool    `json:"skip"`
}

func (t *Torrent) choices() ([]choice, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.info == nil {
		return nil, errors.New("The list of files hasn’t arrived yet. Try again in a moment.")
	}
	out := []choice{}
	for i := range t.info.Files {
		if f := &t.info.Files[i]; !f.Pad {
			out = append(out, choice{i, joinName(f, t.info), f.Length, t.fileProgress(f), i < len(t.skip) && t.skip[i]})
		}
	}
	return out, nil
}

// choose sets which files to leave out, and carries on with the rest.
func (t *Torrent) choose(skipped []int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.info == nil || t.checking {
		return errors.New("Still getting this torrent ready. Try again in a moment.")
	}
	skip := make([]bool, len(t.info.Files))
	for _, i := range skipped {
		if i >= 0 && i < len(skip) {
			skip[i] = true
		}
	}
	some := false
	for i := range skip {
		some = some || !skip[i] && !t.info.Files[i].Pad
	}
	if !some {
		return errors.New("Choose at least one file.")
	}
	was := t.complete() && !t.choosing
	old := t.st
	st := *old
	st.skip = skip
	// Files that are wanted again may have edges waiting in the side file.
	for i := range skip {
		f := &t.info.Files[i]
		if skip[i] || i >= len(t.skip) || !t.skip[i] || f.Length == 0 {
			continue
		}
		if _, err := os.Stat(filepath.Join(old.dir, old.rel(f))); err == nil {
			continue
		}
		pl := t.info.PieceLen
		for p := f.Offset / pl; p*pl < f.Offset+f.Length; p++ {
			if !t.have[p] {
				continue
			}
			from, to := max(f.Offset, p*pl), min(f.Offset+f.Length, (p+1)*pl)
			b := make([]byte, to-from)
			err := old.read(from, b)
			if err == nil {
				err = st.write(from, b)
			}
			if err != nil { // fetch that piece again instead
				t.have[p] = false
				t.nHave--
				t.done -= t.info.Size(int(p))
			}
		}
	}
	t.skip, t.st = skip, &st
	t.askFirst, t.choosing = false, false
	t.recount()
	for i, ps := range t.active {
		if !t.need[i] {
			delete(t.active, i)
			t.buffered -= int64(len(ps.buf))
		}
	}
	if t.complete() {
		st.finish()
		if t.completed.IsZero() {
			t.completed = now()
		}
	} else {
		t.completed = zeroTime
		for _, a := range t.addrs {
			a.next = zeroTime // people we'd finished with are useful again
		}
		if was && t.cancel == nil {
			t.paused, t.queued, t.goalMet = false, true, false
		}
	}
	for p := range t.peers {
		t.review(p)
		t.fill(p)
	}
	t.e.dirty.Store(true)
	go t.e.schedule(false)
	return nil
}
