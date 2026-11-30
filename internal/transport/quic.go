package transport

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"crypto/tls"

	"github.com/quic-go/quic-go"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
	"github.com/zeebo/blake3"
)

// DeviceIDOf exposes the derivation so callers that hold a raw public key — the
// CLI resolving a --peer-key — can compute the same id the handshake will.
func DeviceIDOf(pk ed25519.PublicKey) proto.DeviceID {
	var id proto.DeviceID
	copy(id[:], deviceIDOf(pk))
	return id
}

// deviceIDOf is the docs/02 rule: the low 8 bytes of BLAKE3(pubkey). It must be
// byte-identical to internal/identity.DeviceID, which is asserted by a test.
func deviceIDOf(pk ed25519.PublicKey) []byte {
	h := blake3.Sum256(pk)
	out := make([]byte, 8)
	copy(out, h[:8])
	return out
}

// Listener accepts Ferry connections.
type Listener struct {
	ln  *quic.Listener
	cfg Config
}

// Listen binds a QUIC listener. addr should be the configured listen port; use
// "0.0.0.0:<port>" for a dual-stack LAN listener.
func Listen(addr string, cfg Config) (*Listener, error) {
	if cfg.Identity == nil {
		return nil, errs.ErrIdentity.Wrap(errors.New("no local identity"))
	}
	if cfg.Verifier == nil {
		return nil, errs.ErrUnauthorized.Wrap(errors.New("no peer verifier: every peer would be accepted"))
	}
	// The acceptor resolves trust by lookup instead of by a single pin, because
	// it does not know which device will call.
	ln, err := quic.ListenAddr(addr, acceptorTLS(cfg.Identity, cfg.Verifier), quicConfig(cfg.timeout()))
	if err != nil {
		return nil, errs.ErrDiskIO.Wrap(err)
	}
	return &Listener{ln: ln, cfg: cfg}, nil
}

func quicConfig(timeout time.Duration) *quic.Config {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &quic.Config{
		MaxIdleTimeout:        MaxIdleTimeout,
		HandshakeIdleTimeout:  timeout,
		MaxIncomingStreams:    64,
		MaxIncomingUniStreams: 8,
		KeepAlivePeriod:       20 * time.Second,
	}
}

// Accept waits for one connection to finish the Ferry handshake.
func (l *Listener) Accept(ctx context.Context) (Session, error) {
	conn, err := l.ln.Accept(ctx)
	if err != nil {
		// A peer that fails certificate verification is rejected during the QUIC
		// handshake, so the error arrives here rather than on a stream. Mapping it
		// to a timeout would turn "not trusted" into "network is slow".
		if isTLSAuthError(err) {
			return Session{}, errs.ErrUnauthorized.WithHint("peer certificate was rejected")
		}
		return Session{}, errs.ErrTimeout.Wrap(err)
	}
	// The certificate was already checked against the pinned key chosen in the
	// TLS callback; pull the verified key out of the connection state. If the
	// peer's certificate was refused, the handshake is already over and quic-go
	// hands us a connection whose state has no peer certificates.
	pk, err := peerKeyOf(conn)
	if err != nil {
		// Wait for the peer's stream or for the connection to fail, whichever
		// happens first. Without this the rejection would surface only after the
		// caller's context expires, which looks like a network problem.
		select {
		case <-conn.Context().Done():
			_ = conn.CloseWithError(0x01, "unauthenticated peer")
			return Session{}, errs.ErrUnauthorized.WithHint("peer certificate was rejected")
		case <-ctx.Done():
			_ = conn.CloseWithError(0x01, "unauthenticated peer")
			return Session{}, errs.ErrTimeout.Wrap(ctx.Err())
		default:
			_ = conn.CloseWithError(0x01, "unauthenticated peer")
			return Session{}, err
		}
	}
	// A peer that failed the handshake never opens a stream, and AcceptStream
	// would then block until the caller's context expires. Race it against the
	// connection's own lifetime so a refusal is reported immediately as an
	// authorization failure instead of a timeout.
	type streamResult struct {
		stream *quic.Stream
		err    error
	}
	// The wait for a stream is bounded separately from the caller's budget.
	//
	// A peer that fails the handshake never opens one, so waiting on the caller's
	// context means a rejected probe occupies the listener for its whole deadline —
	// ten minutes for `ferry listen` — and reports E_TIMEOUT, which reads as "the
	// network is slow" rather than "that device is not trusted". Two seconds is
	// generous for a peer that has already completed the QUIC handshake.
	streamCtx, streamCancel := context.WithTimeout(ctx, streamWait)
	defer streamCancel()
	streamCh := make(chan streamResult, 1)
	go func() {
		st, serr := conn.AcceptStream(streamCtx)
		streamCh <- streamResult{stream: st, err: serr}
	}()
	var stream *quic.Stream
	select {
	case res := <-streamCh:
		stream, err = res.stream, res.err
	case <-conn.Context().Done():
		streamCancel()
		<-streamCh // join: the goroutine must not outlive this call
		_ = conn.CloseWithError(0x02, "no stream")
		return Session{}, errs.ErrUnauthorized.WithHint("peer failed the handshake")
	case <-ctx.Done():
		streamCancel()
		<-streamCh
		_ = conn.CloseWithError(0x02, "no stream")
		return Session{}, errs.ErrTimeout.Wrap(ctx.Err())
	}
	if err != nil {
		_ = conn.CloseWithError(0x02, "no stream")
		if isTLSAuthError(err) {
			return Session{}, errs.ErrUnauthorized.WithHint("peer failed certificate verification")
		}
		return Session{}, errs.ErrTimeout.Wrap(err)
	}
	codec := newStreamCodec(stream)
	sess, err := responderHandshake(codec, l.cfg, pk)
	if err != nil {
		_ = conn.CloseWithError(0x03, "handshake failed")
		return Session{}, err
	}
	sess.Close = func() error { return conn.CloseWithError(0, "") }
	if l.cfg.OnHandshake != nil {
		l.cfg.OnHandshake(sess.Peer)
	}
	return sess, nil
}

