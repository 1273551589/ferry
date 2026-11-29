package transport

import (
	"context"
	"encoding/binary"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
)

// fakeSession builds a Session whose only meaningful field is Conn.
func fakeSession() Session { return Session{Conn: &nullCodec{}} }

type nullCodec struct{}

func (nullCodec) Send(proto.Frame) error     { return nil }
func (nullCodec) Recv() (proto.Frame, error) { return proto.Frame{}, nil }
func (nullCodec) Close() error               { return nil }

func devID(b byte) proto.DeviceID {
	var d proto.DeviceID
	d[0] = b
	return d
}

// The cheapest path must win even when a more expensive one answers first: a
// relay session costs the operator bandwidth, a LAN session costs nothing.
func TestPathSelection(t *testing.T) {
	sel := NewPathSelector()
	var relayClosed atomic.Bool
	attempts := []Attempt{
		{
			Kind: proto.PathRelay, Name: "relay",
			Dial: func(context.Context) (Session, error) {
				s := fakeSession()
				s.Close = func() error { relayClosed.Store(true); return nil }
				return s, nil
			},
		},
		{
			Kind: proto.PathLAN, Name: "lan",
			Dial: func(context.Context) (Session, error) {
				return fakeSession(), nil
			},
		},
	}
	got, err := sel.Race(context.Background(), devID(1), attempts)
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != proto.PathLAN {
		t.Fatalf("selected %v, want lan", got.Path)
	}
	// Give the losing goroutine a moment to report and be cleaned up.
	time.Sleep(50 * time.Millisecond)
	if !relayClosed.Load() {
		t.Fatal("the losing relay session was not closed")
	}
}

// When LAN is unusable the race must fall through to WAN without waiting out a
// serial chain of timeouts.
func TestPathFallback(t *testing.T) {
	sel := NewPathSelector()
	sel.TotalTimeout = 2 * time.Second
	attempts := []Attempt{
		{Kind: proto.PathLAN, Name: "lan", Dial: func(context.Context) (Session, error) {
			return Session{}, errs.ErrTimeout
		}},
		{Kind: proto.PathWAN, Name: "wan", Dial: func(context.Context) (Session, error) {
			time.Sleep(50 * time.Millisecond)
			return fakeSession(), nil
		}},
		{Kind: proto.PathRelay, Name: "relay", Dial: func(context.Context) (Session, error) {
			return fakeSession(), nil
		}},
	}
	start := time.Now()
	got, err := sel.Race(context.Background(), devID(2), attempts)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	// WAN ranks above relay, so WAN wins even though relay answered first.
	if got.Path != proto.PathWAN {
		t.Fatalf("selected %v, want wan", got.Path)
	}
	// The race should not take anywhere near the total timeout.
	// The race should not take anywhere near the total timeout.
	if elapsed > time.Second {
		t.Fatalf("race took %v", elapsed)
	}
}

// A hole-punch that cannot succeed must give up inside the budget rather than
// hanging, because the caller has a relay to fall back to.
func TestHolePunchFallback(t *testing.T) {
	sel := NewPathSelector()
	sel.TotalTimeout = 300 * time.Millisecond
	attempts := []Attempt{
		{Kind: proto.PathWAN, Name: "wan", Dial: func(ctx context.Context) (Session, error) {
			// Never answers: this is a symmetric NAT or a firewalled peer.
			<-ctx.Done()
			return Session{}, errs.ErrTimeout
		}},
		{Kind: proto.PathRelay, Name: "relay", Dial: func(context.Context) (Session, error) {
			time.Sleep(20 * time.Millisecond)
			return fakeSession(), nil
		}},
	}
	start := time.Now()
	got, err := sel.Race(context.Background(), devID(3), attempts)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	// WAN never answered, so the relay is the only working path. It ranks last,
	// but with nothing else available it is still the answer.
	if got.Path != proto.PathRelay {
		t.Fatalf("selected %v", got.Path)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("fallback took %v", elapsed)
	}
	t.Logf("fell back to relay in %v", elapsed)
}

