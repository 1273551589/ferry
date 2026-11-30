package transport

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
)

// PunchConfig describes one side of a hole-punching attempt.
type PunchConfig struct {
	// Bind is the local address the socket binds to, usually ":0" for an
	// ephemeral port: the NAT mapping is what matters, not the local port.
	Bind string
	// PeerPublic is the address the peer's STUN query reported. This is the
	// address we send to; it is usually wrong for symmetric NATs, which is why
	// hole punching fails there rather than producing a broken connection.
	PeerPublic *net.UDPAddr
	// STUN lists servers used to learn our own mapping. Empty means "use the
	// defaults".
	STUN []string
	// Timeout bounds both the STUN queries and the punching.
	Timeout time.Duration
}

// PunchOutcome reports what happened, including the mapping, so a caller can
// decide whether the path is worth using.
type PunchOutcome struct {
	// Socket is the punching socket, now connected. It must be handed to
	// QuicOver or closed by the caller.
	Socket *net.UDPConn
	// Peer is the address the peer's packets actually came from, which can differ
	// from PeerPublic (a symmetric NAT gives every destination a different port).
	Peer *net.UDPAddr
	// Local is our own public mapping as STUN reported it.
	Local MappedAddress
	// RTT is the first round trip measured during punching.
	RTT time.Duration
}

// Punch opens a UDP path to a peer behind NAT.
//
// The sequence matters and is the whole trick:
//
//  1. Bind a socket and ask STUN what mapping the NAT created for it.
//  2. Send to the peer's advertisement while the peer sends to ours. Neither
//     NAT will admit an inbound packet until an outbound packet has created the
//     mapping, so the sends have to overlap — there is no ordering that works.
//  3. Keep the socket. A NAT mapping lives as long as traffic keeps using it,
//     so this socket is the path; opening a second one would create a different
//     mapping and start over.
//
// A symmetric NAT defeats this: it allocates a new port per destination, so the
// peer never learns the right one. The failure is a timeout, which is the honest
// answer — better than reporting a path that cannot carry a packet.
func Punch(ctx context.Context, cfg PunchConfig) (PunchOutcome, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if cfg.PeerPublic == nil {
		return PunchOutcome{}, errs.ErrInternal.WithHint("punch needs the peer's public address")
	}
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(ctx, "udp4", cfg.Bind)
	if err != nil {
		return PunchOutcome{}, errs.ErrDiskIO.Wrap(err)
	}
	conn, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return PunchOutcome{}, errs.ErrInternal.WithHint("expected a UDP socket")
	}

	// Learn our own mapping first: the peer needs it, and if STUN fails there is
	// no point sending anything.
	servers := cfg.STUN
	if len(servers) == 0 {
		servers = DefaultSTUNServers
	}
	var mapped MappedAddress
	var lastErr error
	for _, srv := range servers {
		m, e := DiscoverMapping(conn, srv, timeout/2)
		if e == nil {
			mapped = m
			lastErr = nil
			break
		}
		lastErr = e
	}
	if lastErr != nil {
		_ = conn.Close()
		return PunchOutcome{}, errs.ErrTimeout.Wrap(lastErr)
	}

	res, err := HolePunch(conn, cfg.PeerPublic, Magic{}, timeout)
	if err != nil {
		_ = conn.Close()
		return PunchOutcome{}, err
	}
	// Drain whatever the punch left in the receive buffer before QUIC takes over.
	//
	// The punch and the peer's punch both send 16-byte probes, and the linger
	// keeps them coming for a moment. quic-go's first act on the socket is to read
	// a datagram and parse it as QUIC: a leftover probe is not QUIC, so the packet
	// is dropped and — with a short handshake timeout — the connection never
	// starts. The symptom is a successful punch followed by a QUIC timeout, which
	// looks like the punch failed.
	DrainSocket(conn)

	return PunchOutcome{Socket: conn, Peer: res.PeerAddr, Local: mapped, RTT: res.RTT}, nil
}

