package web

import (
	"strings"
	"testing"
)

// A QR code that cannot be scanned is worse than no QR code: the user stands
// there pointing a phone at it. This test pins the properties a decoder needs.
func TestQRMatrixStructure(t *testing.T) {
	m, err := QRMatrix("http://192.168.3.148:8443/j/ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	if err != nil {
		t.Fatal(err)
	}
	if len(m) == 0 || len(m) != len(m[0]) {
		t.Fatalf("matrix is not square: %d x %d", len(m), len(m[0]))
	}
	// A quiet zone of 4 modules must surround the symbols; without it many
	// scanners cannot find the code at all.
	const quiet = 4
	for y := 0; y < quiet; y++ {
		for x := range m[0] {
			if m[y][x] {
				t.Fatalf("quiet zone row %d is not light", y)
			}
			if m[len(m)-1-y][x] {
				t.Fatalf("quiet zone row %d is not light", len(m)-1-y)
			}
		}
	}
	for x := 0; x < quiet; x++ {
		for y := range m {
			if m[y][x] || m[y][len(m)-1-x] {
				t.Fatalf("quiet zone column %d is not light", x)
			}
		}
	}
	// The three finder patterns: a 7x7 ring with a 3x3 core, at three corners.
	checkFinder := func(ox, oy int) {
		for dy := 0; dy < 7; dy++ {
			for dx := 0; dx < 7; dx++ {
				edge := dx == 0 || dx == 6 || dy == 0 || dy == 6
				core := dx >= 2 && dx <= 4 && dy >= 2 && dy <= 4
				if m[oy+dy][ox+dx] != (edge || core) {
					t.Fatalf("finder at %d,%d is malformed at +%d+%d", ox, oy, dx, dy)
				}
			}
		}
	}
	checkFinder(quiet, quiet)
	checkFinder(len(m)-quiet-7, quiet)
	checkFinder(quiet, len(m)-quiet-7)
}

// QRASCII must produce two characters per module so the printed code is square.
func TestQRASCIIShape(t *testing.T) {
	m, err := QRMatrix("http://example/j/x")
	if err != nil {
		t.Fatal(err)
	}
	out := QRASCII(m)
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != len(m) {
		t.Fatalf("%d lines for %d rows", len(lines), len(m))
	}
	// Count runes, not bytes: the dark module is a multi-byte block character.
	if got := len([]rune(lines[0])); got != len(m[0])*2 {
		t.Fatalf("first line has %d runes, want %d", got, len(m[0])*2)
	}
}

// An absurdly long payload must be refused rather than truncated: a truncated URL
// scans cleanly and then fails to connect, which is the worst outcome.
func TestQROverflow(t *testing.T) {
	long := strings.Repeat("x", 8000)
	if _, err := QRMatrix(long); err == nil {
		t.Fatal("accepted an 8000-byte payload")
	}
}

// The exact URL the CLI prints must fit.
func TestQRRealisticURL(t *testing.T) {
	url := "https://192.168.3.100:8443/j/UBFAZIVHR6A2J4RG6AT67GDDHVWNJRDVJGBQAEFSLJVP7AH3L72A?fp=bfbda63b2093611c"
	m, err := QRMatrix(url)
	if err != nil {
		t.Fatalf("the real URL does not fit: %v", err)
	}
	if len(m) < 21 {
		t.Fatalf("matrix is only %d modules", len(m))
	}
	t.Logf("%d-char URL encodes to a %dx%d matrix", len(url), len(m), len(m))
}
