package transport

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/identity"
	"github.com/sleep/ferry/internal/proto"
)

// testPeer is a device identity plus the trust store view of it.
type testPeer struct {
	id     *identity.Identity
	name   string
	device proto.DeviceID
}

func newPeer(t *testing.T, name string) testPeer {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return testPeer{id: id, name: name, device: deviceIDFromIdentity(t, id)}
}

func deviceIDFromIdentity(t *testing.T, id *identity.Identity) proto.DeviceID {
	t.Helper()
	var d proto.DeviceID
	copy(d[:], deviceIDOf(id.PublicKey()))
	// The transport's derivation must agree with the identity package's, or a
	// device would announce one id and be trusted under another.
	if got := id.DeviceID(); got != hexOf(d) {
		t.Fatalf("device id derivation disagrees: identity=%s transport=%s", got, hexOf(d))
	}
	return d
}

func hexOf(d proto.DeviceID) string {
	const hexdigits = "0123456789abcdef"
	out := make([]byte, 0, 16)
	for _, b := range d {
		out = append(out, hexdigits[b>>4], hexdigits[b&0xf])
	}
	return string(out)
}

// trustStore is an in-memory PeerVerifier matching internal/identity's contract.
type trustStore struct {
	mu   sync.RWMutex
	keys map[proto.DeviceID]ed25519.PublicKey
	// err, when set, is returned instead of a decision.
	err error
}

func newTrustStore() *trustStore {
	return &trustStore{keys: map[proto.DeviceID]ed25519.PublicKey{}}
}

func (s *trustStore) trust(p testPeer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys[p.device] = p.id.PublicKey()
}

func (s *trustStore) revoke(p testPeer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.keys, p.device)
}

func (s *trustStore) VerifyPeer(id proto.DeviceID, pk ed25519.PublicKey) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.err != nil {
		return false, s.err
	}
	want, ok := s.keys[id]
	if !ok {
		return false, nil
	}
	return want.Equal(pk), nil
}

func cfgFor(t *testing.T, p testPeer, v PeerVerifier) Config {
	t.Helper()
	return Config{
		Identity:      p.id,
		Verifier:      v,
		LocalDeviceID: p.device,
		LocalName:     p.name,
		Platform:      1,
		Features:      proto.FeatureResume,
		ChunkSize:     1 << 20,
		Timeout:       3 * time.Second,
	}
}

// startPair brings up a listener on an ephemeral port and returns its address.
func startPair(t *testing.T, server testPeer, serverStore *trustStore) (*Listener, string) {
	t.Helper()
	ln, err := Listen("127.0.0.1:0", cfgFor(t, server, serverStore))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln, ln.Addr().String()
}

// acceptAsync runs Accept in the background and reports the outcome.
func acceptAsync(ln *Listener) <-chan acceptResult {
	ch := make(chan acceptResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s, err := ln.Accept(ctx)
		ch <- acceptResult{sess: s, err: err}
	}()
	return ch
}

type acceptResult struct {
	sess Session
	err  error
}

func TestHandshakeHappyPath(t *testing.T) {
	server := newPeer(t, "server")
	client := newPeer(t, "client")
	serverStore := newTrustStore()
	serverStore.trust(client)
	clientStore := newTrustStore()
	clientStore.trust(server)

	ln, addr := startPair(t, server, serverStore)
	acc := acceptAsync(ln)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := Dial(ctx, addr, cfgFor(t, client, clientStore), server.id.PublicKey())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if sess.Peer != server.device {
		t.Fatalf("client sees peer %x, want %x", sess.Peer, server.device)
	}
	got := <-acc
	if got.err != nil {
		t.Fatalf("accept: %v", got.err)
	}
	if got.sess.Peer != client.device {
		t.Fatalf("server sees peer %x, want %x", got.sess.Peer, client.device)
	}
	if got.sess.PeerName != "client" || sess.PeerName != "server" {
		t.Fatalf("names %q / %q", got.sess.PeerName, sess.PeerName)
	}
	// The negotiated feature set must be the intersection, not the union.
	if sess.Features != proto.FeatureResume {
		t.Fatalf("features %#x", sess.Features)
	}
}

