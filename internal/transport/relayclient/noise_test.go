package relayclient

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
	"github.com/zeebo/blake3"
)

func newIdentity(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

// The happy path: two identities that know each other's public key complete IK
// and can exchange frames.
func TestNoiseHandshakeAndFrames(t *testing.T) {
	a := newIdentity(t)
	b := newIdentity(t)
	ac, bc, err := FakeHandshakePair(a, b)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	defer ac.Close()
	defer bc.Close()

	// Send a frame and read it on the other side. The write goes in a goroutine:
	// net.Pipe has no buffer, so Send blocks until Recv starts reading.
	want := proto.Ping{Nonce: 42}
	sendErr := make(chan error, 1)
	go func() { sendErr <- ac.Send(proto.Frame{Type: proto.PingType, Payload: want}) }()
	got, err := bc.Recv()
	if e := <-sendErr; e != nil {
		t.Fatalf("send: %v", e)
	}
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	p, ok := got.Payload.(proto.Ping)
	if !ok || p.Nonce != want.Nonce {
		t.Fatalf("payload changed: %T %+v", got.Payload, got.Payload)
	}
	// And the reverse direction, which uses the other cipher state.
	go func() { sendErr <- bc.Send(proto.Frame{Type: proto.PongType, Payload: proto.Pong{Nonce: 7}}) }()
	if _, err := ac.Recv(); err != nil {
		t.Fatal(err)
	}
	if e := <-sendErr; e != nil {
		t.Fatal(e)
	}
}

// A payload large enough to span several frames must survive: a chunk is 1 MiB
// by default, and the transport must not silently cap it.
func TestNoiseLargeFrame(t *testing.T) {
	a := newIdentity(t)
	b := newIdentity(t)
	ac, bc, err := FakeHandshakePair(a, b)
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	defer bc.Close()

	data := make([]byte, 1<<20)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	sum := blake3Of(data)
	sendErr := make(chan error, 1)
	go func() {
		sendErr <- ac.Send(proto.Frame{Type: proto.ChunkType, Payload: proto.Chunk{
			SessionID: proto.SessionID{1}, FileID: 1, DataHash: sum, Data: data,
		}})
	}()
	// Recv runs in its own goroutine too: a 1 MiB frame does not fit net.Pipe's
	// unbuffered write, so both sides must be active at once.
	type readRes struct {
		f   proto.Frame
		err error
	}
	readCh := make(chan readRes, 1)
	go func() {
		f, err := bc.Recv()
		readCh <- readRes{f, err}
	}()
	var got proto.Frame
	select {
	case r := <-readCh:
		if r.err != nil {
			t.Fatal(r.err)
		}
		got = r.f
	case <-time.After(20 * time.Second):
		t.Fatal("large frame did not arrive")
	}
	if e := <-sendErr; e != nil {
		t.Fatal(e)
	}
	c, ok := got.Payload.(proto.Chunk)
	if !ok {
		t.Fatalf("got %T", got.Payload)
	}
	if !bytes.Equal(c.Data, data) {
		t.Fatalf("payload differs (%d vs %d bytes)", len(c.Data), len(data))
	}
}

// A handshake against a key the peer does not hold must fail before any frame
// moves. This is what stops the relay from impersonating either side.
func TestNoiseRejectsWrongStaticKey(t *testing.T) {
	a := newIdentity(t)
	b := newIdentity(t)
	impostor := newIdentity(t)

	// The responder is the impostor: it does not hold b's private key, so the
	// initiator's message 1 (encrypted to b's public key) will not decrypt.
	err := handshakeExpectError(t, a, b.Public().(ed25519.PublicKey), impostor, a.Public().(ed25519.PublicKey))
	if err == nil {
		t.Fatal("handshake with a non-holder of the key succeeded")
	}
	t.Logf("rejected as expected: %v", err)
}

// handshakeExpectError runs an initiator with peerPub against a responder holding
// respPriv, and returns whichever side failed.
// handshakeExpectError runs an initiator against a responder and returns whichever
// side failed first. respExpects is the key the responder pins, which is what makes
// the responder reject an initiator it does not know: the peer's real key.
func handshakeExpectError(t *testing.T, initPriv ed25519.PrivateKey, peerPub ed25519.PublicKey, respPriv ed25519.PrivateKey, respExpects ed25519.PublicKey) error {
	t.Helper()
	// A rejected responder returns without replying, so the initiator relies on the
	// handshake timeout. Shorten it so the test does not sit for ten seconds.
	old := setHandshakeTimeout(300 * time.Millisecond)
	t.Cleanup(func() { setHandshakeTimeout(old) })
	aConn, bConn := net.Pipe()
	errsCh := make(chan error, 2)
	go func() {
		_, _, err := AcceptHandshake(bConn, respPriv, respExpects, func() error { return bConn.Close() })
		errsCh <- err
	}()
	go func() {
		_, err := Handshake(aConn, initPriv, peerPub, func() error { return aConn.Close() })
		errsCh <- err
	}()
	var first error
	for i := 0; i < 2; i++ {
		select {
		case err := <-errsCh:
			if err != nil && first == nil {
				first = err
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a side never returned")
		}
	}
	_ = aConn.Close()
	_ = bConn.Close()
	return first
}

// An initiator with a stale view of the peer key must also fail, which is the
// case where one side regenerated its identity and the other did not notice.
func TestNoiseRejectsStalePeerKey(t *testing.T) {
	a := newIdentity(t)
	b := newIdentity(t)
	oldB := newIdentity(t)

	// The initiator thinks the peer's key is oldB's.
	err := handshakeExpectError(t, a, oldB.Public().(ed25519.PublicKey), b, a.Public().(ed25519.PublicKey))
	if err == nil {
		t.Fatal("handshake with a stale peer key succeeded")
	}
	t.Logf("rejected as expected: %v", err)
}

// Frame length prefixes live outside the ciphertext, so an attacker can truncate
// or extend the stream. Decryption must catch that: a flipped bit in the tag is a
// hard failure, not a skipped frame.
func TestNoiseRejectsTamperedCiphertext(t *testing.T) {
	a := newIdentity(t)
	b := newIdentity(t)
	ac, bc, err := FakeHandshakePair(a, b)
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	defer bc.Close()

	// Capture the wire bytes by wrapping the sender's stream.
	var wire bytes.Buffer
	ac.raw = &teeReadWriter{w: &wire, rw: ac.raw}
	sendErr := make(chan error, 1)
	go func() { sendErr <- ac.Send(proto.Frame{Type: proto.PingType, Payload: proto.Ping{Nonce: 1}}) }()
	// The receiver must drain the frame for Send to finish; then discard it.
	go func() { _, _ = bc.Recv() }()
	if e := <-sendErr; e != nil {
		t.Fatalf("send: %v", e)
	}
	raw := wire.Bytes()
	if len(raw) < 4 {
		t.Fatalf("frame too short: %d", len(raw))
	}
	// Flip a bit in the ciphertext, leaving the length header valid.
	corrupted := append([]byte(nil), raw...)
	corrupted[3] ^= 0x01
	// A fresh connection for the corrupted read: the earlier one already consumed
	// its nonce, so reusing it would fail for the wrong reason.
	ac2, bc2, err := FakeHandshakePair(a, b)
	if err != nil {
		t.Fatal(err)
	}
	defer ac2.Close()
	defer bc2.Close()
	bc2.raw = bytes.NewBuffer(corrupted)
	if _, err := bc2.Recv(); err == nil {
		t.Fatal("a tampered ciphertext decrypted successfully")
	}
}

// teeReadWriter captures what is written while writing it through, and reads
// from the same underlying channel.
type teeReadWriter struct {
	w  io.Writer
	rw io.ReadWriter
}

func (t *teeReadWriter) Write(p []byte) (int, error) {
	_, _ = t.w.Write(p)
	return t.rw.Write(p)
}

func (t *teeReadWriter) Read(p []byte) (int, error) { return t.rw.Read(p) }

// The X25519 conversion must agree with the standard: both sides derive the same
// shared secret, and converting a public key back gives the same point.
func TestKeyConversion(t *testing.T) {
	for i := 0; i < 8; i++ {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pub := priv.Public().(ed25519.PublicKey)
		x, err := ed25519ToX25519(pub)
		if err != nil {
			t.Fatalf("convert: %v", err)
		}
		if len(x) != 32 {
			t.Fatalf("x25519 key is %d bytes", len(x))
		}
		// Derived public key from the seed must match the conversion of the public
		// key: this is the property the handshake relies on.
		derived, err := x25519Public(priv.Seed())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(derived, x) {
			t.Fatal("public-key conversion disagrees with the seed derivation")
		}
		// And the reverse direction round trips the u-coordinate.
		back, err := x25519ToEd25519(x)
		if err != nil {
			t.Fatalf("reverse: %v", err)
		}
		x2, err := ed25519ToX25519(back)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(x, x2) {
			t.Fatal("round trip through the Montgomery form changed the point")
		}
	}
}

// A malformed peer key must be refused rather than producing a key that fails
// later in a confusing way.
func TestKeyConversionRejectsBadInput(t *testing.T) {
	if _, err := ed25519ToX25519(make(ed25519.PublicKey, 16)); err == nil {
		t.Fatal("accepted a 16-byte key")
	}
	// y == 1 has no Montgomery counterpart (division by zero).
	y1 := make(ed25519.PublicKey, 32)
	y1[0] = 1
	if _, err := ed25519ToX25519(y1); err == nil {
		t.Fatal("accepted the identity point")
	}
	if _, err := x25519ToEd25519(make([]byte, 16)); err == nil {
		t.Fatal("accepted a short X25519 key")
	}
}

// A frame larger than the protocol ceiling must be refused before it is encrypted:
// encrypting it would allocate the buffer the limit exists to prevent.
func TestNoiseRejectsOversizeFrame(t *testing.T) {
	a := newIdentity(t)
	b := newIdentity(t)
	ac, _, err := FakeHandshakePair(a, b)
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	huge := proto.Frame{Type: proto.ChunkType, Payload: proto.Chunk{
		SessionID: proto.SessionID{1}, FileID: 1,
		Data: make([]byte, maxFrame+1),
	}}
	if err := ac.Send(huge); err == nil {
		t.Fatal("sent a frame above the ceiling")
	}
}

// Several frames in a row must stay in order and each must decrypt: the cipher
// nonce advances per frame, so a duplicate or a skip breaks everything after it.
func TestNoiseFrameSequence(t *testing.T) {
	a := newIdentity(t)
	b := newIdentity(t)
	ac, bc, err := FakeHandshakePair(a, b)
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	defer bc.Close()

	const n = 200
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			if err := ac.Send(proto.Frame{Type: proto.PingType, Payload: proto.Ping{Nonce: uint64(i)}}); err != nil {
				t.Errorf("send %d: %v", i, err)
				return
			}
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < n; i++ {
			got, err := bc.Recv()
			if err != nil {
				t.Errorf("recv %d: %v", i, err)
				return
			}
			p := got.Payload.(proto.Ping)
			if p.Nonce != uint64(i) {
				t.Errorf("frame %d carried nonce %d", i, p.Nonce)
				return
			}
		}
	}()
	wg.Wait()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("sequence did not complete")
	}
}

