// Package transport puts the Ferry protocol on a QUIC connection. Its security
// boundary is certificate pinning: the peer is authenticated by the Ed25519 key
// recorded in the trust store, not by any certificate authority.
package transport

import (
	"crypto"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"sync"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
)

// ALPN is the protocol identifier offered during the TLS handshake. A peer that
// does not speak Ferry fails the handshake before any frame is exchanged.
const ALPN = "ferry/1"

// DefaultTimeout bounds connection establishment. A LAN peer answers in
// milliseconds; anything slower is a wrong address or an unfriendly network.
const DefaultTimeout = 8 * time.Second

// MaxIdleTimeout closes connections that stop exchanging keepalives.
const MaxIdleTimeout = 60 * time.Second

// Codec is what the transport needs from the scheduler's wire layer. The core
// package provides a Conn that satisfies it; tests can use a fake.
type Codec interface {
	Send(proto.Frame) error
	Recv() (proto.Frame, error)
	Close() error
}

// PeerVerifier decides whether a public key belongs to a known device. Revoking
// a device must take effect on the next handshake, so this is consulted every
// time and must not cache.
type PeerVerifier interface {
	// VerifyPeer reports whether pk is trusted for deviceID. A nil error with
	// false means "known device, wrong key" or "unknown device"; both must look
	// the same to the caller so probing learns nothing.
	VerifyPeer(deviceID proto.DeviceID, pk ed25519.PublicKey) (bool, error)
}

// Config configures one endpoint.
type Config struct {
	// Identity supplies the local private key for TLS and for signing.
	Identity Identity
	// Verifier is consulted for every incoming and outgoing handshake.
	Verifier PeerVerifier
	// LocalDeviceID is announced in HELLO.
	LocalDeviceID proto.DeviceID
	// LocalName is a human label shown to the peer.
	LocalName string
	// Platform is the docs/02 platform byte.
	Platform uint8
	// Features advertised in HELLO.
	Features uint32
	// ChunkSize advertised in HELLO.
	ChunkSize uint32
	// Timeout bounds handshake completion.
	Timeout time.Duration
	// OnHandshake, when set, observes a completed handshake. Useful for audit
	// logging without giving the transport a logger dependency.
	OnHandshake func(proto.DeviceID)
}

// Identity is the local key material the transport needs.
type Identity interface {
	PublicKey() ed25519.PublicKey
	Sign([]byte) []byte
	DeviceID() string
}

func (c Config) timeout() time.Duration {
	if c.Timeout <= 0 {
		return DefaultTimeout
	}
	return c.Timeout
}

// acceptorTLS builds the server-side config. There is no single pinned key on
// this side: the peer is whatever device is calling, so the callback consults
// the trust store by the key the peer presents. It is the same decision the
// dialer makes with a pin, just resolved by lookup instead of by prior knowledge.
func acceptorTLS(ident Identity, verifier PeerVerifier) *tls.Config {
	cfg := pinnedTLS(ident, nil)
	cfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return errs.ErrIdentity.Wrap(errors.New("peer sent no certificate"))
		}
		cert, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return errs.ErrIdentity.Wrap(err)
		}
		pk, ok := cert.PublicKey.(ed25519.PublicKey)
		if !ok || len(pk) != ed25519.PublicKeySize {
			return errs.ErrIdentity.Wrap(errors.New("peer key is not Ed25519"))
		}
		var id proto.DeviceID
		copy(id[:], deviceIDOf(pk))
		// Every handshake re-asks the store, so a revoke takes effect on the very
		// next connection rather than at restart.
		trusted, err := verifier.VerifyPeer(id, pk)
		if err != nil {
			return err
		}
		if !trusted {
			// One indistinguishable error for "unknown" and "revoked": a probe
			// must not learn which devices this host has ever paired with. The
			// error must be a TLS verification failure so the handshake aborts
			// immediately with an alert instead of hanging until the timeout.
			return &tls.CertificateVerificationError{
				UnverifiedCertificates: []*x509.Certificate{cert},
				Err:                    errors.New("peer key is not trusted"),
			}
		}
		return nil
	}
	// A client certificate is mandatory: without it there is no key to verify.
	cfg.ClientAuth = tls.RequireAnyClientCert
	return cfg
}

// pinnedTLS builds a TLS config that trusts exactly one public key. ServerName
// checks are replaced by the pin: there are no hostnames in a device-to-device
// transfer, and a CA would be a third party the user never chose.
func pinnedTLS(ident Identity, peer ed25519.PublicKey) *tls.Config {
	cert := selfSignedCert(ident)
	cfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{ALPN},
		// The pin is the only trust anchor. InsecureSkipVerify disables the
		// default chain check because there is no chain to check; the callback
		// below performs the actual authentication.
		InsecureSkipVerify: true,
		ServerName:         "ferry",
	}
	if peer != nil {
		cfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errs.ErrIdentity.Wrap(errors.New("peer sent no certificate"))
			}
			cert, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return errs.ErrIdentity.Wrap(err)
			}
			pk, ok := cert.PublicKey.(ed25519.PublicKey)
			if !ok {
				return errs.ErrIdentity.Wrap(errors.New("peer key is not Ed25519"))
			}
			// Constant-time compare is unnecessary here because the keys are
			// public, but the length check is not: a truncated key must fail.
			if len(pk) != ed25519.PublicKeySize || !pk.Equal(peer) {
				return errs.ErrIdentity.Wrap(errors.New("peer certificate does not match the pinned key"))
			}
			return nil
		}
	}
	return cfg
}

// selfSignedCert wraps the identity's public key in a self-signed certificate.
// It is created once per identity; there is no CA and no expiry beyond the
// connection, because the pin carries all the authority.
func selfSignedCert(ident Identity) tls.Certificate {
	if c, ok := certCache.load(ident); ok {
		return c
	}
	tmpl := &x509.Certificate{
		SerialNumber:          bigOne,
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(nil, tmpl, tmpl, ident.PublicKey(), signerOf(ident))
	if err != nil {
		// A certificate that cannot be built means the identity is unusable; the
		// handshake will fail loudly rather than silently downgrade.
		return tls.Certificate{}
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: signerOf(ident)}
	certCache.store(ident, cert)
	return cert
}

// signerOf adapts an Identity to crypto.Signer for certificate creation.
func signerOf(ident Identity) *identitySigner { return &identitySigner{ident: ident} }

type identitySigner struct{ ident Identity }

func (s *identitySigner) Public() crypto.PublicKey { return s.ident.PublicKey() }
func (s *identitySigner) Sign(_ io.Reader, digest []byte, _ crypto.SignerOpts) ([]byte, error) {
	return s.ident.Sign(digest), nil
}

// certCache keeps one certificate per identity so repeated handshakes do not
// rebuild it. Keyed by the public key, which is unique per device.
var certCache = &cache{}

type cache struct {
	mu sync.RWMutex
	m  map[string]tls.Certificate
}

func (c *cache) load(i Identity) (tls.Certificate, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	v, ok := c.m[string(i.PublicKey())]
	return v, ok
}

func (c *cache) store(i Identity, cert tls.Certificate) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]tls.Certificate{}
	}
	c.m[string(i.PublicKey())] = cert
}

var bigOne = big.NewInt(1)
