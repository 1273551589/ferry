package transport

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/sleep/ferry/internal/errs"
)

// STUN uses RFC 5389 Binding Request/Response to learn the public address a NAT
// assigned to this socket. The whole protocol needed here is twenty lines of
// header writing and one attribute parse, so it is written out rather than
// pulled in: a STUN library would be larger than the rest of this file's job.
const (
	stunHeaderLen = 20
	stunMagic     = 0x2112A442
	bindingReq    = 0x0001
	bindingOK     = 0x0101
	attrMapped    = 0x0001
	attrXorMapped = 0x0020
)

// MappedAddress is what a STUN server says about our NAT mapping.
type MappedAddress struct {
	IP   net.IP
	Port int
	// XORed is true when the server used RFC 5389's XOR-MAPPED-ADDRESS rather
	// than the older plain attribute. Both are accepted.
	XORed bool
}

// DefaultSTUNServers are public servers. They only ever learn "someone asked
// from this address", which the NAT itself already knows.
var DefaultSTUNServers = []string{
	"stun.l.google.com:19302",
	"stun.cloudflare.com:3478",
}

// DiscoverMapping asks one STUN server what our public address looks like.
//
// The socket used here is the same one the hole-punch will use, which is the
// whole point: a mapping learned on a different socket would be useless.
func DiscoverMapping(conn *net.UDPConn, server string, timeout time.Duration) (MappedAddress, error) {
	if conn == nil {
		return MappedAddress{}, errs.ErrInternal.WithHint("no socket to map")
	}
	addr, err := net.ResolveUDPAddr("udp4", server)
	if err != nil {
		return MappedAddress{}, errs.ErrRelayDown.Wrap(err)
	}
	req, txID := newBindingRequest()
	// The deadline set here belongs to this query. Leaving it behind makes the
	// next user of the socket — usually a QUIC handshake on the socket this
	// mapping was discovered for — inherit a deadline that has already expired.
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	if _, err := conn.WriteToUDP(req, addr); err != nil {
		return MappedAddress{}, errs.ErrDiskIO.Wrap(err)
	}
	// Read until the reply for our transaction arrives: a shared socket can see
	// answers to other probes.
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 1024)
	for {
		if err := conn.SetReadDeadline(deadline); err != nil {
			return MappedAddress{}, errs.ErrDiskIO.Wrap(err)
		}
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			return MappedAddress{}, errs.ErrTimeout.WithHint("stun server did not answer")
		}
		if !from.IP.Equal(addr.IP) {
			continue
		}
		mapped, ok := parseBindingResponse(buf[:n], txID)
		if ok {
			return mapped, nil
		}
		if time.Now().After(deadline) {
			return MappedAddress{}, errs.ErrTimeout.WithHint("stun reply did not match the request")
		}
	}
}

// newBindingRequest builds a bare Binding Request and its transaction id.
func newBindingRequest() ([]byte, [12]byte) {
	var tx [12]byte
	// Straight from crypto/rand: a predictable transaction id would let an
	// on-path observer correlate our probes.
	_, _ = rand.Read(tx[:])
	b := make([]byte, stunHeaderLen)
	binary.BigEndian.PutUint16(b[0:2], bindingReq)
	binary.BigEndian.PutUint16(b[2:4], 0)
	binary.BigEndian.PutUint32(b[4:8], stunMagic)
	copy(b[8:20], tx[:])
	return b, tx
}

// parseBindingResponse extracts MAPPED-ADDRESS or XOR-MAPPED-ADDRESS.
func parseBindingResponse(b []byte, tx [12]byte) (MappedAddress, bool) {
	if len(b) < stunHeaderLen {
		return MappedAddress{}, false
	}
	if binary.BigEndian.Uint16(b[0:2]) != bindingOK {
		return MappedAddress{}, false
	}
	if binary.BigEndian.Uint32(b[4:8]) != stunMagic {
		return MappedAddress{}, false
	}
	// The transaction id must match, or this answer belongs to another probe.
	for i := 0; i < 12; i++ {
		if b[8+i] != tx[i] {
			return MappedAddress{}, false
		}
	}
	off := stunHeaderLen
	for off+4 <= len(b) {
		typ := binary.BigEndian.Uint16(b[off : off+2])
		length := int(binary.BigEndian.Uint16(b[off+2 : off+4]))
		val := off + 4
		if val+length > len(b) {
			return MappedAddress{}, false
		}
		switch typ {
		case attrMapped:
			// family(1) port(2) address(4/16)
			if length >= 8 && b[val+1] == 0x01 {
				port := int(binary.BigEndian.Uint16(b[val+2 : val+4]))
				ip := net.IPv4(b[val+4], b[val+5], b[val+6], b[val+7])
				return MappedAddress{IP: ip, Port: port}, true
			}
		case attrXorMapped:
			if length >= 8 && b[val+1] == 0x01 {
				port := int(binary.BigEndian.Uint16(b[val+2:val+4]) ^ uint16(stunMagic>>16))
				cookie := make([]byte, 4)
				binary.BigEndian.PutUint32(cookie, stunMagic)
				ip := make(net.IP, 4)
				for i := 0; i < 4; i++ {
					ip[i] = b[val+4+i] ^ cookie[i]
				}
				return MappedAddress{IP: ip, Port: port, XORed: true}, true
			}
		}
		// Attributes are padded to a four byte boundary.
		off = val + length
		if rem := length % 4; rem != 0 {
			off += 4 - rem
		}
	}
	return MappedAddress{}, false
}

