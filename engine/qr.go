package main

import "errors"

// A small QR code maker: text of up to 106 bytes, medium error correction.

type qrSize struct{ data, ec, blocks, align int }

var qrSizes = []qrSize{{16, 10, 1, 0}, {28, 16, 1, 18}, {44, 26, 1, 22}, {64, 18, 2, 26}, {86, 24, 2, 30}, {108, 16, 4, 34}}

func gfMul(a, b byte) (r byte) {
	for ; b > 0; b >>= 1 {
		if b&1 != 0 {
			r ^= a
		}
		if a&0x80 != 0 {
			a = a<<1 ^ 0x1d
		} else {
			a <<= 1
		}
	}
	return
}

func rsCheck(data []byte, n int) []byte {
	g := make([]byte, n) // the generator, without its leading 1
	g[n-1] = 1
	for i, x := 0, byte(1); i < n; i, x = i+1, gfMul(x, 2) {
		for j := range g {
			g[j] = gfMul(g[j], x)
			if j+1 < n {
				g[j] ^= g[j+1]
			}
		}
	}
	r := make([]byte, n)
	for _, d := range data {
		f := d ^ r[0]
		copy(r, r[1:])
		r[n-1] = 0
		for i := range r {
			r[i] ^= gfMul(g[i], f)
		}
	}
	return r
}

// qrCode returns rows of 0s and 1s.
func qrCode(s string) ([]string, error) {
	v := 0
	for v < len(qrSizes) && len(s)+2 > qrSizes[v].data {
		v++
	}
	if v == len(qrSizes) {
		return nil, errors.New("too long")
	}
	q := qrSizes[v]
	// mode 4 (bytes), an 8-bit length, the text, then padding
	b := []byte{0x40 | byte(len(s)>>4), byte(len(s) << 4)}
	for i := range len(s) {
		b[len(b)-1] |= s[i] >> 4
		b = append(b, s[i]<<4)
	}
	for p := byte(0xec); len(b) < q.data; p ^= 0xec ^ 0x11 {
		b = append(b, p)
	}
	per := q.data / q.blocks
	var out []byte
	var ecs [][]byte
	for i := range q.blocks {
		ecs = append(ecs, rsCheck(b[i*per:(i+1)*per], q.ec))
	}
	for i := range per {
		for k := range q.blocks {
			out = append(out, b[k*per+i])
		}
	}
	for i := range q.ec {
		for k := range q.blocks {
			out = append(out, ecs[k][i])
		}
	}
	n := 21 + 4*v
	m, fixed := make([][]bool, n), make([][]bool, n)
	for i := range m {
		m[i], fixed[i] = make([]bool, n), make([]bool, n)
	}
	set := func(x, y int, on bool) {
		if x >= 0 && y >= 0 && x < n && y < n {
			m[y][x], fixed[y][x] = on, true
		}
	}
	for i := range n {
		set(6, i, i%2 == 0)
		set(i, 6, i%2 == 0)
	}
	abs := func(a int) int { return max(a, -a) }
	for _, c := range [][2]int{{3, 3}, {n - 4, 3}, {3, n - 4}} {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				d := max(abs(dx), abs(dy))
				set(c[0]+dx, c[1]+dy, d != 2 && d != 4)
			}
		}
	}
	if q.align > 0 {
		for dy := -2; dy <= 2; dy++ {
			for dx := -2; dx <= 2; dx++ {
				set(q.align+dx, q.align+dy, max(abs(dx), abs(dy)) != 1)
			}
		}
	}
	format := func(mask int) {
		d := mask // medium correction is 00
		r := d
		for range 10 {
			r = r<<1 ^ (r>>9)*0x537
		}
		f := (d<<10 | r) ^ 0x5412
		bit := func(i int) bool { return f>>i&1 != 0 }
		for i := range 6 {
			set(8, i, bit(i))
		}
		set(8, 7, bit(6))
		set(8, 8, bit(7))
		set(7, 8, bit(8))
		for i := 9; i < 15; i++ {
			set(14-i, 8, bit(i))
		}
		for i := range 8 {
			set(n-1-i, 8, bit(i))
		}
		for i := 8; i < 15; i++ {
			set(8, n-15+i, bit(i))
		}
		set(8, n-8, true)
	}
	format(0)
	i := 0
	for right := n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for k := range n {
			for j := range 2 {
				x, y := right-j, k
				if (right+1)&2 == 0 {
					y = n - 1 - k
				}
				if !fixed[y][x] && i < len(out)*8 {
					m[y][x] = out[i/8]>>(7-i%8)&1 != 0
					i++
				}
			}
		}
	}
	masks := []func(x, y int) bool{
		func(x, y int) bool { return (x+y)%2 == 0 }, func(x, y int) bool { return y%2 == 0 },
		func(x, y int) bool { return x%3 == 0 }, func(x, y int) bool { return (x+y)%3 == 0 },
		func(x, y int) bool { return (x/3+y/2)%2 == 0 }, func(x, y int) bool { return x*y%2+x*y%3 == 0 },
		func(x, y int) bool { return (x*y%2+x*y%3)%2 == 0 }, func(x, y int) bool { return ((x+y)%2+x*y%3)%2 == 0 }}
	flip := func(k int) {
		for y := range n {
			for x := range n {
				if !fixed[y][x] && masks[k](x, y) {
					m[y][x] = !m[y][x]
				}
			}
		}
	}
	score := func() (s int) { // long runs and solid squares are hard to scan
		for y := range n {
			for x := range n {
				if x > 0 && y > 0 && m[y][x] == m[y-1][x] && m[y][x] == m[y][x-1] && m[y][x] == m[y-1][x-1] {
					s += 3
				}
				for _, d := range [][2]int{{1, 0}, {0, 1}} {
					run := 0
					for a, b := x, y; a < n && b < n && m[b][a] == m[y][x]; a, b = a+d[0], b+d[1] {
						run++
					}
					if run == 5 {
						s += 3
					}
				}
			}
		}
		return
	}
	best, low := 0, 1<<30
	for k := range masks {
		flip(k)
		format(k)
		if s := score(); s < low {
			best, low = k, s
		}
		flip(k)
	}
	flip(best)
	format(best)
	rows := make([]string, n)
	for y := range n {
		r := make([]byte, n)
		for x := range n {
			r[x] = '0'
			if m[y][x] {
				r[x] = '1'
			}
		}
		rows[y] = string(r)
	}
	return rows, nil
}
