package transport

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
)

// Session is a connection that completed HELLO/HELLO_ACK/AUTH.
type Session struct {
	// Peer is the authenticated remote device.
	Peer proto.DeviceID
	// PeerName is the label the peer announced. Untrusted display text.
	PeerName string
	// ChunkSize is the negotiated value: the smaller proposal, per docs/02.
	ChunkSize uint32
	// Features is the intersection of both feature sets: a feature only one side
	// supports must not be used.
	Features uint32
	// Conn carries frames after the handshake.
	Conn Codec
	// Path records how the connection was established.
	Path proto.PathKind
	// Close tears down the underlying connection. Without it a finished session
	// can only be detected by the peer's idle timeout, which turns an immediate
	// rejection into a 30-second wait.
	Close func() error
}

// CloseNow releases the session if a Close hook was provided.
func (s Session) CloseNow() error {
	if s.Close == nil {
		return nil
	}
	return s.Close()
}

// negotiateChunkSize implements docs/02 0x02: the final value is the minimum of
// both proposals, aligned to 64 KiB. A zero proposal means "use default".
func negotiateChunkSize(a, b uint32) uint32 {
	if a == 0 {
		a = 1 << 20
	}
	if b == 0 {
		b = 1 << 20
	}
	v := a
	if b < v {
		v = b
	}
	if v < 64<<10 {
		return v
	}
	return v / (64 << 10) * (64 << 10)
}

// newNonce returns a fresh 32-byte nonce, refusing to continue without entropy:
// a predictable nonce would let an attacker precompute the pairing commitment.
func newNonce() ([32]byte, error) {
	var n [32]byte
	if _, err := rand.Read(n[:]); err != nil {
		return n, errs.ErrInternal.Wrap(err)
	}
	return n, nil
}

// initiatorHandshake drives the dialing side: HELLO, then AUTH after HELLO_ACK.
func initiatorHandshake(conn Codec, cfg Config, peer ed25519.PublicKey) (Session, error) {
	nonce, err := newNonce()
	if err != nil {
		return Session{}, err
	}
	local := proto.Hello{
		ProtoVersion: proto.ProtocolVersion,
		DeviceID:     cfg.LocalDeviceID,
		DeviceName:   cfg.LocalName,
		Platform:     cfg.Platform,
		Features:     cfg.Features,
		ChunkSize:    cfg.ChunkSize,
		Nonce:        nonce,
	}
	if err := conn.Send(proto.Frame{Type: proto.HelloType, Payload: local}); err != nil {
		return Session{}, err
	}
	f, err := conn.Recv()
	if err != nil {
		return Session{}, err
	}
	ack, ok := f.Payload.(proto.HelloAck)
	if !ok {
		if pe, isErr := f.Payload.(proto.Error); isErr {
			return Session{}, errs.New(pe.Code, pe.Msg).WithHint("peer rejected the handshake")
		}
		return Session{}, errs.ErrFrame.Wrap(fmt.Errorf("expected HELLO_ACK, got %T", f.Payload))
	}
	if ack.ProtoVersion != proto.ProtocolVersion {
		_ = conn.Send(proto.Frame{Type: proto.ErrorType, Payload: proto.Error{
			Code: errs.CodeProto, Msg: "protocol version mismatch",
		}})
		return Session{}, errs.ErrProto.WithHint(fmt.Sprintf("peer speaks v%d, we speak v%d",
			ack.ProtoVersion, proto.ProtocolVersion))
	}
	// The certificate pin already proved the peer holds this key; the device ID
	// must still match what the pin was looked up for, or the trust entry is not
	// the one that was verified.
	if ack.DeviceID != cfg.peerIDFor(peer) {
		return Session{}, errs.ErrIdentity.WithHint("HELLO_ACK device id does not match the pinned key")
	}
	// AUTH is the lightweight confirmation described in docs/02 0x03: TLS already
	// authenticated the key, so this records intent and offers a resume token.
	auth := proto.Auth{
		DeviceID:     cfg.LocalDeviceID,
		PeerDeviceID: ack.DeviceID,
		Trusted:      true,
	}
	if err := conn.Send(proto.Frame{Type: proto.AuthType, Payload: auth}); err != nil {
		return Session{}, err
	}
	f, err = conn.Recv()
	if err != nil {
		return Session{}, err
	}
	switch p := f.Payload.(type) {
	case proto.Auth:
		// The responder echoes its own AUTH. Its peer_device_id must name us.
		if p.PeerDeviceID != cfg.LocalDeviceID {
			return Session{}, errs.ErrIdentity.WithHint("peer authenticated the wrong device")
		}
		// Recheck the trust store now, with the key we actually verified. This is
		// the Step 2 contract: a revoke between certificate check and AUTH wins.
		ok, verr := cfg.Verifier.VerifyPeer(ack.DeviceID, peer)
		if verr != nil {
			return Session{}, verr
		}
		if !ok {
			return Session{}, errs.ErrUnauthorized.WithHint("device is no longer trusted")
		}
	case proto.Error:
		return Session{}, errs.New(p.Code, p.Msg).WithHint("peer refused AUTH")
	default:
		return Session{}, errs.ErrFrame.Wrap(fmt.Errorf("expected AUTH, got %T", f.Payload))
	}
	return Session{
		Peer:      ack.DeviceID,
		PeerName:  ack.DeviceName,
		ChunkSize: negotiateChunkSize(cfg.ChunkSize, ack.ChunkSize),
		Features:  cfg.Features & ack.Features,
		Conn:      conn,
		Path:      proto.PathLAN,
	}, nil
}

