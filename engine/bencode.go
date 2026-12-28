package main

import (
	"bytes"
	"errors"
	"sort"
	"strconv"
)

var errBencode = errors.New("invalid bencoded data")

type bdec struct {
	b       []byte
	i       int
	rawInfo []byte // raw bytes of the top-level "info" value
}

// bdecode parses one value and returns it with the number of bytes consumed.
func bdecode(b []byte) (any, int, []byte, error) {
	d := &bdec{b: b}
	v, err := d.val(0)
	return v, d.i, d.rawInfo, err
}

func (d *bdec) val(depth int) (any, error) {
	if depth > 64 || d.i >= len(d.b) {
		return nil, errBencode
	}
	switch c := d.b[d.i]; {
	case c == 'i':
		e := bytes.IndexByte(d.b[d.i:], 'e')
		if e < 2 || e > 22 {
			return nil, errBencode
		}
		n, err := strconv.ParseInt(string(d.b[d.i+1:d.i+e]), 10, 64)
		d.i += e + 1
		return n, err
	case c == 'l':
		d.i++
		l := []any{}
		for d.i < len(d.b) && d.b[d.i] != 'e' {
			v, err := d.val(depth + 1)
			if err != nil {
				return nil, err
			}
			l = append(l, v)
		}
		if d.i >= len(d.b) {
			return nil, errBencode
		}
		d.i++
		return l, nil
	case c == 'd':
		d.i++
		m := map[string]any{}
		for d.i < len(d.b) && d.b[d.i] != 'e' {
			k, err := d.str()
			if err != nil {
				return nil, err
			}
			start := d.i
			v, err := d.val(depth + 1)
			if err != nil {
				return nil, err
			}
			if depth == 0 && k == "info" {
				d.rawInfo = d.b[start:d.i]
			}
			m[k] = v
		}
		if d.i >= len(d.b) {
			return nil, errBencode
		}
		d.i++
		return m, nil
	case c >= '0' && c <= '9':
		return d.str()
	}
	return nil, errBencode
}

func (d *bdec) str() (string, error) {
	n, s := 0, d.i
	for d.i < len(d.b) && d.b[d.i] >= '0' && d.b[d.i] <= '9' {
		n = n*10 + int(d.b[d.i]-'0')
		d.i++
		if n > len(d.b) {
			return "", errBencode
		}
	}
	if d.i == s || d.i >= len(d.b) || d.b[d.i] != ':' || d.i+1+n > len(d.b) {
		return "", errBencode
	}
	d.i++
	v := string(d.b[d.i : d.i+n])
	d.i += n
	return v, nil
}

func bencode(v any) []byte {
	var w bytes.Buffer
	benc(&w, v)
	return w.Bytes()
}

type raw []byte

func benc(w *bytes.Buffer, v any) {
	switch x := v.(type) {
	case raw:
		w.Write(x)
	case int:
		w.WriteString("i" + strconv.Itoa(x) + "e")
	case int64:
		w.WriteString("i" + strconv.FormatInt(x, 10) + "e")
	case string:
		w.WriteString(strconv.Itoa(len(x)) + ":" + x)
	case []byte:
		w.WriteString(strconv.Itoa(len(x)) + ":")
		w.Write(x)
	case []any:
		w.WriteByte('l')
		for _, e := range x {
			benc(w, e)
		}
		w.WriteByte('e')
	case map[string]any:
		ks := make([]string, 0, len(x))
		for k := range x {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		w.WriteByte('d')
		for _, k := range ks {
			benc(w, k)
			benc(w, x[k])
		}
		w.WriteByte('e')
	default:
		panic("bencode: unsupported type")
	}
}

func bstr(m map[string]any, k string) string { s, _ := m[k].(string); return s }
func bint(m map[string]any, k string) int64  { n, _ := m[k].(int64); return n }
func bmap(m map[string]any, k string) map[string]any {
	x, _ := m[k].(map[string]any)
	return x
}
