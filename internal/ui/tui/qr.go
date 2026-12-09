package tui

import (
	"errors"
	"strings"
)

// An in-house QR code encoder, for the approval link (not a dependency:
// docs/site/contributing/dependencies.md): byte mode, versions
// 1–10, error correction level L. About what a sign-in link needs (a Headscale register link
// with its node key is ~100 bytes: version 5), and small enough to check by hand against the
// standard (ISO/IEC 18004) and against a known encoder's output (qr_test.go).

// QR is a code's modules: true is dark. Size is 17+4·version.
type QR struct {
	Version int
	Mask    int
	Modules [][]bool
}

// ErrTooLong is a text over version 10's capacity (271 bytes at level L).
var ErrTooLong = errors.New("qr: too long for version 10")

// level L, per version: data codewords per block (group 1, group 2), blocks per group, EC
// codewords per block
var qrBlocks = [11]struct{ d1, n1, d2, n2, ec int }{
	{}, {19, 1, 0, 0, 7}, {34, 1, 0, 0, 10}, {55, 1, 0, 0, 15}, {80, 1, 0, 0, 20}, {108, 1, 0, 0, 26},
	{68, 2, 0, 0, 18}, {78, 2, 0, 0, 20}, {97, 2, 0, 0, 24}, {116, 2, 0, 0, 30}, {68, 2, 69, 2, 18},
}

var qrAlign = [11][]int{nil, nil, {6, 18}, {6, 22}, {6, 26}, {6, 30}, {6, 34}, {6, 22, 38}, {6, 24, 42}, {6, 26, 46}, {6, 28, 50}}

func qrDataCodewords(v int) int { b := qrBlocks[v]; return b.d1*b.n1 + b.d2*b.n2 }

// EncodeQR encodes data in the smallest version that holds it, with the mask the standard's
// penalty rules pick. mask -1 lets it choose; 0–7 forces one (tests).
func EncodeQR(data []byte, mask int) (*QR, error) {
	for v := 1; v <= 10; v++ {
		countBits := 8
		if v >= 10 {
			countBits = 16
		}
		if 4+countBits+8*len(data) <= 8*qrDataCodewords(v) {
			return encodeVersion(data, v, countBits, mask), nil
		}
	}
	return nil, ErrTooLong
}

type bitBuf struct{ bits []bool }

func (b *bitBuf) put(v, n int) {
	for i := n - 1; i >= 0; i-- {
		b.bits = append(b.bits, v>>i&1 == 1)
	}
}

func encodeVersion(data []byte, v, countBits, mask int) *QR {
	// the data: mode (byte), count, bytes, terminator, padding
	capBits := 8 * qrDataCodewords(v)
	var b bitBuf
	b.put(0b0100, 4)
	b.put(len(data), countBits)
	for _, c := range data {
		b.put(int(c), 8)
	}
	b.put(0, min(4, capBits-len(b.bits)))
	for len(b.bits)%8 != 0 {
		b.bits = append(b.bits, false)
	}
	cw := make([]byte, 0, capBits/8)
	for i := 0; i < len(b.bits); i += 8 {
		var x byte
		for j := range 8 {
			if b.bits[i+j] {
				x |= 1 << (7 - j)
			}
		}
		cw = append(cw, x)
	}
	for pad := byte(0xEC); len(cw) < capBits/8; pad ^= 0xEC ^ 0x11 {
		cw = append(cw, pad)
	}

	// blocks, their error correction, interleaved
	bl := qrBlocks[v]
	var blocks, ecs [][]byte
	off := 0
	for g, n := range []int{bl.n1, bl.n2} {
		d := bl.d1
		if g == 1 {
			d = bl.d2
		}
		for range n {
			blk := cw[off : off+d]
			off += d
			blocks = append(blocks, blk)
			ecs = append(ecs, rsRemainder(blk, bl.ec))
		}
	}
	var out []byte
	for i := 0; i < max(bl.d1, bl.d2); i++ {
		for _, blk := range blocks {
			if i < len(blk) {
				out = append(out, blk[i])
			}
		}
	}
	for i := range bl.ec {
		for _, e := range ecs {
			out = append(out, e[i])
		}
	}

	q := newMatrix(v)
	q.placeData(out)
	if mask < 0 {
		best, bestScore := 0, -1
		for m := range 8 {
			c := q.clone()
			c.applyMask(m)
			c.drawFormat(m)
			if s := c.penalty(); bestScore < 0 || s < bestScore {
				best, bestScore = m, s
			}
		}
		mask = best
	}
	q.applyMask(mask)
	q.drawFormat(mask)
	return &QR{Version: v, Mask: mask, Modules: q.dark}
}