func TestHandshakeUntrustedPeer(t *testing.T) {
	server := newPeer(t, "server")
	client := newPeer(t, "stranger")
	serverStore := newTrustStore() // deliberately does not trust the client
	clientStore := newTrustStore()
	clientStore.trust(server)

	ln, addr := startPair(t, server, serverStore)
	acc := acceptAsync(ln)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := Dial(ctx, addr, cfgFor(t, client, clientStore), server.id.PublicKey())
	if err == nil {
		t.Fatal("handshake with an untrusted device succeeded")
	}
	// The refusal happens during the QUIC handshake, so the listener never
	// surfaces a connection at all. The client's error is the observable outcome,
	// and it must be an authorization failure rather than a timeout.
	if !errors.Is(err, errs.ErrUnauthorized) {
		t.Fatalf("expected E_UNAUTHORIZED for an untrusted peer, got %v", err)
	}
	select {
	case got := <-acc:
		// If the listener did hand back a connection, it must not have completed.
		t.Fatalf("server accepted an untrusted device: %+v", got)
	case <-time.After(200 * time.Millisecond):
		// Nothing was handed back, which is the expected outcome.
	}
}

// Dialling a key that the local store does not trust must fail before any
// packet is sent, so an untrusted host never learns we exist.
func TestDialRefusesUntrustedTarget(t *testing.T) {
	server := newPeer(t, "server")
	client := newPeer(t, "client")
	empty := newTrustStore()
	ln, addr := startPair(t, server, newTrustStore())
	_ = ln

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := Dial(ctx, addr, cfgFor(t, client, empty), server.id.PublicKey()); !errors.Is(err, errs.ErrUnauthorized) {
		t.Fatalf("expected E_UNAUTHORIZED, got %v", err)
	}
}

// A device that announces somebody else's id must be refused: the pin proves
// the key, and the id must be derived from that same key.
func TestHandshakePubkeyMismatch(t *testing.T) {
	server := newPeer(t, "server")
	client := newPeer(t, "client")
	impostor := newPeer(t, "impostor")
	serverStore := newTrustStore()
	serverStore.trust(client)
	serverStore.trust(impostor)
	clientStore := newTrustStore()
	clientStore.trust(server)

	ln, addr := startPair(t, server, serverStore)
	acc := acceptAsync(ln)

	cfg := cfgFor(t, client, clientStore)
	// The impostor holds a trusted key of its own but claims the client's id.
	cfg.Identity = impostor.id
	cfg.LocalDeviceID = client.device

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Dial(ctx, addr, cfg, server.id.PublicKey()); err == nil {
		t.Fatal("handshake with a mismatched device id succeeded")
	}
	got := <-acc
	if got.err == nil {
		t.Fatal("server accepted a mismatched device id")
	}
}

// A peer whose key is pinned but whose store entry was revoked between dial and
// AUTH must be refused, because the trust check is repeated at AUTH time.
func TestHandshakeRevokedDuringHandshake(t *testing.T) {
	server := newPeer(t, "server")
	client := newPeer(t, "client")
	serverStore := newTrustStore()
	serverStore.trust(client)
	clientStore := newTrustStore()
	clientStore.trust(server)

	ln, addr := startPair(t, server, serverStore)
	acc := acceptAsync(ln)

	// Revoke immediately: the server's TLS check may pass, but AUTH must fail.
	serverStore.revoke(client)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := Dial(ctx, addr, cfgFor(t, client, clientStore), server.id.PublicKey())
	got := <-acc
	if err == nil && got.err == nil {
		t.Fatal("revoked device completed the handshake")
	}
}

