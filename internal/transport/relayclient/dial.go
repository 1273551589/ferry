package relayclient

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"time"

	"crypto/tls"

	"github.com/quic-go/quic-go"
	"github.com/sleep/ferry/internal/errs"
	"github.com/zeebo/blake3"

	"github.com/sleep/ferry/internal/proto"
)

// joinMagic matches the relay's own framing. It is duplicated here rather than
// imported because relay/ must stay free of any dependency on the client side:
// the relay that understands the client is a relay that can be made to leak.
var joinMagic = []byte("FRLY1")

// StatusLen is the fixed-width line the relay writes once a pair exists.
const StatusLen = 32

// Config is what a client needs to use the relay.
type Config struct {
	// Addr is the relay's UDP address, host:port.
	Addr string
	// Token authenticates us to the relay operator.
	Token string
	// LocalKey is this device's identity, used as the Noise static key.
	LocalKey ed25519.PrivateKey
	// PeerPub is the pinned public key of the other device.
	PeerPub ed25519.PublicKey
	// SessionHint must be equal on both sides. It is derived from the two device
	// ids so no out-of-band exchange is needed.
	SessionHint [16]byte
	// Timeout bounds the whole connect, including the relay pairing wait.
	Timeout time.Duration
}

func (c Config) timeout() time.Duration {
	if c.Timeout <= 0 {
		return 30 * time.Second
	}
	return c.Timeout
}

// SessionHint derives the pairing hint from two device ids.
//
// Both sides compute the same value without agreeing on anything beforehand, and
// the relay still cannot tell which devices it is bridging: the hint is a hash of
// the two ids in sorted order, so it reveals neither.
func SessionHint(a, b proto.DeviceID) [16]byte {
	lo, hi := a, b
	if string(a[:]) > string(b[:]) {
		lo, hi = b, a
	}
	h := sha256.New()
	h.Write([]byte("ferry-relay-hint-v1"))
	h.Write(lo[:])
	h.Write(hi[:])
	var out [16]byte
	copy(out[:], h.Sum(nil))
	return out
}

