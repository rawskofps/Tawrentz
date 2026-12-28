package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Storage maps the torrent's byte range onto files. All access goes through
// os.Root, so neither odd names nor symlinks can reach outside the folder.
type Storage struct {
	dir   string
	name  string
	info  *Info
	skip  []bool // files left out
	parts string // where edges of left-out files go
}

func (s *Storage) rel(f *File) string {
	return filepath.Join(append([]string{s.name}, f.Path...)...)
}
func (s *Storage) top() string { return filepath.Join(s.dir, s.name) }

func (s *Storage) each(off int64, b []byte, fn func(i int, f *File, fo int64, part []byte) error) error {
	for i := range s.info.Files {
		if len(b) == 0 {
			break
		}
		f := &s.info.Files[i]
		if off >= f.Offset+f.Length {
			continue
		}
		fo := off - f.Offset
		n := min(int64(len(b)), f.Length-fo)
		if err := fn(i, f, fo, b[:n]); err != nil {
			return err
		}
		b = b[n:]
		off += n
	}
	return nil
}

func (s *Storage) write(off int64, b []byte) error {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return s.each(off, b, func(i int, f *File, fo int64, part []byte) error {
		if f.Pad {
			return nil
		}
		var fh *os.File
		var err error
		if s.aside(root, i) {
			fo += f.Offset
			if fh, err = os.OpenFile(s.parts, os.O_RDWR|os.O_CREATE, 0o600); err == nil {
				prepare(fh)
			}
		} else {
			fh, err = s.create(root, f)
		}
		if err != nil {
			return err
		}
		_, err = fh.WriteAt(part, fo)
		if e := fh.Close(); err == nil {
			err = e
		}
		return err
	})
}

func (s *Storage) create(root *os.Root, f *File) (*os.File, error) {
	p := s.rel(f)
	if d := filepath.Dir(p); d != "." {
		if err := root.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	fh, err := root.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644)
	if err == nil {
		prepare(fh)
	}
	return fh, err
}

// finish creates empty files, which no piece covers.
func (s *Storage) finish() error {
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for i := range s.info.Files {
		if f := &s.info.Files[i]; f.Length == 0 && !f.Pad && !(i < len(s.skip) && s.skip[i]) {
			fh, err := s.create(root, f)
			if err != nil {
				return err
			}
			fh.Close()
		}
	}
	return nil
}

func (s *Storage) read(off int64, b []byte) error {
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return s.each(off, b, func(i int, f *File, fo int64, part []byte) error {
		if f.Pad {
			clear(part)
			return nil
		}
		var fh *os.File
		var err error
		if s.aside(root, i) {
			fo += f.Offset
			fh, err = os.Open(s.parts)
		} else {
			fh, err = root.Open(s.rel(f))
		}
		if err != nil {
			return err
		}
		defer fh.Close()
		_, err = fh.ReadAt(part, fo)
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return err
	})
}

func (s *Storage) exists() bool { _, err := os.Lstat(s.top()); return err == nil }

// intact reports whether every file the bitfield claims data for is present and long enough.
func (s *Storage) intact(have []bool) bool {
	for i := range s.info.Files {
		f := &s.info.Files[i]
		if f.Pad || f.Length == 0 || i < len(s.skip) && s.skip[i] {
			continue
		}
		need := int64(-1)
		for p := (f.Offset + f.Length - 1) / s.info.PieceLen; p >= f.Offset/s.info.PieceLen; p-- {
			if have[p] {
				need = min(f.Length, (p+1)*s.info.PieceLen-f.Offset)
				break
			}
		}
		if need < 0 {
			continue
		}
		st, err := os.Stat(filepath.Join(s.dir, s.rel(f)))
		if err != nil || st.Size() < need {
			return false
		}
	}
	return true
}

// unique picks a top-level name that doesn't clash with anything on disk.
func (s *Storage) unique(taken func(string) bool) {
	base, ext := s.name, ""
	if !s.info.Multi {
		ext = filepath.Ext(base)
		base = strings.TrimSuffix(base, ext)
	}
	for i := 2; s.exists() || taken(s.top()); i++ {
		s.name = fmt.Sprintf("%s %d%s", base, i, ext)
	}
}
