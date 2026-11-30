package transport

import (
	"encoding/binary"
	"net"
	"time"

	"github.com/sleep/ferry/internal/errs"
)

// Signalling is the tiny protocol two peers speak over the relay before they try
// to punch a direct path: each announces the address STUN reported for its
// punching socket, then both start sending.
//
// It runs over the relay connection the caller already has, which is what makes
// it work at all: the peers cannot reach each other yet — that is the whole
// problem — so something else has to carry the introductions.
const (
	signalMagic   = "FSP1"
	signalHello   = 1
	signalRequest = 2
)

// SignalMessage is one side's advertised punching address.
type SignalMessage struct {
	// Addr is what STUN reported, or the local address when STUN failed. Empty
	// means "I could not learn my own mapping", which makes a punch pointless:
	// the peer would be sending at a port nothing is listening on.
	Addr *net.UDPAddr
}

// EncodeSignal builds the wire form: magic, type, then an optional 6-byte address.
func EncodeSignal(m SignalMessage) []byte {
	out := make([]byte, 0, 16)
	out = append(out, signalMagic...)
	out = append(out, signalRequest)
	if m.Addr == nil {
		return append(out, 0)
	}
	out = append(out, 1)
	ip4 := m.Addr.IP.To4()
	if ip4 == nil {
		// Only IPv4 punching is supported: the STUN implementation speaks
		// IPv4 XOR-MAPPED-ADDRESS and the socket is bound as udp4, so advertising
		// a v6 address would promise a path that cannot be used.
		return []byte(string(signalMagic) + string(rune(signalRequest)) + "\x00")
	}
	out = append(out, ip4...)
	out = append(out, byte(m.Addr.Port>>8), byte(m.Addr.Port))
	return out
}

// DecodeSignal parses a message written by EncodeSignal.
func DecodeSignal(b []byte) (SignalMessage, error) {
	if len(b) < 6 || string(b[:4]) != signalMagic {
		return SignalMessage{}, errs.ErrFrame.WithHint("not a signalling message")
	}
	if b[4] != signalRequest {
		return SignalMessage{}, errs.ErrFrame.WithHint("unexpected signalling type")
	}
	if b[5] == 0 {
		return SignalMessage{}, nil
	}
	if len(b) < 12 {
		return SignalMessage{}, errs.ErrFrame.WithHint("truncated signalling address")
	}
	port := binary.BigEndian.Uint16(b[10:12])
	ip := net.IPv4(b[6], b[7], b[8], b[9])
	return SignalMessage{Addr: &net.UDPAddr{IP: ip, Port: int(port)}}, nil
}

// PunchTimeout is how long a pair waits for a direct path before giving up and
// staying on the relay. Short on purpose: the relay already works, so a punch is
// an optimisation and must not delay the transfer by much.
const PunchTimeout = 4 * time.Second