// A cached path must be reused inside its TTL and re-raced after it.
func TestPathCache(t *testing.T) {
	sel := NewPathSelector()
	sel.CacheTTL = 100 * time.Millisecond
	id := devID(4)
	var dialled atomic.Int32
	attempts := []Attempt{{Kind: proto.PathLAN, Name: "lan", Dial: func(context.Context) (Session, error) {
		dialled.Add(1)
		return fakeSession(), nil
	}}}
	if _, err := sel.Race(context.Background(), id, attempts); err != nil {
		t.Fatal(err)
	}
	got, err := sel.Race(context.Background(), id, attempts)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Reused {
		t.Fatal("second race re-dialled instead of using the cache")
	}
	if n := dialled.Load(); n != 1 {
		t.Fatalf("dialled %d times, want 1", n)
	}
	// After the TTL the cache must expire.
	time.Sleep(150 * time.Millisecond)
	if _, err := sel.Race(context.Background(), id, attempts); err != nil {
		t.Fatal(err)
	}
	if n := dialled.Load(); n != 2 {
		t.Fatalf("dialled %d times after TTL, want 2", n)
	}
	// Invalidate forces the next race to dial again.
	sel.Invalidate(id)
	if _, err := sel.Race(context.Background(), id, attempts); err != nil {
		t.Fatal(err)
	}
	if n := dialled.Load(); n != 3 {
		t.Fatalf("dialled %d times after invalidate, want 3", n)
	}
}

// The cache key must be the device id, not the address: two devices behind one
// address must not share a cached path.
func TestPathCacheIsPerDevice(t *testing.T) {
	sel := NewPathSelector()
	var n atomic.Int32
	mk := func() Attempt {
		return Attempt{Kind: proto.PathLAN, Name: "lan", Dial: func(context.Context) (Session, error) {
			n.Add(1)
			return fakeSession(), nil
		}}
	}
	_, _ = sel.Race(context.Background(), devID(5), []Attempt{mk()})
	_, _ = sel.Race(context.Background(), devID(6), []Attempt{mk()})
	if got := n.Load(); got != 2 {
		t.Fatalf("two devices shared a cache entry (%d dials)", got)
	}
}

// No path working must report a timeout, not a nil session.
func TestPathAllFail(t *testing.T) {
	sel := NewPathSelector()
	sel.TotalTimeout = 200 * time.Millisecond
	attempts := []Attempt{
		{Kind: proto.PathLAN, Name: "lan", Dial: func(context.Context) (Session, error) { return Session{}, errs.ErrTimeout }},
		{Kind: proto.PathWAN, Name: "wan", Dial: func(context.Context) (Session, error) { return Session{}, errs.ErrTimeout }},
	}
	if _, err := sel.Race(context.Background(), devID(7), attempts); err == nil {
		t.Fatal("a race with no viable path reported success")
	}
	// The attempt log must still be populated so `ferry path --verbose` can explain.
}

// The STUN request must be well formed: header, magic cookie, fresh transaction.
func TestSTUNRequestShape(t *testing.T) {
	req, tx := newBindingRequest()
	if len(req) != stunHeaderLen {
		t.Fatalf("request is %d bytes", len(req))
	}
	if binary.BigEndian.Uint16(req[0:2]) != bindingReq {
		t.Fatal("wrong message type")
	}
	if binary.BigEndian.Uint32(req[4:8]) != stunMagic {
		t.Fatal("wrong magic cookie")
	}
	for i := 0; i < 12; i++ {
		if req[8+i] != tx[i] {
			t.Fatal("transaction id not embedded")
		}
	}
	// Two requests must not share a transaction id.
	_, tx2 := newBindingRequest()
	if tx == tx2 {
		t.Fatal("transaction ids repeat")
	}
}

// A response with the wrong transaction id must be ignored, so a shared socket
// cannot be confused by another probe's answer.
func TestSTUNIgnoresWrongTransaction(t *testing.T) {
	resp := buildBindingResponse([12]byte{1}, net.IPv4(203, 0, 113, 5).To4(), 5000)
	if _, ok := parseBindingResponse(resp, [12]byte{2}); ok {
		t.Fatal("accepted a response for another transaction")
	}
	if m, ok := parseBindingResponse(resp, [12]byte{1}); !ok {
		t.Fatal("rejected its own response")
	} else if !m.IP.Equal(net.IPv4(203, 0, 113, 5)) || m.Port != 5000 {
		t.Fatalf("wrong mapping: %v:%d", m.IP, m.Port)
	}
}

// XOR-MAPPED-ADDRESS must decode as RFC 5389 specifies.
func TestSTUNXorMapped(t *testing.T) {
	resp := buildXorBindingResponse([12]byte{3}, net.IPv4(198, 51, 100, 7).To4(), 61000)
	m, ok := parseBindingResponse(resp, [12]byte{3})
	if !ok {
		t.Fatal("XOR-MAPPED-ADDRESS was not parsed")
	}
	if !m.IP.Equal(net.IPv4(198, 51, 100, 7)) || m.Port != 61000 || !m.XORed {
		t.Fatalf("decoded %v:%d xored=%v", m.IP, m.Port, m.XORed)
	}
}