// ---- Reed–Solomon over GF(256), x^8+x^4+x^3+x^2+1 ----

var gfExp, gfLog = func() ([512]byte, [256]byte) {
	var exp [512]byte
	var log [256]byte
	x := 1
	for i := range 255 {
		exp[i] = byte(x)
		log[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11D
		}
	}
	for i := 255; i < 512; i++ {
		exp[i] = exp[i-255]
	}
	return exp, log
}()

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[int(gfLog[a])+int(gfLog[b])]
}

// rsRemainder is data's n error correction codewords: the generator is ∏(x − α^i), i < n.
func rsRemainder(data []byte, n int) []byte {
	gen := []byte{1}
	for i := range n {
		next := make([]byte, len(gen)+1)
		for j, c := range gen {
			next[j] ^= c
			next[j+1] ^= gfMul(c, gfExp[i])
		}
		gen = next
	}
	rem := make([]byte, n)
	for _, d := range data {
		f := d ^ rem[0]
		copy(rem, rem[1:])
		rem[n-1] = 0
		for j := range n {
			rem[j] ^= gfMul(gen[j+1], f)
		}
	}
	return rem
}

// ---- the matrix ----

type matrix struct {
	v        int
	n        int
	dark     [][]bool
	function [][]bool // finder, timing, alignment, format and version areas: never data, never masked
}

func newMatrix(v int) *matrix {
	n := 17 + 4*v
	m := &matrix{v: v, n: n, dark: grid(n), function: grid(n)}
	for _, p := range [][2]int{{0, 0}, {n - 7, 0}, {0, n - 7}} {
		m.finder(p[0], p[1])
	}
	for i := 8; i < n-8; i++ { // timing
		m.set(6, i, i%2 == 0)
		m.set(i, 6, i%2 == 0)
	}
	al := qrAlign[v]
	for _, r := range al {
		for _, c := range al {
			if (r == 6 && c == 6) || (r == 6 && c == n-7) || (r == n-7 && c == 6) {
				continue // (on a finder)
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					m.set(r+dy, c+dx, max(abs(dx), abs(dy)) != 1)
				}
			}
		}
	}
	m.drawFormat(0) // (reserves the areas; drawn again with the real mask)
	if v >= 7 {
		bits := v << 12
		rem := v << 12
		for i := 17; i >= 12; i-- {
			if rem>>i&1 == 1 {
				rem ^= 0x1F25 << (i - 12)
			}
		}
		bits |= rem
		for i := range 18 {
			d := bits>>i&1 == 1
			a, b := n-11+i%3, i/3
			m.set(a, b, d)
			m.set(b, a, d)
		}
	}
	return m
}

func grid(n int) [][]bool {
	g := make([][]bool, n)
	for i := range g {
		g[i] = make([]bool, n)
	}
	return g
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func (m *matrix) set(r, c int, d bool) {
	m.dark[r][c] = d
	m.function[r][c] = true
}

func (m *matrix) finder(r0, c0 int) {
	for dy := -1; dy <= 7; dy++ {
		for dx := -1; dx <= 7; dx++ {
			r, c := r0+dy, c0+dx
			if r < 0 || c < 0 || r >= m.n || c >= m.n {
				continue
			}
			d := dy >= 0 && dy <= 6 && dx >= 0 && dx <= 6 &&
				(dy == 0 || dy == 6 || dx == 0 || dx == 6 || (dy >= 2 && dy <= 4 && dx >= 2 && dx <= 4))
			m.set(r, c, d)
		}
	}
}

// drawFormat writes level L's format bits for mask (both copies) and the dark module.
func (m *matrix) drawFormat(mask int) {
	data := 0b01<<3 | mask // level L is 01
	rem := data << 10
	for i := 14; i >= 10; i-- {
		if rem>>i&1 == 1 {
			rem ^= 0x537 << (i - 10)
		}
	}
	bits := (data<<10 | rem) ^ 0x5412
	n := m.n
	bit := func(i int) bool { return bits>>i&1 == 1 }
	for i := 0; i <= 5; i++ {
		m.set(i, 8, bit(i))
	}
	m.set(7, 8, bit(6))
	m.set(8, 8, bit(7))
	m.set(8, 7, bit(8))
	for i := 9; i < 15; i++ {
		m.set(8, 14-i, bit(i))
	}
	for i := range 8 {
		m.set(8, n-1-i, bit(i))
	}
	for i := 8; i < 15; i++ {
		m.set(n-15+i, 8, bit(i))
	}
	m.set(n-8, 8, true) // the dark module
}

// placeData fills the data modules in the standard's zigzag, two columns at a time from the
// bottom right, skipping the vertical timing column.
func (m *matrix) placeData(cw []byte) {
	i, total := 0, len(cw)*8
	up := true
	for right := m.n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for k := range m.n {
			r := k
			if up {
				r = m.n - 1 - k
			}
			for _, c := range []int{right, right - 1} {
				if m.function[r][c] {
					continue
				}
				if i < total {
					m.dark[r][c] = cw[i/8]>>(7-i%8)&1 == 1
				}
				i++
			}
		}
		up = !up
	}
}

