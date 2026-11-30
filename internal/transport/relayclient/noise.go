// Package relayclient carries Ferry frames over the relay with Noise IK applied
// end to end.
//
// The relay sees a QUIC stream of opaque bytes. This package is what makes those
// bytes opaque: every frame is encrypted under a key the relay has never seen,
// derived from the two devices' Ed25519 keys — the same keys they already pinned
// when they paired.
//
// Noise IK is the right pattern here because the responder's static key is
// already known to the initiator (it is in the trust store), so the first message
// can carry both authentication and an encrypted payload. That removes one round
// trip compared with a handshake that has to discover the responder.
package relayclient

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/flynn/noise"
	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
)

// maxFrame caps a decrypted frame. It matches the protocol's payload ceiling so a
// peer cannot ask the transport to allocate more than the protocol allows.
const maxFrame = proto.MaxPayload + 5

// noiseSuite is NNpsk-less IK over Curve25519 with BLAKE2s and ChaChaPoly.
//
// Curve25519 rather than the X448 variant: both devices generate Ed25519 keys,
// and noise takes the X25519 form of those directly, so there is one key format
// for identity and one for the exchange.
func noiseSuite() noise.CipherSuite {
	return noise.NewCipherSuite(noise.DH25519, noise.CipherChaChaPoly, noise.HashBLAKE2s)
}

// prologue binds the handshake to the Ferry protocol version. A peer speaking a
// different version derives different keys and the handshake fails, which is
// better than silently interoperating with something incompatible.
var prologue = []byte("ferry-noise-v1")

// HandshakeTimeout bounds a Noise exchange. Without it, a responder that rejects
// message 1 (wrong static key, tampered bytes) returns without replying, and the
// initiator waits on a read that will never complete. That is a real hang, not a
// theoretical one: it happens whenever one side regenerated its identity.
const HandshakeTimeout = 10 * time.Second

// handshakeTimeout is the effective value; tests shorten it.
//
// Atomic rather than a plain variable because tests run in parallel with the code
// that reads it: a plain read here is a data race the moment two tests shorten it.
// Threading a timeout through every signature would be cleaner, but the value only
// ever changes in tests.
var handshakeTimeout atomic.Int64

func init() { handshakeTimeout.Store(int64(HandshakeTimeout)) }

// setHandshakeTimeout is what tests use; it returns the previous value to restore.
func setHandshakeTimeout(d time.Duration) time.Duration {
	return time.Duration(handshakeTimeout.Swap(int64(d)))
}

func handshakeDeadline() time.Time {
	return time.Now().Add(time.Duration(handshakeTimeout.Load()))
}

// staticFromEd25519 converts an Ed25519 private key into the X25519 form Noise
// wants. The two are the same curve; only the encoding differs.
func staticFromEd25519(priv ed25519.PrivateKey) (noise.DHKey, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return noise.DHKey{}, errs.ErrIdentity.WithHint("identity key is not Ed25519")
	}
	// noise's DH25519 calls curve25519.X25519(private, ...) directly, so the value
	// must already be the expanded scalar, not the Ed25519 seed. Passing the raw
	// seed makes noise clamp a scalar that was never hashed, and the static key it
	// derives will not match the one ed25519ToX25519 produces from the public key
	// — the handshake then fails with "the peer used a stale key" even though both
	// sides are honest.
	scalar, pub, err := x25519Keypair(priv.Seed())
	if err != nil {
		return noise.DHKey{}, err
	}
	return noise.DHKey{Private: scalar, Public: pub}, nil
}

// Conn is a Noise-protected frame channel. It satisfies transport.Codec and
// core.Conn: the rest of the code cannot tell it apart from a direct QUIC stream,
// which is what keeps one scheduler for both paths.
type Conn struct {
	raw    io.ReadWriter
	closer func() error

	send *noise.CipherState
	recv *noise.CipherState

	writeMu sync.Mutex
	readMu  sync.Mutex
	// nonce counts frames for diagnostics; the cipher keeps its own.
	framesRead  uint64
	framesWrote uint64
}

// Close releases the underlying stream.
func (c *Conn) Close() error {
	if c.closer != nil {
		return c.closer()
	}
	if cl, ok := c.raw.(io.Closer); ok {
		return cl.Close()
	}
	return nil
}

// Send encrypts one frame and writes it with a two-byte length prefix.
//
// The length has to be outside the ciphertext: the receiver must know how many
// bytes to read before it can decrypt. The relay therefore learns the size of
// each frame but not its type or contents, which is the honest boundary of this
// design and is recorded in docs/04.
func (c *Conn) Send(f proto.Frame) error {
	plain, err := f.MarshalBinary()
	if err != nil {
		return err
	}
	if len(plain) > maxFrame {
		return errs.ErrFrame.WithHint("frame exceeds the protocol ceiling")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	ct, err := c.send.Encrypt(nil, nil, plain)
	if err != nil {
		return errs.ErrInternal.Wrap(err)
	}
	// A four-byte length, not two: the protocol allows an 8 MiB payload, and a
	// 16-bit prefix cannot express it. This was a real bug — a 1 MiB chunk failed
	// with "does not fit a length prefix", which would have capped every transfer
	// at 64 KiB.
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(ct)))
	if _, err := c.raw.Write(head[:]); err != nil {
		return errs.ErrDiskIO.Wrap(err)
	}
	if _, err := c.raw.Write(ct); err != nil {
		return errs.ErrDiskIO.Wrap(err)
	}
	c.framesWrote++
	return nil
}