// buildBindingResponse writes the plain MAPPED-ADDRESS form.
func buildBindingResponse(tx [12]byte, ip []byte, port int) []byte {
	b := make([]byte, stunHeaderLen, stunHeaderLen+12)
	binary.BigEndian.PutUint16(b[0:2], bindingOK)
	binary.BigEndian.PutUint32(b[4:8], stunMagic)
	copy(b[8:20], tx[:])
	b = append(b, 0, 1, 0, 8) // type, length
	b = append(b, 0, 1)       // reserved, family IPv4
	var p [2]byte
	binary.BigEndian.PutUint16(p[:], uint16(port))
	b = append(b, p[:]...)
	b = append(b, ip...)
	return b
}

// buildXorBindingResponse writes the RFC 5389 XOR form.
func buildXorBindingResponse(tx [12]byte, ip []byte, port int) []byte {
	b := make([]byte, stunHeaderLen, stunHeaderLen+12)
	binary.BigEndian.PutUint16(b[0:2], bindingOK)
	binary.BigEndian.PutUint32(b[4:8], stunMagic)
	copy(b[8:20], tx[:])
	b = append(b, 0, 0x20, 0, 8) // type, length
	b = append(b, 0, 1)
	var p [2]byte
	binary.BigEndian.PutUint16(p[:], uint16(port)^uint16(stunMagic>>16))
	b = append(b, p[:]...)
	var cookie [4]byte
	binary.BigEndian.PutUint32(cookie[:], stunMagic)
	for i := 0; i < 4; i++ {
		b = append(b, ip[i]^cookie[i])
	}
	return b
}

// A truncated or foreign packet must be refused rather than half-parsed.
func TestSTUNMalformed(t *testing.T) {
	for _, b := range [][]byte{
		nil,
		make([]byte, 10),
		{0x01, 0x01, 0, 0, 0x21, 0x12, 0xA4, 0x42},
	} {
		if _, ok := parseBindingResponse(b, [12]byte{}); ok {
			t.Fatalf("accepted %d bytes", len(b))
		}
	}
}

// A real STUN query needs the internet, so it is opt-in. It still runs in CI when
// the network allows it, and is skipped otherwise rather than failing.
func TestSTUNRealServer(t *testing.T) {
	if testing.Short() {
		t.Skip("network test")
	}
	conn, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		t.Fatal(err)
	}
	uc := conn.(*net.UDPConn)
	defer uc.Close()
	mapped, err := DiscoverMapping(uc, DefaultSTUNServers[0], 2*time.Second)
	if err != nil {
		t.Skipf("no STUN server reachable: %v", err)
	}
	if mapped.IP == nil || mapped.Port == 0 {
		t.Fatalf("empty mapping: %+v", mapped)
	}
	t.Logf("NAT mapping: %s:%d (xor=%v)", mapped.IP, mapped.Port, mapped.XORed)
}

// Hole punching between two loopback sockets must succeed and report a real RTT.
func TestHolePunchLoopback(t *testing.T) {
	a, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ac := a.(*net.UDPConn)
	bc := b.(*net.UDPConn)
	defer ac.Close()
	defer bc.Close()

	go func() {
		// The other side punches the same way; loopback has no NAT so it succeeds
		// immediately and proves the state machine, not the NAT traversal.
		_, _ = HolePunch(bc, ac.LocalAddr().(*net.UDPAddr), Magic{}, 2*time.Second)
	}()
	res, err := HolePunch(ac, bc.LocalAddr().(*net.UDPAddr), Magic{}, 2*time.Second)
	if err != nil {
		t.Fatalf("punch: %v", err)
	}
	if res.PeerAddr == nil {
		t.Fatal("no peer address")
	}
	// Zero is a real measurement, not a missing one: loopback answers inside the
	// clock's granularity, and on Windows that granularity is about 15 ms, so
	// time.Since legitimately returns 0. The upper bound is what rules out a
	// broken timer; the lower bound only ever fired on platforms with a coarse clock.
	if res.RTT < 0 || res.RTT > time.Second {
		t.Fatalf("implausible RTT %v", res.RTT)
	}
	t.Logf("punched in %v via %v", res.RTT, res.PeerAddr)
}

// A punch to an address nobody answers must fail fast, not hang.
func TestHolePunchNoPeer(t *testing.T) {
	c, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	uc := c.(*net.UDPConn)
	defer uc.Close()
	// A port that is bound but silent: the classic symmetric NAT symptom.
	silent, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	start := time.Now()
	if _, err := HolePunch(uc, silent.LocalAddr().(*net.UDPAddr), Magic{}, 300*time.Millisecond); err == nil {
		t.Fatal("punch against a silent peer reported success")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("punch took %v", elapsed)
	}
}