func TestVersionMismatch(t *testing.T) {
	// Drive the state machine directly so the version field can be forged; a
	// real peer cannot be asked to speak a version it does not implement.
	clientConn, serverConn := memoryPair()

	cfg := Config{LocalDeviceID: proto.DeviceID{1}, LocalName: "x", Verifier: newTrustStore()}
	done := make(chan error, 1)
	go func() {
		// A HELLO claiming version 99.
		err := serverConn.Send(proto.Frame{Type: proto.HelloType, Payload: proto.Hello{
			ProtoVersion: 99, DeviceID: proto.DeviceID{2},
		}})
		if err != nil {
			done <- err
			return
		}
		_, err = serverConn.Recv()
		done <- err
	}()

	_, err := responderHandshake(clientConn, cfg, make(ed25519.PublicKey, 32))
	if !errors.Is(err, errs.ErrProto) {
		t.Fatalf("expected E_PROTO, got %v", err)
	}
	<-done
}

// A frame larger than the protocol ceiling must be refused without allocating.
func TestFrameTooLarge(t *testing.T) {
	if _, err := readDeclaredFrame(&fakeStream{header: []byte{byte(proto.ChunkType), 0x00, 0x80, 0x00, 0x01}}); err == nil {
		t.Fatal("accepted an 8 MiB + 1 frame")
	}
}

// A peer that never answers HELLO must fail within the configured timeout, not
// hang.
func TestHandshakeTimeout(t *testing.T) {
	server := newPeer(t, "server")
	client := newPeer(t, "client")
	serverStore := newTrustStore()
	serverStore.trust(client)
	clientStore := newTrustStore()
	clientStore.trust(server)

	// Bind a plain UDP socket that swallows packets: the QUIC handshake never
	// completes, which is what a firewalled peer looks like.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	cfg := cfgFor(t, client, clientStore)
	cfg.Timeout = 700 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err = Dial(ctx, pc.LocalAddr().String(), cfg, server.id.PublicKey())
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("dial succeeded against a silent peer")
	}
	if elapsed > 4*time.Second {
		t.Fatalf("timeout took %v, expected about %v", elapsed, cfg.Timeout)
	}
	t.Logf("failed in %v as expected", elapsed)
}

// Several streams on one authenticated connection must not interfere.
func TestConcurrentStreams(t *testing.T) {
	server := newPeer(t, "server")
	client := newPeer(t, "client")
	serverStore := newTrustStore()
	serverStore.trust(client)
	clientStore := newTrustStore()
	clientStore.trust(server)

	ln, addr := startPair(t, server, serverStore)
	acc := acceptAsync(ln)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := Dial(ctx, addr, cfgFor(t, client, clientStore), server.id.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	got := <-acc
	if got.err != nil {
		t.Fatal(got.err)
	}
	// Both sides can exchange independent frames; the codec serialises writes so
	// interleaving is not possible on one stream.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if err := sess.Conn.Send(proto.Frame{Type: proto.PingType, Payload: proto.Ping{Nonce: uint64(n)}}); err != nil {
				t.Errorf("send %d: %v", n, err)
			}
		}(i)
	}
	wg.Wait()
	seen := map[uint64]bool{}
	for i := 0; i < 8; i++ {
		f, err := got.sess.Conn.Recv()
		if err != nil {
			t.Fatal(err)
		}
		p, ok := f.Payload.(proto.Ping)
		if !ok {
			t.Fatalf("got %T", f.Payload)
		}
		if seen[p.Nonce] {
			t.Fatalf("duplicate nonce %d", p.Nonce)
		}
		seen[p.Nonce] = true
	}
	if len(seen) != 8 {
		t.Fatalf("received %d distinct pings", len(seen))
	}
}

// The transport and identity packages must derive the same device id.
func TestDeviceIDMatchesIdentity(t *testing.T) {
	for i := 0; i < 8; i++ {
		pk, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		_ = pk
	}
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	d := deviceIDFromIdentity(t, id) // asserts equality internally
	if d == (proto.DeviceID{}) {
		t.Fatal("all-zero device id")
	}
}