// TargetHash is the value the relay uses to look up a peer without learning its
// id, per docs/02 §8.1.
func TargetHash(id proto.DeviceID) [32]byte {
	h := sha256.New()
	h.Write([]byte("ferry-relay-target-v1"))
	h.Write(id[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// Dial connects to the relay, waits to be paired, and completes a Noise
// handshake with the peer.
//
// The result is a Conn that speaks the same frames as a direct QUIC session, so
// the scheduler cannot tell the difference — except that closing it also closes
// the relay stream.
func Dial(ctx context.Context, cfg Config) (*Conn, error) {
	if cfg.Addr == "" {
		return nil, errs.ErrRelayDown.WithHint("no relay address configured")
	}
	if len(cfg.LocalKey) != ed25519.PrivateKeySize || len(cfg.PeerPub) != ed25519.PublicKeySize {
		return nil, errs.ErrIdentity.WithHint("relay dial needs both identities")
	}
	conn, err := quic.DialAddr(ctx, cfg.Addr, relayTLS(), relayQUIC())
	if err != nil {
		return nil, errs.ErrRelayDown.WithHint("cannot reach the relay: " + err.Error())
	}
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		_ = conn.CloseWithError(0x20, "no stream")
		return nil, errs.ErrRelayDown.Wrap(err)
	}
	if err := writeJoin(stream, cfg); err != nil {
		_ = conn.CloseWithError(0x21, "bad join")
		return nil, err
	}
	// The relay writes a fixed-width status once a partner exists. A read deadline
	// keeps a silent relay from holding the caller past its budget.
	_ = stream.SetReadDeadline(time.Now().Add(cfg.timeout()))
	status := make([]byte, StatusLen)
	if _, err := io.ReadFull(stream, status); err != nil {
		_ = conn.CloseWithError(0x22, "no status")
		return nil, errs.ErrRelayDown.WithHint("the relay did not pair us; is the peer online?")
	}
	if string(status[:2]) != "OK" {
		_ = conn.CloseWithError(0x23, "refused")
		return nil, errs.ErrRelayDown.WithHint("relay refused: " + string(status))
	}
	_ = stream.SetReadDeadline(time.Time{})

	closeAll := func() error {
		_ = stream.Close()
		return conn.CloseWithError(0, "")
	}
	// Noise runs over the paired stream. Everything the relay sees from here is
	// ciphertext with a length prefix.
	nc, err := Handshake(stream, cfg.LocalKey, cfg.PeerPub, closeAll)
	if err != nil {
		_ = closeAll()
		return nil, err
	}
	return nc, nil
}

// Accept is the responder side: join the relay and answer the peer's handshake.
func Accept(ctx context.Context, cfg Config) (*Conn, ed25519.PublicKey, error) {
	if cfg.Addr == "" {
		return nil, nil, errs.ErrRelayDown.WithHint("no relay address configured")
	}
	// The peer's key is required, not optional: accepting without it would let any
	// relay token holder complete the handshake.
	if len(cfg.PeerPub) != ed25519.PublicKeySize {
		return nil, nil, errs.ErrIdentity.WithHint("relay accept needs --peer-key")
	}
	conn, err := quic.DialAddr(ctx, cfg.Addr, relayTLS(), relayQUIC())
	if err != nil {
		return nil, nil, errs.ErrRelayDown.WithHint("cannot reach the relay: " + err.Error())
	}
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		_ = conn.CloseWithError(0x20, "no stream")
		return nil, nil, errs.ErrRelayDown.Wrap(err)
	}
	if err := writeJoin(stream, cfg); err != nil {
		_ = conn.CloseWithError(0x21, "bad join")
		return nil, nil, err
	}
	_ = stream.SetReadDeadline(time.Now().Add(cfg.timeout()))
	status := make([]byte, StatusLen)
	if _, err := io.ReadFull(stream, status); err != nil {
		_ = conn.CloseWithError(0x22, "no status")
		return nil, nil, errs.ErrRelayDown.WithHint("the relay did not pair us; is the peer online?")
	}
	if string(status[:2]) != "OK" {
		_ = conn.CloseWithError(0x23, "refused")
		return nil, nil, errs.ErrRelayDown.WithHint("relay refused: " + string(status))
	}
	_ = stream.SetReadDeadline(time.Time{})

	closeAll := func() error {
		_ = stream.Close()
		return conn.CloseWithError(0, "")
	}
	nc, peer, err := AcceptHandshake(stream, cfg.LocalKey, cfg.PeerPub, closeAll)
	if err != nil {
		_ = closeAll()
		return nil, nil, err
	}
	return nc, peer, nil
}

// writeJoin sends the header the relay parses: magic, token length, hint, target
// hash, token.
func writeJoin(w io.Writer, cfg Config) error {
	if len(cfg.Token) == 0 || len(cfg.Token) > 512 {
		return errs.ErrRelayDown.WithHint("relay token length is out of range")
	}
	buf := make([]byte, 0, len(joinMagic)+2+16+32+len(cfg.Token))
	buf = append(buf, joinMagic...)
	var l [2]byte
	binary.BigEndian.PutUint16(l[:], uint16(len(cfg.Token)))
	buf = append(buf, l[:]...)
	buf = append(buf, cfg.SessionHint[:]...)
	pub := cfg.LocalKey.Public().(ed25519.PublicKey)
	var selfID proto.DeviceID
	// BLAKE3(pub)[:8], the project-wide rule — not pub[:8]. The raw prefix happens
	// to be the same length and is the mistake this codebase already made once, in
	// the receive path, where it surfaced as "the peer is offline".
	dg := blake3.Sum256(pub)
	copy(selfID[:], dg[:8])
	th := TargetHash(selfID)
	buf = append(buf, th[:]...)
	buf = append(buf, cfg.Token...)
	_, err := w.Write(buf)
	return err
}

// relayTLS trusts any certificate: the relay is authenticated by the token, and
// the payload by Noise. A CA would add a third party neither device asked for.
//
// This is deliberately not a general-purpose setting: it appears only on the
// relay path, where the real authentication is the token and the real secrecy is
// Noise. The direct path still pins the peer's key.
func relayTLS() *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{"ferry-relay/1"},
		ServerName:         "ferry-relay",
	}
}

// relayQUIC matches the server's limits so a session is not cut short by the
// client's own idle timeout.
func relayQUIC() *quic.Config {
	return &quic.Config{
		MaxIdleTimeout:        5 * time.Minute,
		HandshakeIdleTimeout:  HandshakeTimeout,
		MaxIncomingStreams:    4,
		MaxIncomingUniStreams: 0,
		KeepAlivePeriod:       20 * time.Second,
	}
}

// ErrPeerKeyMismatch reports that the Noise handshake yielded a peer key other
// than the pinned one. It should be unreachable: the handshake itself refuses
// that case. It exists so a caller has something specific to log.
var ErrPeerKeyMismatch = errors.New("relay peer presented a different static key")

var _ = proto.MaxPayload