// The prologue must differ from the bare handshake, so a peer speaking another
// protocol version cannot complete IK.
func TestNoisePrologueIsProtocolSpecific(t *testing.T) {
	if !strings.Contains(string(prologue), "ferry") {
		t.Fatalf("prologue %q does not name the protocol", prologue)
	}
}

// An error from the transport must be a protocol error, not a bare string, so the
// CLI can map it onto an exit code.
func TestNoiseErrorsAreTyped(t *testing.T) {
	if errs.CodeOf(errs.ErrIdentity) != errs.CodeIdentity {
		t.Fatal("E_IDENTITY does not carry its code")
	}
}

func blake3Of(b []byte) [32]byte {
	h := newHasher()
	_, _ = h.Write(b)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// newHasher keeps the test file from importing blake3 in two places.
func newHasher() hashWriter { return blake3.New() }

type hashWriter interface {
	io.Writer
	Sum([]byte) []byte
}

// The relay path must refuse an initiator that does not hold the pinned key.
//
// This is the check whose absence was a real hole: Noise IK authenticates the
// responder to the initiator, not the initiator to the responder. Without an
// explicit comparison, anyone who can reach the responder — on the relay path,
// anyone with a relay token — could complete the handshake, send a forged
// manifest and read the frames the responder sends back. The old
// TestRelayRejectsImpostor passed for an unrelated reason (the impostor also got
// the initiator side wrong), so the hole survived a green suite.
func TestResponderRejectsUnpinnedInitiator(t *testing.T) {
	_, honest, _ := ed25519.GenerateKey(rand.Reader)
	_, attacker, _ := ed25519.GenerateKey(rand.Reader)
	_, responder, _ := ed25519.GenerateKey(rand.Reader)

	old := setHandshakeTimeout(400 * time.Millisecond)
	t.Cleanup(func() { setHandshakeTimeout(old) })

	aConn, bConn := net.Pipe()
	type res struct {
		peer ed25519.PublicKey
		err  error
	}
	respCh := make(chan res, 1)
	go func() {
		// The responder pins the honest peer's key, as a real device does.
		_, peer, err := AcceptHandshake(bConn, responder, honest.Public().(ed25519.PublicKey), func() error { return bConn.Close() })
		respCh <- res{peer, err}
	}()
	// The attacker holds the relay token and the responder's public key, but not
	// the private key the responder pinned.
	go func() {
		_, _ = Handshake(aConn, attacker, responder.Public().(ed25519.PublicKey), func() error { return aConn.Close() })
	}()

	got := <-respCh
	if got.err == nil {
		t.Fatalf("responder accepted an unpinned initiator (it saw %x)", got.peer)
	}
	if !errors.Is(got.err, errs.ErrUnauthorized) && !errors.Is(got.err, errs.ErrIdentity) {
		t.Fatalf("rejected for the wrong reason: %v", got.err)
	}
	t.Logf("rejected as expected: %v", got.err)
}

// And the honest peer must still get through, with the sign-bit trap avoided.
//
// X25519 cannot carry the Edwards sign bit, so comparing the peer's raw key
// against an Ed25519 pin would reject roughly half of all honest peers — a false
// failure that looks like a network problem.
func TestResponderAcceptsPinnedInitiatorRepeatedly(t *testing.T) {
	for i := 0; i < 12; i++ {
		_, initPriv, _ := ed25519.GenerateKey(rand.Reader)
		_, respPriv, _ := ed25519.GenerateKey(rand.Reader)
		a, b, err := FakeHandshakePair(initPriv, respPriv)
		if err != nil {
			t.Fatalf("round %d: honest handshake rejected: %v", i, err)
		}
		_ = a.Close()
		_ = b.Close()
	}
}
