package transport

import (
	"context"
	"net"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
)

// UpgradeToDirect tries to replace a relay session with a punched direct one.
//
// The relay is already carrying frames, so this is an optimisation: if it fails,
// the caller keeps using the relay and the user notices nothing but latency. That
// shapes every decision here — short timeouts, no retries, and a returned nil
// session is a normal outcome rather than an error.
//
// The exchange rides the relay because that is the only channel both peers share
// before a direct path exists. It is encrypted end to end (Noise), so the relay
// sees a PathHint it cannot read.
//
// Both sides must call this, and the roles matter:
//   - initiator sends its hint, waits for the peer's, then punches and speaks QUIC
//   - responder sends its hint, waits for the peer's, starts listening, then punches
//
// The responder must have its QUIC listener reading *before* it punches: a probe
// that arrives first is a datagram nobody consumes, and the handshake then times
// out as though the punch had failed. That ordering is the whole reason this is a
// single function rather than two.
func UpgradeToDirect(ctx context.Context, relay Codec, cfg Config, isResponder bool, peerKey []byte) (Session, error) {
	return upgradeToDirectBind(ctx, relay, cfg, isResponder, peerKey, "0.0.0.0:0")
}

// upgradeToDirectBind is UpgradeToDirect with an explicit bind address, so a test
// on loopback can advertise something reachable.
func upgradeToDirectBind(ctx context.Context, relay Codec, cfg Config, isResponder bool, peerKey []byte, bindAddr string) (Session, error) {
	if relay == nil {
		return Session{}, errs.ErrInternal.WithHint("upgrade needs the relay session")
	}
	timeout := PunchTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if left := time.Until(deadline); left < timeout {
			timeout = left
		}
	}

	// Bind and learn our mapping before sending anything: the hint has to carry an
	// address the peer can actually reach.
	pc, err := net.ListenPacket("udp4", bindAddr)
	if err != nil {
		return Session{}, errs.ErrDiskIO.Wrap(err)
	}
	conn, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return Session{}, errs.ErrInternal.WithHint("expected a UDP socket")
	}
	// The socket is handed to QUIC on success and closed here on any failure.
	keep := false
	defer func() {
		if !keep {
			_ = conn.Close()
		}
	}()

	var mapped MappedAddress
	// A loopback bind has no NAT to learn a mapping from, and asking STUN about it
	// burns the whole timeout: the query goes out on an interface that cannot reach
	// the server. Skip straight to the local address, which is what a loopback peer
	// can actually reach.
	if local, ok := conn.LocalAddr().(*net.UDPAddr); ok && local.IP.IsLoopback() {
		mapped = MappedAddress{IP: local.IP, Port: local.Port}
	} else {
		for _, srv := range DefaultSTUNServers {
			m, merr := DiscoverMapping(conn, srv, timeout/2)
			if merr == nil {
				mapped = m
				break
			}
		}
	}
	// A hint with no address is still worth sending: it tells the peer we tried,
	// so it does not wait the full timeout for a message that will never come.
	hint := proto.PathHint{Version: 1}
	if mapped.IP != nil {
		hint.IP = mapped.IP.To4()
		hint.Port = uint16(mapped.Port)
	}
	if err := relay.Send(proto.Frame{Type: proto.PathHintType, Payload: hint}); err != nil {
		return Session{}, errs.ErrTimeout.Wrap(err)
	}

	// Read the peer's hint. Anything else on the stream belongs to the transfer
	// protocol and must be put back, which this Conn cannot do — so the caller
	// runs the upgrade before any transfer frame is sent.
	peerHint, err := readPathHint(ctx, relay)
	if err != nil {
		return Session{}, err
	}
	if peerHint.IP == nil || len(peerHint.IP) != 4 {
		return Session{}, errs.ErrTimeout.WithHint("peer could not learn its own mapping")
	}
	peerAddr := &net.UDPAddr{IP: net.IP(peerHint.IP), Port: int(peerHint.Port)}

	if isResponder {
		// Listener first, punch second. See the doc comment.
		// Punch first, listen second — the opposite of what this used to do.
		//
		// quic.Transport's documented contract: once a PacketConn is handed to a
		// Transport, it is invalid to call ReadFrom or WriteTo on it. Starting the
		// listener first and then punching broke that contract, and the two readers
		// ate each other's datagrams: measured 8 handshake-sized datagrams in, 4
		// arrived. It showed up as "the punch worked but the connection never came
		// up", intermittently, depending on which loop read first.
		//
		// Listening after the punch is safe because the initiator keeps sending for
		// punchLinger after it sees our reply, which covers the gap until Accept
		// starts reading.
		if _, perr := HolePunch(conn, peerAddr, Magic{}, timeout); perr != nil {
			return Session{}, perr
		}
		DrainSocket(conn)
		sess, aerr := QuicOverAccept(ctx, conn, cfg)
		if aerr != nil {
			return Session{}, aerr
		}
		keep = true
		return sess, nil
	}

	// Punch on the socket that was advertised, not on a new one.
	//
	// A NAT mapping belongs to the 5-tuple, so dialling from a fresh socket (even
	// on the same local port, assuming it could even rebind) is a different
	// mapping and the peer would be aiming at a port nothing owns.
	res, perr := HolePunch(conn, peerAddr, Magic{}, timeout)
	if perr != nil {
		return Session{}, perr
	}
	DrainSocket(conn)

	sess, qerr := QuicOver(ctx, conn, res.PeerAddr, peerKey, cfg)
	if qerr != nil {
		return Session{}, qerr
	}
	keep = true
	return sess, nil
}

// readPathHint waits for the peer's hint, ignoring anything that is not one.
//
// Recv blocks, so the wait runs in a goroutine and the timeout is enforced with a
// select. The first version polled a deadline before each Recv, which is no
// timeout at all when Recv itself never returns — it hung the whole test binary
// for the full package timeout instead of failing in four seconds.
func readPathHint(ctx context.Context, relay Codec) (proto.PathHint, error) {
	type result struct {
		hint proto.PathHint
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		f, err := relay.Recv()
		if err != nil {
			ch <- result{err: errs.ErrTimeout.WithHint("no path hint from the peer")}
			return
		}
		h, ok := f.Payload.(proto.PathHint)
		if !ok || f.Type != proto.PathHintType {
			// Another frame type arrived first. Dropping it would corrupt the
			// transfer, so this is a hard error: the caller must run the upgrade
			// before any transfer frame is in flight.
			ch <- result{err: errs.ErrFrame.WithHint("unexpected frame before the path hint")}
			return
		}
		ch <- result{hint: h}
	}()
	select {
	case r := <-ch:
		return r.hint, r.err
	case <-ctx.Done():
		return proto.PathHint{}, errs.ErrTimeout.WithHint("no path hint from the peer").Wrap(ctx.Err())
	}
}