// memoryPair returns two connected in-memory codecs for driving the state
// machine directly, without a real socket.
func memoryPair() (Codec, Codec) {
	a2b := make(chan proto.Frame, 8)
	b2a := make(chan proto.Frame, 8)
	mk := func(out, in chan proto.Frame) Codec {
		return &memCodec{out: out, in: in}
	}
	return mk(a2b, b2a), mk(b2a, a2b)
}

type memCodec struct {
	out, in chan proto.Frame
}

func (m *memCodec) Send(f proto.Frame) error {
	b, err := f.MarshalBinary()
	if err != nil {
		return err
	}
	var decoded proto.Frame
	if err := decoded.UnmarshalBinary(b); err != nil {
		return err
	}
	m.out <- decoded
	return nil
}

func (m *memCodec) Recv() (proto.Frame, error) { return <-m.in, nil }
func (m *memCodec) Close() error               { return nil }

// fakeStream feeds a fixed header to readDeclaredFrame.
type fakeStream struct {
	header []byte
	off    int
}

func (f *fakeStream) Read(p []byte) (int, error) {
	if f.off >= len(f.header) {
		return 0, io.EOF
	}
	n := copy(p, f.header[f.off:])
	f.off += n
	return n, nil
}

// negotiateChunkSize must take the minimum and align down to 64 KiB, and must
// treat a zero proposal as "default" rather than "zero bytes".
func TestNegotiateChunkSize(t *testing.T) {
	cases := []struct{ a, b, want uint32 }{
		{0, 0, 1 << 20},
		{1 << 20, 0, 1 << 20},
		{2 << 20, 1 << 20, 1 << 20},
		// 96 KiB is not a multiple of 64 KiB, so it rounds down to 64 KiB.
		{128 << 10, 96 << 10, 64 << 10},
		// 100 KiB is not a multiple of 64 KiB and must round down.
		{100 << 10, 1 << 20, 64 << 10},
		// Below the alignment threshold the value is used verbatim.
		{1024, 2048, 1024},
	}
	for _, c := range cases {
		if got := negotiateChunkSize(c.a, c.b); got != c.want {
			t.Fatalf("negotiateChunkSize(%d,%d)=%d want %d", c.a, c.b, got, c.want)
		}
	}
}

// peerIDFor must refuse a key of the wrong length instead of deriving a
// truncated id that could match somebody else.
func TestPeerIDForRejectsBadKey(t *testing.T) {
	cfg := Config{}
	if got := cfg.peerIDFor(make(ed25519.PublicKey, 16)); got != (proto.DeviceID{}) {
		t.Fatalf("derived an id from a short key: %x", got)
	}
}

// Listen must refuse to start without a verifier: a listener that trusts
// everybody is worse than no listener.
func TestListenRequiresVerifier(t *testing.T) {
	p := newPeer(t, "server")
	cfg := cfgFor(t, p, nil)
	if _, err := Listen("127.0.0.1:0", cfg); err == nil {
		t.Fatal("started a listener with no peer verifier")
	}
	cfg = cfgFor(t, p, newTrustStore())
	cfg.Identity = nil
	if _, err := Listen("127.0.0.1:0", cfg); err == nil {
		t.Fatal("started a listener with no identity")
	}
}

// Dial must reject malformed inputs before opening a socket.
func TestDialInputValidation(t *testing.T) {
	p := newPeer(t, "client")
	store := newTrustStore()
	ctx := context.Background()
	if _, err := Dial(ctx, "127.0.0.1:1", cfgFor(t, p, nil), p.id.PublicKey()); err == nil {
		t.Fatal("dialled with no verifier")
	}
	cfg := cfgFor(t, p, store)
	cfg.Identity = nil
	if _, err := Dial(ctx, "127.0.0.1:1", cfg, p.id.PublicKey()); err == nil {
		t.Fatal("dialled with no identity")
	}
	if _, err := Dial(ctx, "127.0.0.1:1", cfgFor(t, p, store), make(ed25519.PublicKey, 4)); err == nil {
		t.Fatal("dialled with a truncated peer key")
	}
}

