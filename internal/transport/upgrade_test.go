package transport

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/proto"
)

// fakeRelay is an in-process Codec pair standing in for the relay connection: two
// ends that can each Send and Recv frames, wired to each other.
//
// A real relay is TCP-ish and encrypted; what the upgrade cares about is that
// both sides can exchange a PathHint before any transfer frame, and that is what
// this models. Using the real relay here would make the test about the relay.
// errClosedRelay is what both ends report once the pair is torn down.
var errClosedRelay = errors.New("relay connection closed")

type fakeRelay struct {
	in     chan proto.Frame
	out    chan proto.Frame
	closed chan struct{}
	once   sync.Once
}

func (f *fakeRelay) Send(fr proto.Frame) error {
	select {
	case f.out <- fr:
		return nil
	case <-f.closed:
		return errClosedRelay
	}
}

func (f *fakeRelay) Recv() (proto.Frame, error) {
	select {
	case fr := <-f.in:
		return fr, nil
	case <-f.closed:
		return proto.Frame{}, errClosedRelay
	}
}

func (f *fakeRelay) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

func relayPair() (*fakeRelay, *fakeRelay) {
	a2b := make(chan proto.Frame, 8)
	b2a := make(chan proto.Frame, 8)
	closed := make(chan struct{})
	a := &fakeRelay{in: b2a, out: a2b, closed: closed}
	b := &fakeRelay{in: a2b, out: b2a, closed: closed}
	// Both ends share one closed channel: either closing ends both, as a broken
	// relay connection would.
	return a, b
}

// The upgrade must produce a working direct session, or a clean nil so the caller
// keeps the relay. This test forces the success path by giving both ends a
// reachable loopback hint.
func TestUpgradeToDirect(t *testing.T) {
	init := newPeer(t, "init")
	resp := newPeer(t, "resp")
	initV, respV := newTrustStore(), newTrustStore()
	initV.trust(resp)
	respV.trust(init)

	relayI, relayR := relayPair()
	defer relayI.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	type out struct {
		sess Session
		err  error
	}
	ch := make(chan out, 1)
	go func() {
		rcfg := cfgFor(t, resp, respV)
		rcfg.Timeout = 15 * time.Second
		s, e := upgradeToDirectBind(ctx, relayR, rcfg, true, init.id.PublicKey(), "127.0.0.1:0")
		ch <- out{s, e}
	}()

	// Give the responder a moment to publish its hint before the initiator reads,
	// which mirrors the real order: both run as soon as the relay pairs them.
	time.Sleep(100 * time.Millisecond)
	// A generous handshake timeout on purpose: the suite runs this alongside every
	// other network test, and the 3s default that is fine in isolation timed out
	// under load — a flaky test that fails for reasons unrelated to the code.
	slowCfg := cfgFor(t, init, initV)
	slowCfg.Timeout = 15 * time.Second
	isess, err := upgradeToDirectBind(ctx, relayI, slowCfg, false, resp.id.PublicKey(), "127.0.0.1:0")
	if err != nil {
		t.Fatalf("initiator upgrade: %v", err)
	}
	defer isess.CloseNow()

	rs := <-ch
	if rs.err != nil {
		t.Fatalf("responder upgrade: %v", rs.err)
	}
	defer rs.sess.CloseNow()

	if isess.Path != proto.PathWAN || rs.sess.Path != proto.PathWAN {
		t.Fatalf("paths: %v / %v", isess.Path, rs.sess.Path)
	}
	if isess.Peer != resp.device {
		t.Fatalf("initiator peer %x, want %x", isess.Peer, resp.device)
	}
	// The direct session must actually carry frames.
	msg := []byte("over the punched path")
	if err := isess.Conn.Send(proto.Frame{Type: proto.ChunkType, Payload: proto.Chunk{
		SessionID: proto.SessionID{7}, Data: msg,
	}}); err != nil {
		t.Fatalf("send: %v", err)
	}
	got, err := rs.sess.Conn.Recv()
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	chunk, ok := got.Payload.(proto.Chunk)
	if !ok || string(chunk.Data) != string(msg) {
		t.Fatalf("round trip: %#v", got.Payload)
	}
}

// A peer that never sends a hint must not hang the caller: the relay still works,
// so the answer is a timeout the caller can ignore.
func TestUpgradeGivesUpWithoutHint(t *testing.T) {
	init := newPeer(t, "init")
	relayI, _ := relayPair()
	defer relayI.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	_, err := UpgradeToDirect(ctx, relayI, cfgFor(t, init, newTrustStore()), false, make([]byte, 32))
	if err == nil {
		t.Fatal("succeeded without a peer hint")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("took %v to give up", elapsed)
	}
	t.Logf("gave up after %v: %v", time.Since(start).Round(time.Millisecond), err)
}

// A hint arriving before any transfer frame is the contract. If another frame
// shows up first the upgrade must refuse rather than swallow it — dropping a
// chunk would corrupt the transfer.
func TestUpgradeRefusesUnexpectedFrame(t *testing.T) {
	init := newPeer(t, "init")
	relayI, relayR := relayPair()
	defer relayI.Close()
	// Put a chunk on the wire before the hint.
	_ = relayR.Send(proto.Frame{Type: proto.ChunkType, Payload: proto.Chunk{SessionID: proto.SessionID{1}}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := UpgradeToDirect(ctx, relayI, cfgFor(t, init, newTrustStore()), false, make([]byte, 32)); err == nil {
		t.Fatal("accepted a chunk in place of a hint")
	}
}

func TestPathHintRoundTrip(t *testing.T) {
	f := proto.Frame{Type: proto.PathHintType, Payload: proto.PathHint{
		Version: 1, Port: 51820, IP: []byte{203, 0, 113, 9},
	}}
	b, err := f.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var got proto.Frame
	if err := got.UnmarshalBinary(b); err != nil {
		t.Fatal(err)
	}
	h, ok := got.Payload.(proto.PathHint)
	if !ok {
		t.Fatalf("payload is %T", got.Payload)
	}
	if h.Port != 51820 || len(h.IP) != 4 || binary.BigEndian.Uint32(h.IP) != 0xCB007109 {
		t.Fatalf("%+v", h)
	}
}

func TestPathHintWithoutAddress(t *testing.T) {
	f := proto.Frame{Type: proto.PathHintType, Payload: proto.PathHint{Version: 1}}
	b, err := f.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var got proto.Frame
	if err := got.UnmarshalBinary(b); err != nil {
		t.Fatal(err)
	}
	h := got.Payload.(proto.PathHint)
	if len(h.IP) != 0 {
		t.Fatalf("expected no address, got %v", h.IP)
	}
}
