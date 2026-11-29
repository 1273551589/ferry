package proto

import (
	"errors"
	"github.com/sleep/ferry/internal/errs"
	"testing"
)

func TestLengthBomb(t *testing.T) {
	var f Frame
	if err := f.UnmarshalBinary([]byte{0x15, 255, 255, 255, 255}); !errors.Is(err, errs.ErrFrame) {
		t.Fatalf("got %v", err)
	}
}

func TestMalformed(t *testing.T) {
	for n := 0; n < 20; n++ {
		t.Run(string(rune('A'+n)), func(t *testing.T) {
			var f Frame
			b := append([]byte{byte(HelloType), 0, 0, 0, byte(n)}, make([]byte, n)...)
			if err := f.UnmarshalBinary(b); !errors.Is(err, errs.ErrFrame) {
				t.Fatalf("got %v", err)
			}
		})
	}
}