// responderHandshake drives the accepting side.
func responderHandshake(conn Codec, cfg Config, expected ed25519.PublicKey) (Session, error) {
	f, err := conn.Recv()
	if err != nil {
		return Session{}, err
	}
	hello, ok := f.Payload.(proto.Hello)
	if !ok {
		if pe, isErr := f.Payload.(proto.Error); isErr {
			return Session{}, errs.New(pe.Code, pe.Msg).WithHint("peer failed before HELLO")
		}
		return Session{}, errs.ErrFrame.Wrap(fmt.Errorf("expected HELLO, got %T", f.Payload))
	}
	if hello.ProtoVersion != proto.ProtocolVersion {
		_ = conn.Send(proto.Frame{Type: proto.ErrorType, Payload: proto.Error{
			Code: errs.CodeProto, Msg: "protocol version mismatch",
		}})
		return Session{}, errs.ErrProto.WithHint(fmt.Sprintf("peer speaks v%d, we speak v%d",
			hello.ProtoVersion, proto.ProtocolVersion))
	}
	// The announced device id must be the one the certificate pin was resolved
	// for. Otherwise a trusted key could claim to be a different device.
	if hello.DeviceID != cfg.peerIDFor(expected) {
		_ = conn.Send(proto.Frame{Type: proto.ErrorType, Payload: proto.Error{
			Code: errs.CodeIdentity, Msg: "device id does not match the presented key",
		}})
		return Session{}, errs.ErrIdentity.WithHint("HELLO device id does not match the pinned key")
	}
	nonce, err := newNonce()
	if err != nil {
		return Session{}, err
	}
	ack := proto.HelloAck{
		ProtoVersion: proto.ProtocolVersion,
		DeviceID:     cfg.LocalDeviceID,
		DeviceName:   cfg.LocalName,
		Platform:     cfg.Platform,
		Features:     cfg.Features,
		ChunkSize:    negotiateChunkSize(cfg.ChunkSize, hello.ChunkSize),
		Nonce:        nonce,
	}
	if err := conn.Send(proto.Frame{Type: proto.HelloAckType, Payload: ack}); err != nil {
		return Session{}, err
	}
	f, err = conn.Recv()
	if err != nil {
		return Session{}, err
	}
	auth, ok := f.Payload.(proto.Auth)
	if !ok {
		if pe, isErr := f.Payload.(proto.Error); isErr {
			return Session{}, errs.New(pe.Code, pe.Msg).WithHint("peer refused the handshake")
		}
		return Session{}, errs.ErrFrame.Wrap(fmt.Errorf("expected AUTH, got %T", f.Payload))
	}
	if auth.DeviceID != hello.DeviceID || auth.PeerDeviceID != cfg.LocalDeviceID {
		_ = conn.Send(proto.Frame{Type: proto.ErrorType, Payload: proto.Error{
			Code: errs.CodeIdentity, Msg: "AUTH does not match the handshake",
		}})
		return Session{}, errs.ErrIdentity.WithHint("AUTH names a different device")
	}
	// Recheck the trust store at AUTH time so a revoke during the handshake
	// takes effect. This is the contract internal/identity documents.
	trusted, err := cfg.Verifier.VerifyPeer(hello.DeviceID, expected)
	if err != nil {
		return Session{}, err
	}
	if !trusted {
		_ = conn.Send(proto.Frame{Type: proto.ErrorType, Payload: proto.Error{
			Code: errs.CodeUnauthorized, Msg: "device is not trusted",
		}})
		return Session{}, errs.ErrUnauthorized
	}
	if err := conn.Send(proto.Frame{Type: proto.AuthType, Payload: proto.Auth{
		DeviceID:     cfg.LocalDeviceID,
		PeerDeviceID: hello.DeviceID,
		Trusted:      true,
	}}); err != nil {
		return Session{}, err
	}
	return Session{
		Peer:      hello.DeviceID,
		PeerName:  hello.DeviceName,
		ChunkSize: negotiateChunkSize(cfg.ChunkSize, hello.ChunkSize),
		Features:  cfg.Features & hello.Features,
		Conn:      conn,
		Path:      proto.PathLAN,
	}, nil
}

// peerIDFor derives the device id a peer must announce, given the pinned key.
// Centralised so both sides use the identical rule; a mismatch is an identity
// failure, never a fallback.
func (c Config) peerIDFor(pk ed25519.PublicKey) proto.DeviceID {
	var id proto.DeviceID
	if len(pk) != ed25519.PublicKeySize {
		return id
	}
	copy(id[:], deviceIDOf(pk))
	return id
}

// ErrNoCommonVersion is returned when negotiation cannot find a usable version.
var ErrNoCommonVersion = errors.New("no common protocol version")

var _ = time.Second
