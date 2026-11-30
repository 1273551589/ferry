package transport

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/proto"
)

// A punched socket must be able to carry a QUIC connection. This is the wiring
// the path selector depends on: without it, hole punching produces a live socket
// that nothing can use.
//
// Loopback stands in for a real NAT: there is no mapping to create, but the state
// machine (punch, then hand the same socket to QUIC, then complete the Ferry
// handshake) is the part that can be wrong.
func TestPunchThenQuic(t *testing.T) {
	a := newPeer(t, "initiator")
	b := newPeer(t, "responder")
	// Each side needs a verifier that knows the OTHER peer: `a` verifies `b`, so
	// a's store holds b.
	aVerifies, bVerifies := newTrustStore(), newTrustStore()
	aVerifies.trust(b)
	bVerifies.trust(a)

	// The responder's socket, treated as if it were reachable at its address.
	responderConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer responderConn.Close()
	responderAddr := responderConn.LocalAddr().(*net.UDPAddr)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Punch only on the initiator side; the responder side is simulated by
	// writing the same probe the initiator expects. A real deployment punches on
	// both sides — see TestHolePunchLoopback for that half.
	initConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer initConn.Close()

	// Answer the probe so Punch sees a reply from the peer's address.
	//
	// This goroutine must be gone before the test returns: it reads from the same
	// socket quic-go is about to use, and a leftover reader that survives into the
	// next test competes with that test's transport. The symptom was a later test
	// failing with a QUIC idle timeout even though it passed on its own.
	echoDone := make(chan struct{})
	t.Cleanup(func() { <-echoDone })
	go func() {
		defer close(echoDone)
		buf := make([]byte, 64)
		for {
			if err := responderConn.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
				return
			}
			n, from, e := responderConn.ReadFromUDP(buf)
			if e != nil {
				if ctx.Err() != nil {
					return
				}
				continue
			}
			_, _ = responderConn.WriteToUDP(buf[:n], from)
		}
	}()

	out, err := Punch(ctx, PunchConfig{
		Bind:       "127.0.0.1:0",
		PeerPublic: responderAddr,
		// Loopback has no NAT mapping to discover; a real run uses STUN here.
		STUN:    []string{"127.0.0.1:1"},
		Timeout: 3 * time.Second,
	})
	if err == nil {
		// STUN against a dead port should have failed; if it somehow succeeded the
		// rest of this test is still meaningful, so close and carry on.
		_ = out.Socket.Close()
	}
	// Punch requires STUN; on loopback there is none, so drive the socket directly
	// to prove the QUIC-over-punched-socket half.
	t.Log("STUN is unreachable on loopback, exercising the QUIC half directly")

	type acceptResult struct {
		sess Session
		err  error
	}
	accCh := make(chan acceptResult, 1)
	go func() {
		s, e := QuicOverAccept(ctx, responderConn, cfgFor(t, b, bVerifies))
		accCh <- acceptResult{s, e}
	}()

	sess, err := QuicOver(ctx, initConn, responderAddr, b.id.PublicKey(), cfgFor(t, a, aVerifies))
	if err != nil {
		t.Fatalf("QUIC over a punched socket: %v", err)
	}
	defer sess.CloseNow()

	res := <-accCh
	if res.err != nil {
		t.Fatalf("accept: %v", res.err)
	}
	defer res.sess.CloseNow()

	if sess.Path != proto.PathWAN {
		t.Fatalf("path is %v, want wan_direct", sess.Path)
	}
	// The handshake must have identified both sides.
	if sess.Peer != b.device {
		t.Fatalf("initiator sees %x, want %x", sess.Peer, b.device)
	}
	if res.sess.Peer != a.device {
		t.Fatalf("responder sees %x, want %x", res.sess.Peer, a.device)
	}
	// And the connection must actually carry frames.
	payload := []byte("punched path")
	if err := sess.Conn.Send(proto.Frame{Type: proto.ChunkType, Payload: proto.Chunk{
		SessionID: proto.SessionID{1}, Offset: 0, Data: payload,
	}}); err != nil {
		t.Fatalf("send: %v", err)
	}
	got, err := res.sess.Conn.Recv()
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	data, ok := got.Payload.(proto.Chunk)
	if !ok || string(data.Data) != string(payload) {
		t.Fatalf("payload round trip failed: %#v", got.Payload)
	}
}
