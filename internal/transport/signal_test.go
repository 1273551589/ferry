package transport

import (
	"net"
	"testing"
)

func TestSignalRoundTrip(t *testing.T) {
	addr := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 51820}
	got, err := DecodeSignal(EncodeSignal(SignalMessage{Addr: addr}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Addr == nil || !got.Addr.IP.Equal(addr.IP) || got.Addr.Port != addr.Port {
		t.Fatalf("got %v, want %v", got.Addr, addr)
	}
}

// "I could not learn my mapping" must survive the round trip as a distinct
// answer, not as a zero address that looks like 0.0.0.0:0.
func TestSignalNoAddress(t *testing.T) {
	got, err := DecodeSignal(EncodeSignal(SignalMessage{}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Addr != nil {
		t.Fatalf("got %v, want nil", got.Addr)
	}
}

func TestSignalRejectsGarbage(t *testing.T) {
	for _, b := range [][]byte{
		nil,
		[]byte("XXXX\x02\x01"),
		[]byte("FSP1\x09\x01"),
		[]byte("FSP1\x02\x01\x01\x02"), // truncated address
	} {
		if _, err := DecodeSignal(b); err == nil {
			t.Fatalf("accepted %q", b)
		}
	}
}

// A port above 255 must not be truncated to one byte.
func TestSignalPortIsTwoBytes(t *testing.T) {
	addr := &net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 65535}
	got, _ := DecodeSignal(EncodeSignal(SignalMessage{Addr: addr}))
	if got.Addr.Port != 65535 {
		t.Fatalf("port became %d", got.Addr.Port)
	}
}
