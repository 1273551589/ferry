package web

import (
	"errors"
	"strings"
)

// qr renders a byte-mode QR code at a fixed version and error-correction level.
//
// This is a deliberately small implementation: byte mode only, one version
// chosen to fit a URL, level M error correction. A full QR library would be
// several thousand lines for reed-solomon across all versions; the URL we encode
// is under 120 characters, so one version is enough. If the payload ever grows
// past that, this returns an error rather than emitting a code that will not
// scan.
//
// Version 6, level M: 41x41 modules, 106 bytes of data capacity.
const (
	qrVersion = 6
	qrSize    = qrVersion*4 + 17 // 41
	qrDataCW  = 106
	qrECCW    = 38 // level M for version 6
)

// qrEncode returns a boolean matrix, true = dark.
func qrEncode(text string) ([][]bool, error) {
	if len(text) > qrDataCW-3 {
		return nil, errors.New("payload too long for the built-in QR encoder")
	}
	data := make([]byte, 0, qrDataCW)
	// Byte mode, character count is 8 bits for version 6.
	data = append(data, 0x4)
	data = append(data, byte(len(text)))
	data = append(data, []byte(text)...)
	// Terminator, then pad to a byte boundary.
	data = append(data, 0)
	for len(data)%2 != 0 {
		data = append(data, 0)
	}
	// Pad with the standard alternating bytes until full.
	for i := 0; len(data) < qrDataCW; i++ {
		if i%2 == 0 {
			data = append(data, 0xEC)
		} else {
			data = append(data, 0x11)
		}
	}
	data = data[:qrDataCW]

	codewords := append([]byte(nil), data...)
	g := rsGenerator(qrECCW)
	ec := rsEncode(codewords, g)
	codewords = append(codewords, ec...)

	m := newMatrix(qrSize)
	m.drawFinder(0, 0)
	m.drawFinder(qrSize-7, 0)
	m.drawFinder(0, qrSize-7)
	m.drawTiming()
	m.drawAlignment(34, 34)
	m.reserveFormat()
	m.placeData(codewords)
	m.drawFormat(0) // level M, mask 0
	m.applyMask(0)
	return m.grid, nil
}

type matrix struct {
	n     int
	grid  [][]bool
	func_ [][]bool // true where a function pattern lives
}

func newMatrix(n int) *matrix {
	m := &matrix{n: n, grid: make([][]bool, n), func_: make([][]bool, n)}
	for i := range m.grid {
		m.grid[i] = make([]bool, n)
		m.func_[i] = make([]bool, n)
	}
	return m
}

func (m *matrix) set(x, y int, dark bool) {
	if x < 0 || y < 0 || x >= m.n || y >= m.n {
		return
	}
	m.grid[y][x] = dark
	m.func_[y][x] = true
}

// drawFinder places the 7x7 position marker plus its separator.
func (m *matrix) drawFinder(x, y int) {
	for dy := -1; dy <= 7; dy++ {
		for dx := -1; dx <= 7; dx++ {
			px, py := x+dx, y+dy
			if px < 0 || py < 0 || px >= m.n || py >= m.n {
				continue
			}
			in := dx >= 0 && dx <= 6 && dy >= 0 && dy <= 6
			dark := false
			if in {
				edge := dx == 0 || dx == 6 || dy == 0 || dy == 6
				core := dx >= 2 && dx <= 4 && dy >= 2 && dy <= 4
				dark = edge || core
			}
			m.set(px, py, dark)
		}
	}
}

func (m *matrix) drawTiming() {
	for i := 8; i < m.n-8; i++ {
		dark := i%2 == 0
		m.set(i, 6, dark)
		m.set(6, i, dark)
	}
}

func (m *matrix) drawAlignment(cx, cy int) {
	for dy := -2; dy <= 2; dy++ {
		for dx := -2; dx <= 2; dx++ {
			edge := dx == -2 || dx == 2 || dy == -2 || dy == 2
			core := dx == 0 && dy == 0
			m.set(cx+dx, cy+dy, edge || core)
		}
	}
}

// reserveFormat marks the format-information area as function modules so data
// placement skips it.
func (m *matrix) reserveFormat() {
	for i := 0; i < 9; i++ {
		m.func_[8][i] = true
		m.func_[i][8] = true
	}
	for i := 0; i < 8; i++ {
		m.func_[8][m.n-1-i] = true
		m.func_[m.n-1-i][8] = true
	}
	m.func_[m.n-8][8] = true
}