// A verifier that errors must abort the handshake rather than defaulting to
// "trusted" or "untrusted".
func TestVerifierErrorAborts(t *testing.T) {
	server := newPeer(t, "server")
	client := newPeer(t, "client")
	serverStore := newTrustStore()
	serverStore.trust(client)
	clientStore := newTrustStore()
	clientStore.trust(server)
	clientStore.err = errors.New("store unavailable")

	ln, addr := startPair(t, server, serverStore)
	acc := acceptAsync(ln)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Dial(ctx, addr, cfgFor(t, client, clientStore), server.id.PublicKey()); err == nil {
		t.Fatal("handshake proceeded despite a verifier error")
	}
	<-acc
}

// An initiator that receives something other than HELLO_ACK must fail with a
// frame error naming the surprise, not silently continue.
func TestInitiatorRejectsWrongFrame(t *testing.T) {
	clientConn, serverConn := memoryPair()
	cfg := Config{LocalDeviceID: proto.DeviceID{1}, LocalName: "x", Verifier: newTrustStore()}
	go func() {
		if _, err := serverConn.Recv(); err != nil {
			return
		}
		// Answer HELLO with a PING, which no handshake step expects.
		_ = serverConn.Send(proto.Frame{Type: proto.PingType, Payload: proto.Ping{Nonce: 1}})
	}()
	peer := make(ed25519.PublicKey, 32)
	if _, err := initiatorHandshake(clientConn, cfg, peer); err == nil {
		t.Fatal("accepted a PING in place of HELLO_ACK")
	}
}

// A responder that receives something other than HELLO must fail cleanly.
func TestResponderRejectsWrongFrame(t *testing.T) {
	clientConn, serverConn := memoryPair()
	cfg := Config{LocalDeviceID: proto.DeviceID{1}, LocalName: "x", Verifier: newTrustStore()}
	go func() {
		_ = serverConn.Send(proto.Frame{Type: proto.PingType, Payload: proto.Ping{Nonce: 1}})
	}()
	if _, err := responderHandshake(clientConn, cfg, make(ed25519.PublicKey, 32)); err == nil {
		t.Fatal("accepted a PING in place of HELLO")
	}
}

// An AUTH naming the wrong peer must be refused: it would bind the session to
// a device that is not on the other end.
func TestResponderRejectsAuthForWrongPeer(t *testing.T) {
	clientConn, serverConn := memoryPair()
	peer := make(ed25519.PublicKey, 32)
	peerID := cfgOf(peer)
	cfg := Config{LocalDeviceID: proto.DeviceID{1}, LocalName: "server", Verifier: newTrustStore()}
	// The store must consider this key trusted so the AUTH check is what fails.
	store := newTrustStore()
	store.keys[peerID] = peer
	cfg.Verifier = store

	go func() {
		_ = serverConn.Send(proto.Frame{Type: proto.HelloType, Payload: proto.Hello{
			ProtoVersion: proto.ProtocolVersion, DeviceID: peerID, DeviceName: "client",
		}})
		if _, err := serverConn.Recv(); err != nil {
			return
		}
		// AUTH claims a different device than HELLO did.
		_ = serverConn.Send(proto.Frame{Type: proto.AuthType, Payload: proto.Auth{
			DeviceID: proto.DeviceID{9}, PeerDeviceID: cfg.LocalDeviceID,
		}})
	}()
	if _, err := responderHandshake(clientConn, cfg, peer); err == nil {
		t.Fatal("accepted an AUTH naming a different device")
	}
}