// QuicOver runs a QUIC client over an already-punched socket.
//
// This is why Punch hands back the socket instead of closing it: a NAT mapping is
// tied to the 5-tuple, so a new socket would be a new mapping and the peer would
// have to learn a new port. The QUIC connection has to ride the socket that was
// just punched open.
func QuicOver(ctx context.Context, conn *net.UDPConn, remote *net.UDPAddr, peer ed25519.PublicKey, cfg Config) (Session, error) {
	if conn == nil {
		return Session{}, errs.ErrInternal.WithHint("no socket to run QUIC over")
	}
	if cfg.Identity == nil {
		return Session{}, errs.ErrIdentity.Wrap(errors.New("no local identity"))
	}
	if cfg.Verifier == nil {
		return Session{}, errs.ErrUnauthorized.Wrap(errors.New("no peer verifier"))
	}
	if len(peer) != ed25519.PublicKeySize {
		return Session{}, errs.ErrIdentity.Wrap(errors.New("peer key must be 32 bytes"))
	}
	trusted, err := cfg.Verifier.VerifyPeer(cfg.peerIDFor(peer), peer)
	if err != nil {
		return Session{}, err
	}
	if !trusted {
		return Session{}, errs.ErrUnauthorized.WithHint("refusing to dial an untrusted device")
	}

	if remote == nil {
		return Session{}, errs.ErrInternal.WithHint("no remote address for the punched socket")
	}
	tr := &quic.Transport{Conn: conn}
	qc, err := tr.Dial(ctx, remote, pinnedTLS(cfg.Identity, peer), quicConfig(cfg.timeout()))
	if err != nil {
		if isTLSAuthError(err) {
			return Session{}, errs.ErrUnauthorized.WithHint("peer rejected our certificate: " + err.Error()).Wrap(err)
		}
		return Session{}, errs.ErrTimeout.Wrap(err)
	}
	stream, err := qc.OpenStreamSync(ctx)
	if err != nil {
		_ = qc.CloseWithError(0x02, "no stream")
		if isTLSAuthError(err) {
			return Session{}, errs.ErrUnauthorized.WithHint("peer rejected our certificate: " + err.Error()).Wrap(err)
		}
		return Session{}, errs.ErrTimeout.Wrap(err)
	}
	sess, err := initiatorHandshake(newStreamCodec(stream), cfg, peer)
	if err != nil {
		_ = qc.CloseWithError(0x03, "handshake failed")
		return Session{}, err
	}
	sess.Path = proto.PathWAN
	// Close must release the Transport, not just the connection.
	//
	// The Transport owns a read loop on the socket. Closing only the QUIC
	// connection leaves that loop running and the socket held; after a few
	// upgrades in one process the leftovers interfere with new ones, which showed
	// up as the third upgrade in a row timing out after a minute.
	sess.Close = func() error {
		err := qc.CloseWithError(0, "")
		_ = tr.Close()
		return err
	}
	if cfg.OnHandshake != nil {
		cfg.OnHandshake(sess.Peer)
	}
	return sess, nil
}

// QuicOverAccept is the listener half: it waits for one QUIC connection on a
// punched socket and completes the Ferry handshake.
func QuicOverAccept(ctx context.Context, conn *net.UDPConn, cfg Config) (Session, error) {
	if conn == nil {
		return Session{}, errs.ErrInternal.WithHint("no socket to accept on")
	}
	if cfg.Identity == nil || cfg.Verifier == nil {
		return Session{}, errs.ErrIdentity.Wrap(errors.New("identity and verifier are both required"))
	}
	tr := &quic.Transport{Conn: conn}
	ln, err := tr.Listen(acceptorTLS(cfg.Identity, cfg.Verifier), quicConfig(cfg.timeout()))
	if err != nil {
		return Session{}, errs.ErrDiskIO.Wrap(err)
	}
	return acceptOnListener(ctx, ln, tr, cfg)
}

// acceptOnListener completes one Ferry session on an established QUIC listener.
func acceptOnListener(ctx context.Context, ln *quic.Listener, tr *quic.Transport, cfg Config) (Session, error) {
	defer ln.Close()
	qc, err := ln.Accept(ctx)
	if err != nil {
		if isTLSAuthError(err) {
			return Session{}, errs.ErrUnauthorized.WithHint("peer certificate was rejected")
		}
		return Session{}, errs.ErrTimeout.Wrap(err)
	}
	pk, err := peerKeyOf(qc)
	if err != nil {
		_ = qc.CloseWithError(0x01, "unauthenticated peer")
		return Session{}, err
	}
	stream, err := qc.AcceptStream(ctx)
	if err != nil {
		_ = qc.CloseWithError(0x02, "no stream")
		return Session{}, errs.ErrTimeout.Wrap(err)
	}
	sess, err := responderHandshake(newStreamCodec(stream), cfg, pk)
	if err != nil {
		_ = qc.CloseWithError(0x03, "handshake failed")
		return Session{}, err
	}
	sess.Path = proto.PathWAN
	sess.Close = func() error {
		err := qc.CloseWithError(0, "")
		_ = tr.Close()
		return err
	}
	if cfg.OnHandshake != nil {
		cfg.OnHandshake(sess.Peer)
	}
	return sess, nil
}

// QuicOverAcceptStarted is QuicOverAccept that reports when the transport is
// listening, so a caller can order a punch after it.
//
// This exists because of an observed failure: a punch probe delivered before
// quic-go's read loop starts is datagram nobody reads, and on a short handshake
// timeout the connection fails as if the punch had not worked.
func QuicOverAcceptStarted(ctx context.Context, conn *net.UDPConn, cfg Config, started chan<- struct{}) (Session, error) {
	if conn == nil {
		return Session{}, errs.ErrInternal.WithHint("no socket to accept on")
	}
	if cfg.Identity == nil || cfg.Verifier == nil {
		return Session{}, errs.ErrIdentity.Wrap(errors.New("identity and verifier are both required"))
	}
	tr := &quic.Transport{Conn: conn}
	ln, err := tr.Listen(acceptorTLS(cfg.Identity, cfg.Verifier), quicConfig(cfg.timeout()))
	if err != nil {
		return Session{}, errs.ErrDiskIO.Wrap(err)
	}
	close(started)
	return acceptOnListener(ctx, ln, tr, cfg)
}

// DrainSocket discards datagrams already buffered on a socket.
//
// It reads until a read would block, which is the only way to know the buffer is
// empty: there is no "how many datagrams are waiting" call. The deadline is then
// cleared, because quic-go sets its own and inheriting a stale one makes the
// first handshake read fail immediately.
func DrainSocket(conn *net.UDPConn) {
	buf := make([]byte, 2048)
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	for i := 0; i < 64; i++ {
		if err := conn.SetReadDeadline(time.Now().Add(time.Millisecond)); err != nil {
			return
		}
		if _, _, err := conn.ReadFromUDP(buf); err != nil {
			return
		}
	}
}