// placeData walks the zigzag and fills modules from the codeword bits.
func (m *matrix) placeData(codewords []byte) {
	bit := func(i int) bool {
		if i/8 >= len(codewords) {
			return false
		}
		return codewords[i/8]&(1<<uint(7-i%8)) != 0
	}
	idx := 0
	for right := m.n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < m.n; vert++ {
			for j := 0; j < 2; j++ {
				x := right - j
				upward := ((right+1)/2)%2 == 0
				y := vert
				if upward {
					y = m.n - 1 - vert
				}
				if m.func_[y][x] {
					continue
				}
				m.grid[y][x] = bit(idx)
				idx++
			}
		}
	}
}

// drawFormat writes the format bits for level M and the given mask.
func (m *matrix) drawFormat(mask int) {
	// Level M is 0b00.
	format := (0 << 3) | mask
	rem := format
	for i := 0; i < 10; i++ {
		rem = (rem << 1) ^ ((rem >> 9) * 0x537)
	}
	bits := ((format << 10) | rem) ^ 0x5412
	get := func(i int) bool { return bits&(1<<uint(i)) != 0 }
	// Copy one: around the top-left finder.
	for i := 0; i <= 5; i++ {
		m.grid[8][i] = get(i)
	}
	m.grid[8][7] = get(6)
	m.grid[8][8] = get(7)
	m.grid[7][8] = get(8)
	for i := 9; i < 15; i++ {
		m.grid[14-i][8] = get(i)
	}
	// Copy two: split between the other two finders.
	for i := 0; i < 8; i++ {
		m.grid[m.n-1-i][8] = get(i)
	}
	for i := 8; i < 15; i++ {
		m.grid[8][m.n-15+i] = get(i)
	}
	m.grid[m.n-8][8] = true // dark module
}

// applyMask XORs the data area with mask pattern 0: (x+y) even.
func (m *matrix) applyMask(mask int) {
	if mask != 0 {
		return
	}
	for y := 0; y < m.n; y++ {
		for x := 0; x < m.n; x++ {
			if m.func_[y][x] {
				continue
			}
			if (x+y)%2 == 0 {
				m.grid[y][x] = !m.grid[y][x]
			}
		}
	}
}

// ---- Reed-Solomon over GF(256), as required by QR ----

func gfMul(a, b byte) byte {
	var p byte
	for i := 0; i < 8; i++ {
		if b&1 != 0 {
			p ^= a
		}
		hi := a & 0x80
		a <<= 1
		if hi != 0 {
			a ^= 0x1D
		}
		b >>= 1
	}
	return p
}

// rsGenerator builds the generator polynomial of the given degree.
func rsGenerator(degree int) []byte {
	g := make([]byte, degree)
	g[degree-1] = 1
	root := byte(1)
	for i := 0; i < degree; i++ {
		for j := 0; j < degree; j++ {
			g[j] = gfMul(g[j], root)
			if j+1 < degree {
				g[j] ^= g[j+1]
			}
		}
		root = gfMul(root, 2)
	}
	return g
}

// rsEncode computes the error correction codewords.
func rsEncode(data, gen []byte) []byte {
	res := make([]byte, len(gen))
	for _, b := range data {
		factor := b ^ res[0]
		copy(res, res[1:])
		res[len(res)-1] = 0
		for i := range res {
			res[i] ^= gfMul(gen[i], factor)
		}
	}
	return res
}

// qrASCII renders the matrix as text for a terminal, using block characters.
// A QR code in a terminal is a compromise — it needs a dark background and a
// fixed-width font — but it works when there is no other display.
func qrASCII(m [][]bool) string {
	var b strings.Builder
	// Each row of modules becomes two rows of half-blocks so the code is square.
	for _, row := range m {
		for _, dark := range row {
			if dark {
				b.WriteString("██")
			} else {
				b.WriteString("  ")
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// QRMatrix and QRASCII are the exported entry points the CLI uses.
func QRMatrix(text string) ([][]bool, error) { return qrEncode(text) }
func QRASCII(m [][]bool) string              { return qrASCII(m) }