// Recv reads and decrypts one frame.
func (c *Conn) Recv() (proto.Frame, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	var head [4]byte
	if _, err := io.ReadFull(c.raw, head[:]); err != nil {
		return proto.Frame{}, errs.ErrFrame.Wrap(err)
	}
	n := int(binary.BigEndian.Uint32(head[:]))
	if n < 16 || n > maxFrame+16 { // ChaChaPoly adds a 16-byte tag
		return proto.Frame{}, errs.ErrFrame.WithHint("encrypted frame length is out of range")
	}
	ct := make([]byte, n)
	if _, err := io.ReadFull(c.raw, ct); err != nil {
		return proto.Frame{}, errs.ErrFrame.Wrap(err)
	}
	plain, err := c.recv.Decrypt(nil, nil, ct)
	if err != nil {
		// A decryption failure is either a corrupted stream or an attacker; both
		// mean the session must stop rather than skip the frame.
		return proto.Frame{}, errs.ErrIdentity.WithHint("noise decryption failed")
	}
	var f proto.Frame
	if err := f.UnmarshalBinary(plain); err != nil {
		return proto.Frame{}, err
	}
	c.framesRead++
	return f, nil
}

// Handshake drives the initiator side of Noise IK over rw.
//
// localStatic is this device's identity, peerStatic is the key pinned for the
// peer. If the peer presents a different static key the handshake fails with
// E_IDENTITY before a single frame is exchanged — the relay cannot substitute
// itself because it does not hold either static key.
func Handshake(rw io.ReadWriter, localStatic ed25519.PrivateKey, peerStatic ed25519.PublicKey, closer func() error) (*Conn, error) {
	st, err := staticFromEd25519(localStatic)
	if err != nil {
		return nil, err
	}
	peer, err := ed25519ToX25519(peerStatic)
	if err != nil {
		return nil, err
	}
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite:   noiseSuite(),
		Pattern:       noise.HandshakeIK,
		Initiator:     true,
		StaticKeypair: st,
		PeerStatic:    peer,
		Random:        rand.Reader,
		Prologue:      prologue,
	})
	if err != nil {
		return nil, errs.ErrInternal.Wrap(err)
	}
	// Message 1: e, es, s, ss — the initiator's static key is encrypted under the
	// ephemeral, so a passive observer learns nothing even about identities.
	msg, _, _, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, errs.ErrIdentity.Wrap(err)
	}
	if err := writeMessage(rw, msg); err != nil {
		return nil, err
	}
	// Message 2: e, ee, se — the responder's static key and a proof it holds it.
	// Read with a deadline so a responder that rejected our message (wrong key,
	// tampered bytes) cannot leave us waiting forever.
	reply, err := readMessageBefore(rw, handshakeDeadline())
	if err != nil {
		return nil, errs.ErrTimeout.WithHint("no reply to the noise handshake; the peer may not hold the pinned key")
	}
	if _, cs0, cs1, err := hs.ReadMessage(nil, reply); err != nil {
		return nil, errs.ErrIdentity.WithHint("noise handshake rejected: the peer does not hold the pinned key")
	} else {
		return &Conn{raw: rw, closer: closer, send: cs0, recv: cs1}, nil
	}
}