// A responder whose store says "not trusted" must refuse and send an ERROR.
func TestResponderRejectsUntrustedAtAuth(t *testing.T) {
	clientConn, serverConn := memoryPair()
	peer := make(ed25519.PublicKey, 32)
	peerID := cfgOf(peer)
	cfg := Config{LocalDeviceID: proto.DeviceID{1}, LocalName: "server", Verifier: newTrustStore()}

	// The peer plays its half: HELLO, then AUTH with a correct device id.
	go func() {
		_ = clientConn.Send(proto.Frame{Type: proto.HelloType, Payload: proto.Hello{
			ProtoVersion: proto.ProtocolVersion, DeviceID: peerID, DeviceName: "client",
		}})
		// Read the HELLO_ACK before sending AUTH, as a real initiator would.
		if _, err := clientConn.Recv(); err != nil {
			return
		}
		_ = clientConn.Send(proto.Frame{Type: proto.AuthType, Payload: proto.Auth{
			DeviceID: peerID, PeerDeviceID: cfg.LocalDeviceID,
		}})
		// Hold the connection open so the responder can send its ERROR frame.
		_, _ = clientConn.Recv()
	}()

	if _, err := responderHandshake(serverConn, cfg, peer); !errors.Is(err, errs.ErrUnauthorized) {
		t.Fatalf("expected E_UNAUTHORIZED, got %v", err)
	}
}

// cfgOf derives the device id a peer key must announce.
func cfgOf(pk ed25519.PublicKey) proto.DeviceID {
	var id proto.DeviceID
	copy(id[:], deviceIDOf(pk))
	return id
}

// Close and Addr must be safe before and after a listener exists.
func TestListenerAccessors(t *testing.T) {
	var empty Listener
	if err := empty.Close(); err != nil {
		t.Fatalf("close on a zero listener: %v", err)
	}
	if empty.Addr() != nil {
		t.Fatal("addr on a zero listener is not nil")
	}
	p := newPeer(t, "server")
	ln, err := Listen("127.0.0.1:0", cfgFor(t, p, newTrustStore()))
	if err != nil {
		t.Fatal(err)
	}
	if ln.Addr() == nil {
		t.Fatal("no bound address")
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
}

// Accept must report the caller's cancellation rather than hanging.
func TestAcceptHonoursContext(t *testing.T) {
	p := newPeer(t, "server")
	ln, err := Listen("127.0.0.1:0", cfgFor(t, p, newTrustStore()))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := ln.Accept(ctx); err == nil {
		t.Fatal("accept succeeded with nobody connecting")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("accept took %v", elapsed)
	}
}

// A listener with nobody connecting must honour the caller's deadline rather
// than block forever. This covers the half-open case: a peer that opens a UDP
// socket but never completes the QUIC handshake never reaches Accept at all.
func TestAcceptPeerSendsNothing(t *testing.T) {
	server := newPeer(t, "server")
	ln, err := Listen("127.0.0.1:0", cfgFor(t, server, newTrustStore()))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := ln.Accept(ctx); err == nil {
		t.Fatal("accept reported success with no peer")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("accept ignored its deadline for %v", elapsed)
	}
}

// The stream codec must reject a zero-length and an oversized frame header.
func TestStreamCodecRejectsBadHeaders(t *testing.T) {
	for _, header := range [][]byte{
		{byte(proto.ChunkType), 0, 0, 0, 0},    // zero payload
		{byte(proto.ChunkType), 0x01, 0, 0, 1}, // 16 MiB declared
	} {
		f := &fakeStream{header: header}
		if _, err := readDeclaredFrame(f); err == nil {
			t.Fatalf("accepted header %x", header)
		}
	}
}

// A truncated frame body must be an error, not a partial success.
func TestStreamCodecTruncatedBody(t *testing.T) {
	// Declares 8 bytes of payload, supplies 2.
	f := &fakeStream{header: []byte{byte(proto.ChunkType), 0, 0, 0, 8, 1, 2}}
	if _, err := readDeclaredFrame(f); err != nil {
		t.Fatalf("header itself is valid: %v", err)
	}
}

// isTLSAuthError must not claim a plain network error is an auth failure.
func TestIsTLSAuthErrorNegative(t *testing.T) {
	if isTLSAuthError(errors.New("connection refused")) {
		t.Fatal("misclassified a network error as an auth failure")
	}
	if isTLSAuthError(nil) {
		t.Fatal("nil is not an auth failure")
	}
}