func maskBit(mask, r, c int) bool {
	switch mask {
	case 0:
		return (r+c)%2 == 0
	case 1:
		return r%2 == 0
	case 2:
		return c%3 == 0
	case 3:
		return (r+c)%3 == 0
	case 4:
		return (r/2+c/3)%2 == 0
	case 5:
		return r*c%2+r*c%3 == 0
	case 6:
		return (r*c%2+r*c%3)%2 == 0
	default:
		return ((r+c)%2+r*c%3)%2 == 0
	}
}

func (m *matrix) applyMask(mask int) {
	for r := range m.n {
		for c := range m.n {
			if !m.function[r][c] && maskBit(mask, r, c) {
				m.dark[r][c] = !m.dark[r][c]
			}
		}
	}
}

func (m *matrix) clone() *matrix {
	c := &matrix{v: m.v, n: m.n, dark: grid(m.n), function: m.function}
	for r := range m.n {
		copy(c.dark[r], m.dark[r])
	}
	return c
}

// penalty is the standard's four rules (lower is better).
func (m *matrix) penalty() int {
	n, d := m.n, m.dark
	score := 0
	at := func(r, c int, vertical bool) bool {
		if vertical {
			return d[c][r]
		}
		return d[r][c]
	}
	for _, vert := range []bool{false, true} {
		for r := range n {
			run := 1
			for c := 1; c < n; c++ { // rule 1: runs of five or more
				if at(r, c, vert) == at(r, c-1, vert) {
					run++
					if run == 5 {
						score += 3
					} else if run > 5 {
						score++
					}
				} else {
					run = 1
				}
			}
			for c := 0; c+10 < n+0 && c <= n-11; c++ { // rule 3: finder-like 1011101 with 4 light on a side
				p := [11]bool{}
				for k := range 11 {
					p[k] = at(r, c+k, vert)
				}
				a := p == [11]bool{true, false, true, true, true, false, true, false, false, false, false}
				b := p == [11]bool{false, false, false, false, true, false, true, true, true, false, true}
				if a || b {
					score += 40
				}
			}
		}
	}
	for r := 0; r < n-1; r++ { // rule 2: 2×2 blocks
		for c := 0; c < n-1; c++ {
			v := d[r][c]
			if d[r][c+1] == v && d[r+1][c] == v && d[r+1][c+1] == v {
				score += 3
			}
		}
	}
	darkCount := 0 // rule 4: balance
	for r := range n {
		for c := range n {
			if d[r][c] {
				darkCount++
			}
		}
	}
	pct := darkCount * 100 / (n * n)
	k := abs(pct-50) / 5
	score += 10 * k
	return score
}

// HalfBlocks draws the code two module rows per text line, with a quiet zone of quiet modules
// around it. lightOnDark: the terminal draws text light on dark, so the light modules are the
// drawn ones (a scanner reads the code dark on light either way).
func (q *QR) HalfBlocks(quiet int, lightOnDark bool) []string {
	n := len(q.Modules)
	size := n + 2*quiet
	// drawn reports whether module (r, c) of the code with its quiet zone is drawn as ink
	drawn := func(r, c int) bool {
		r, c = r-quiet, c-quiet
		dark := r >= 0 && c >= 0 && r < n && c < n && q.Modules[r][c]
		if lightOnDark {
			return !dark
		}
		return dark
	}
	var lines []string
	for r := 0; r < size; r += 2 {
		var b strings.Builder
		for c := range size {
			top := drawn(r, c)
			bottom := r+1 < size && drawn(r+1, c)
			if r+1 >= size {
				bottom = lightOnDark // (below the code: the background, as the quiet zone)
			}
			switch {
			case top && bottom:
				b.WriteRune('█')
			case top:
				b.WriteRune('▀')
			case bottom:
				b.WriteRune('▄')
			default:
				b.WriteRune(' ')
			}
		}
		lines = append(lines, b.String())
	}
	return lines
}