// punchLinger is how long a side keeps sending after the peer first answers.
//
// Too short and the peer's mapping expires before it can answer; too long and a
// punch that already succeeded wastes packets. 600 ms covers two round trips on a
// congested link, which is the case this exists for.
const punchLinger = 600 * time.Millisecond

// PunchResult is the outcome of a hole-punching attempt.
type PunchResult struct {
	// PeerAddr is the address the peer's packets came from, which is the address
	// to keep using.
	PeerAddr *net.UDPAddr
	// RTT is the first round trip time measured, in milliseconds-ish precision.
	RTT time.Duration
}

// HolePunch tries to open a direct UDP path between two NATed peers.
//
// Both sides send to each other's advertised address at the same time. Their NATs
// only accept the inbound packet after their own outbound has created a mapping,
// which is why the send has to be the first thing that happens on both sides.
//
// It returns as soon as a packet from the peer arrives, so a symmetric NAT costs
// the full timeout rather than a wrong answer.
func HolePunch(conn *net.UDPConn, peer *net.UDPAddr, self Magic, timeout time.Duration) (PunchResult, error) {
	if conn == nil || peer == nil {
		return PunchResult{}, errs.ErrInternal.WithHint("hole punch needs a socket and a peer")
	}
	// A tiny payload: anything bigger is just more packets to lose.
	payload := make([]byte, 16)
	copy(payload, "FERRY-PUNCH-1\x00\x00\x00")
	start := time.Now()
	deadline := start.Add(timeout)

	// Repeated sends, because the first packet to a NAT mapping is the one most
	// likely to be dropped while the mapping is being created.
	//
	// The sender is joined with a WaitGroup before this function returns. Without
	// the join it can still be inside WriteToUDP when the caller hands the socket
	// to QUIC, and those 16-byte probes arrive interleaved with the handshake —
	// quic-go drops them as unparseable and, with a short handshake timeout, the
	// connection never comes up. That failure looks exactly like a failed punch.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if time.Now().After(deadline) {
					return
				}
				_, _ = conn.WriteToUDP(payload, peer)
			}
		}
	}()
	// stopSending is the single place that stops the sender and waits for it.
	stopSending := func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
		wg.Wait()
	}
	_, _ = conn.WriteToUDP(payload, peer)

	buf := make([]byte, 64)
	for {
		if err := conn.SetReadDeadline(deadline); err != nil {
			stopSending()
			return PunchResult{}, errs.ErrDiskIO.Wrap(err)
		}
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			stopSending()
			return PunchResult{}, errs.ErrTimeout.WithHint(
				"hole punching failed; the peer is probably behind a symmetric NAT")
		}
		if n != len(payload) || string(buf[:15]) != string(payload[:15]) {
			continue
		}
		rtt := time.Since(start)
		// Keep sending for a moment after the first reply: the peer may have
		// started later, and until it sends, its NAT has no mapping for us.
		lingerUntil := time.Now().Add(punchLinger)
		for time.Now().Before(lingerUntil) {
			_, _ = conn.WriteToUDP(payload, peer)
			time.Sleep(50 * time.Millisecond)
			_ = conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
			_, _, _ = conn.ReadFromUDP(buf)
		}
		stopSending()
		// Every deadline this function set must be cleared: quic-go sets its own.
		_ = conn.SetReadDeadline(time.Time{})
		return PunchResult{PeerAddr: from, RTT: rtt}, nil
	}
}

// Magic is the self address a peer publishes for hole punching: the socket it
// will punch from and the mapping it learned.
type Magic struct {
	// Local is the private address the socket is bound to.
	Local *net.UDPAddr
	// Public is what STUN reported, if it answered.
	Public MappedAddress
}

// ErrNoSTUN reports that no server could be reached.
var ErrNoSTUN = errors.New("no STUN server answered")
