package web

import (
	"github.com/skip2/go-qrcode"
)

// qr renders a QR code for a URL a phone is expected to scan.
//
// This used to be a hand-written encoder. It was removed for a concrete reason:
// it produced a matrix that looked correct — right size, finder patterns in place,
// plausible data region — and no decoder could read it. Two rounds of fixing
// (wrong Reed-Solomon parameters, then a terminator that inserted an extra zero
// byte) still left 484 of 1089 modules wrong against a reference implementation.
//
// A QR code is not a debugging aid; it is the only way the phone gets the URL. A
// dependency that is correct beats a hand-written one that is merely plausible.
// The library is ~2k lines of pure Go with no transitive dependencies, which is a
// smaller commitment than the debugging time the bug already cost.
const qrLevel = qrcode.Medium

// QRMatrix returns the module grid, true = dark.
func QRMatrix(text string) ([][]bool, error) {
	q, err := qrcode.New(text, qrLevel)
	if err != nil {
		return nil, err
	}
	q.DisableBorder = false
	raw := q.Bitmap()
	n := len(raw)
	out := make([][]bool, n)
	for y := 0; y < n; y++ {
		out[y] = make([]bool, n)
		for x := 0; x < n; x++ {
			out[y][x] = raw[y][x]
		}
	}
	return out, nil
}

// QRASCII renders the matrix with two characters per module.
//
// Two, not one: a terminal cell is about twice as tall as it is wide, and a
// one-character-per-module code comes out tall and thin, which many scanners
// refuse.
func QRASCII(m [][]bool) string {
	var b []byte
	for _, row := range m {
		for _, dark := range row {
			if dark {
				b = append(b, "\u2588\u2588"...)
			} else {
				b = append(b, ' ', ' ')
			}
		}
		b = append(b, '\n')
	}
	return string(b)
}

// QRTerminal returns a scannable string for printing on a console.
func QRTerminal(text string) (string, error) {
	m, err := QRMatrix(text)
	if err != nil {
		return "", err
	}
	return QRASCII(m), nil
}