// AcceptHandshake drives the responder side.
//
// expectPeer is not optional. Without it, Noise IK authenticates only the
// responder: the "I" in IK means the initiator knows the responder's static key,
// not the other way round. A responder that does not pin the initiator accepts a
// handshake from anyone who can reach it — which, on the relay path, means anyone
// holding a relay token. The peer's key arrives in message 1 and nothing else
// checks it, because the relay path does not run the Ferry HELLO/AUTH handshake
// that the direct path uses.
//
// The check is an explicit comparison after the handshake, not noise.Config's
// PeerStatic. PeerStatic is a *pre-seeded* remote key: flynn/noise's IK responder
// rejects message 1 outright with "rs is not nil" when it is set, because the
// pattern expects to learn the peer's key from the wire. So the library offers no
// responder-side pinning for IK, and this comparison is the only defence.
func AcceptHandshake(rw io.ReadWriter, localStatic ed25519.PrivateKey, expectPeer ed25519.PublicKey, closer func() error) (*Conn, ed25519.PublicKey, error) {
	if len(expectPeer) != ed25519.PublicKeySize {
		return nil, nil, errs.ErrIdentity.WithHint("relay accept needs the peer's pinned key")
	}
	wantX, err := ed25519ToX25519(expectPeer)
	if err != nil {
		return nil, nil, errs.ErrIdentity.Wrap(err)
	}
	st, err := staticFromEd25519(localStatic)
	if err != nil {
		return nil, nil, err
	}
	hs, err := noise.NewHandshakeState(noise.Config{
		CipherSuite:   noiseSuite(),
		Pattern:       noise.HandshakeIK,
		Initiator:     false,
		StaticKeypair: st,
		Random:        rand.Reader,
		Prologue:      prologue,
	})
	if err != nil {
		return nil, nil, errs.ErrInternal.Wrap(err)
	}
	first, err := readMessageBefore(rw, handshakeDeadline())
	if err != nil {
		return nil, nil, errs.ErrTimeout.WithHint("no noise message arrived from the initiator")
	}
	if _, _, _, err := hs.ReadMessage(nil, first); err != nil {
		// The initiator encrypted our static key into message 1, so a failure here
		// means they used a stale or wrong peer key.
		return nil, nil, errs.ErrIdentity.WithHint("noise handshake rejected: the peer used a stale key for us")
	}
	// The peer's static key is now known (it was carried in message 1).
	peerX := hs.PeerStatic()
	if len(peerX) != 32 {
		return nil, nil, errs.ErrIdentity.WithHint("noise handshake yielded no peer key")
	}
	// Compare in X25519 space. Converting the peer's key back to Ed25519 loses the
	// sign bit (X25519's u coordinate cannot carry it), so half of all honest peers
	// would compare unequal — a false rejection that looks like a network problem.
	if subtle.ConstantTimeCompare(peerX, wantX) != 1 {
		return nil, nil, errs.ErrUnauthorized.WithHint("the peer did not prove possession of the pinned key")
	}
	reply, cs0, cs1, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, nil, errs.ErrInternal.Wrap(err)
	}
	if err := writeMessage(rw, reply); err != nil {
		return nil, nil, err
	}
	pub, err := x25519ToEd25519(peerX)
	if err != nil {
		return nil, nil, err
	}
	return &Conn{raw: rw, closer: closer, send: cs1, recv: cs0}, pub, nil
}

// FakeHandshakePair builds both ends of a handshake over a pair of net.Pipe
// sockets. It exists so the encryption layer can be tested without a relay or a
// network.
//
// net.Pipe rather than io.Pipe: io.Pipe has no buffer, so the writer blocks until
// a reader arrives and a test that drives both sides from one goroutine
// deadlocks. net.Pipe does the same rendezvous but with a socket interface that
// both ends can use symmetrically.
func FakeHandshakePair(aPriv ed25519.PrivateKey, bPriv ed25519.PrivateKey) (*Conn, *Conn, error) {
	// Each side pins the other, as a real session does.
	aPub := aPriv.Public().(ed25519.PublicKey)
	bPub := bPriv.Public().(ed25519.PublicKey)
	aConn, bConn := net.Pipe()

	type res struct {
		conn *Conn
		err  error
	}
	// Each side reports into its own channel so the result is never ambiguous.
	initCh := make(chan res, 1)
	respCh := make(chan res, 1)
	// Both sides run in goroutines. net.Pipe writes rendezvous with the peer's
	// read, so driving one side on the caller's goroutine blocks until the pipe
	// has a reader.
	go func() {
		c, _, err := AcceptHandshake(bConn, bPriv, aPub, func() error { return bConn.Close() })
		respCh <- res{c, err}
	}()
	go func() {
		c, err := Handshake(aConn, aPriv, bPub, func() error { return aConn.Close() })
		initCh <- res{c, err}
	}()
	ai := <-initCh
	br := <-respCh
	if ai.err != nil {
		_ = aConn.Close()
		_ = bConn.Close()
		return nil, nil, ai.err
	}
	if br.err != nil {
		_ = aConn.Close()
		_ = bConn.Close()
		return nil, nil, br.err
	}
	return ai.conn, br.conn, nil
}

// writeMessage writes a Noise handshake message with a four-byte length.
func writeMessage(w io.Writer, msg []byte) error {
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(msg)))
	if _, err := w.Write(head[:]); err != nil {
		return errs.ErrDiskIO.Wrap(err)
	}
	if _, err := w.Write(msg); err != nil {
		return errs.ErrDiskIO.Wrap(err)
	}
	return nil
}

// readMessageBefore reads a handshake message, honouring a deadline when the
// stream supports one.
func readMessageBefore(r io.Reader, deadline time.Time) ([]byte, error) {
	if d, ok := r.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = d.SetReadDeadline(deadline)
		defer func() { _ = d.SetReadDeadline(time.Time{}) }()
	}
	return readMessage(r)
}

// readMessage reads a length-prefixed handshake message.
func readMessage(r io.Reader) ([]byte, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, errs.ErrFrame.Wrap(err)
	}
	n := int(binary.BigEndian.Uint32(head[:]))
	// Noise IK messages are well under a kilobyte; anything larger is not a
	// handshake message and should not be buffered.
	if n == 0 || n > 4096 {
		return nil, errs.ErrFrame.WithHint("handshake message length is out of range")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, errs.ErrFrame.Wrap(err)
	}
	return buf, nil
}

var (
	// ErrNoRelay is returned when the relay path is requested but unusable.
	ErrNoRelay = errors.New("relay path unavailable")
)

var _ = fmt.Sprintf