// Close stops accepting new connections.
func (l *Listener) Close() error {
	if l.ln == nil {
		return nil
	}
	return l.ln.Close()
}

// Addr reports the bound address, useful when the port was chosen by the OS.
func (l *Listener) Addr() net.Addr {
	if l.ln == nil {
		return nil
	}
	return l.ln.Addr()
}

// Dial establishes a connection to a trusted peer and completes the handshake.
func Dial(ctx context.Context, addr string, cfg Config, peer ed25519.PublicKey) (Session, error) {
	if cfg.Identity == nil {
		return Session{}, errs.ErrIdentity.Wrap(errors.New("no local identity"))
	}
	if cfg.Verifier == nil {
		return Session{}, errs.ErrUnauthorized.Wrap(errors.New("no peer verifier"))
	}
	if len(peer) != ed25519.PublicKeySize {
		return Session{}, errs.ErrIdentity.Wrap(errors.New("peer key must be 32 bytes"))
	}
	// Refuse to dial a key the store does not trust. Checking before the network
	// keeps an untrusted target from learning that we exist.
	trusted, err := cfg.Verifier.VerifyPeer(cfg.peerIDFor(peer), peer)
	if err != nil {
		return Session{}, err
	}
	if !trusted {
		return Session{}, errs.ErrUnauthorized.WithHint("refusing to dial an untrusted device")
	}
	conn, err := quic.DialAddr(ctx, addr, pinnedTLS(cfg.Identity, peer), quicConfig(cfg.timeout()))
	if err != nil {
		// A TLS alert means the peer refused us; reporting it as a timeout would
		// hide a trust problem behind an availability problem.
		if isTLSAuthError(err) {
			return Session{}, errs.ErrUnauthorized.WithHint("peer rejected our certificate: " + err.Error()).Wrap(err)
		}
		return Session{}, errs.ErrTimeout.Wrap(err)
	}
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		_ = conn.CloseWithError(0x02, "no stream")
		// The connection can still fail here: quic-go reports a peer's TLS alert
		// lazily, when the first stream operation touches the connection.
		if isTLSAuthError(err) {
			return Session{}, errs.ErrUnauthorized.WithHint("peer rejected our certificate: " + err.Error()).Wrap(err)
		}
		return Session{}, errs.ErrTimeout.Wrap(err)
	}
	codec := newStreamCodec(stream)
	sess, err := initiatorHandshake(codec, cfg, peer)
	if err != nil {
		_ = conn.CloseWithError(0x03, "handshake failed")
		return Session{}, err
	}
	sess.Close = func() error { return conn.CloseWithError(0, "") }
	if cfg.OnHandshake != nil {
		cfg.OnHandshake(sess.Peer)
	}
	return sess, nil
}

// streamWait bounds how long a connected peer has to open its first stream.
const streamWait = 2 * time.Second

// peerKeyOf extracts the Ed25519 key the peer proved possession of.
func peerKeyOf(conn *quic.Conn) (ed25519.PublicKey, error) {
	state := conn.ConnectionState()
	if len(state.TLS.PeerCertificates) == 0 {
		return nil, errs.ErrIdentity.Wrap(errors.New("no peer certificate"))
	}
	pk, ok := state.TLS.PeerCertificates[0].PublicKey.(ed25519.PublicKey)
	if !ok {
		return nil, errs.ErrIdentity.Wrap(errors.New("peer key is not Ed25519"))
	}
	return pk, nil
}

// streamCodec turns a QUIC stream into the frame-level Codec the handshake and
// scheduler expect.
type streamCodec struct {
	stream *quic.Stream
	mu     sync.Mutex
}

func newStreamCodec(s *quic.Stream) *streamCodec { return &streamCodec{stream: s} }

func (c *streamCodec) Send(f proto.Frame) error {
	b, err := f.MarshalBinary()
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.stream.Write(b); err != nil {
		if isTLSAuthError(err) {
			return errs.ErrUnauthorized.WithHint("peer rejected the handshake: " + err.Error()).Wrap(err)
		}
		return errs.ErrDiskIO.Wrap(err)
	}
	return nil
}

func (c *streamCodec) Recv() (proto.Frame, error) {
	var head [5]byte
	if _, err := io.ReadFull(c.stream, head[:]); err != nil {
		// Keep the underlying error reachable so the handshake can tell a TLS
		// rejection from a peer that simply closed the stream.
		if isTLSAuthError(err) {
			return proto.Frame{}, errs.ErrUnauthorized.WithHint("peer rejected the handshake: " + err.Error()).Wrap(err)
		}
		return proto.Frame{}, errs.ErrFrame.Wrap(err)
	}
	n := uint32(head[1])<<24 | uint32(head[2])<<16 | uint32(head[3])<<8 | uint32(head[4])
	if n == 0 || n > proto.MaxPayload {
		return proto.Frame{}, errs.ErrFrame.Wrap(fmt.Errorf("declared payload %d out of range", n))
	}
	buf := make([]byte, 5+int(n))
	copy(buf, head[:])
	if _, err := io.ReadFull(c.stream, buf[5:]); err != nil {
		return proto.Frame{}, errs.ErrFrame.Wrap(err)
	}
	var f proto.Frame
	if err := f.UnmarshalBinary(buf); err != nil {
		return proto.Frame{}, err
	}
	return f, nil
}

func (c *streamCodec) Close() error { return c.stream.Close() }

// readDeclaredFrame validates a frame header without reading the body. It is
// the guard the stream codec uses, exported to tests so the size check can be
// exercised without a live connection.
func readDeclaredFrame(r io.Reader) (uint32, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, errs.ErrFrame.Wrap(err)
	}
	n := uint32(head[1])<<24 | uint32(head[2])<<16 | uint32(head[3])<<8 | uint32(head[4])
	if n == 0 {
		return 0, errs.ErrFrame.Wrap(errors.New("empty payload"))
	}
	if n > proto.MaxPayload {
		return 0, errs.ErrFrame.Wrap(fmt.Errorf("declared payload %d exceeds %d", n, proto.MaxPayload))
	}
	return n, nil
}

// isTLSAuthError reports whether a dial failure was the peer rejecting our
// certificate rather than the network never answering.
func isTLSAuthError(err error) bool {
	if err == nil {
		return false
	}
	// quic-go wraps TLS failures as a CRYPTO_ERROR transport error whose code
	// carries the TLS alert. The type assertion in newer versions is
	// quic.TransportError; the string form is the fallback that older wrappers
	// and the remote-alert path produce.
	var alert *quic.TransportError
	if errors.As(err, &alert) {
		if alert.ErrorCode.IsCryptoError() {
			return true
		}
	}
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "CRYPTO_ERROR") ||
		strings.Contains(msg, "bad certificate") ||
		strings.Contains(msg, "unknown certificate") ||
		strings.Contains(msg, "tls:")
}
