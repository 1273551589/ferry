package relayclient

import (
	"crypto/ed25519"
	"crypto/sha512"
	"errors"
	"math/big"

	"github.com/sleep/ferry/internal/errs"
	"golang.org/x/crypto/curve25519"
)

// Ed25519 and X25519 share the same curve; the conversion is the standard
// "everything is a Montgomery point" trick from RFC 7748 §4.1. It matters here
// because devices already have one identity key, and asking the user to manage a
// second key format for the encrypted path would be a worse trade than doing the
// conversion.
//
// The conversion is public-key only: Ed25519 public keys map to X25519 public
// keys deterministically, and a private seed maps to an X25519 scalar the same
// way.

// x25519Public derives the X25519 public key from an Ed25519 seed.
func x25519Public(seed []byte) ([]byte, error) {
	_, pub, err := x25519Keypair(seed)
	return pub, err
}

// x25519Keypair returns both the expanded scalar and its public key.
//
// Ed25519 expands the seed with SHA-512 and clamps the first half; that clamped
// half IS the X25519 scalar. Returning it explicitly matters because noise passes
// DHKey.Private straight to curve25519.X25519, which only clamps — it does not
// hash. Handing it the seed would produce a different, wrong static key.
func x25519Keypair(seed []byte) (priv, pub []byte, err error) {
	if len(seed) != ed25519.SeedSize {
		return nil, nil, errors.New("seed must be 32 bytes")
	}
	h := sha512.Sum512(seed)
	scalar := make([]byte, 32)
	copy(scalar, h[:32])
	scalar[0] &= 248
	scalar[31] &= 127
	scalar[31] |= 64
	// curve25519.X25519 clamps again, which is idempotent on an already clamped
	// scalar, so the public key here matches ed25519ToX25519 of the Ed25519 public.
	pub, err = curve25519.X25519(scalar, curve25519.Basepoint)
	if err != nil {
		return nil, nil, err
	}
	return scalar, pub, nil
}

// ed25519ToX25519 converts an Ed25519 public key to its X25519 form.
//
// The Ed25519 public key is an Edwards point; its Montgomery u-coordinate is
// u = (1 + y) / (1 - y) mod p. Doing this arithmetic explicitly is shorter than
// pulling in a curve library for one formula, and it is the documented
// conversion rather than an encoding guess.
func ed25519ToX25519(pub ed25519.PublicKey) ([]byte, error) {
	if len(pub) != ed25519.PublicKeySize {
		return nil, errs.ErrIdentity.WithHint("peer key must be 32 bytes")
	}
	// p = 2^255 - 19
	p := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	// y is the low 255 bits of the little-endian encoded point.
	le := make([]byte, 32)
	copy(le, pub)
	le[31] &= 127 // clear the sign bit
	y := littleEndianInt(le)

	one := big.NewInt(1)
	num := new(big.Int).Add(one, y)
	den := new(big.Int).Sub(one, y)
	den.Mod(den, p)
	if den.Sign() == 0 {
		// y == 1 is not a valid Edwards point; refusing is better than dividing by
		// zero and producing a key that silently fails to agree.
		return nil, errs.ErrIdentity.WithHint("peer key is not a usable Ed25519 point")
	}
	inv := new(big.Int).ModInverse(den, p)
	if inv == nil {
		return nil, errs.ErrIdentity.WithHint("peer key is not invertible")
	}
	u := new(big.Int).Mul(num, inv)
	u.Mod(u, p)
	out := make([]byte, 32)
	intLittleEndian(u, out)
	return out, nil
}

// x25519ToEd25519 reverses the mapping: from Montgomery u back to the Edwards
// y-coordinate. y = (u - 1) / (u + 1).
func x25519ToEd25519(uBytes []byte) (ed25519.PublicKey, error) {
	if len(uBytes) != 32 {
		return nil, errs.ErrIdentity.WithHint("noise peer key must be 32 bytes")
	}
	p := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	u := littleEndianInt(uBytes)
	one := big.NewInt(1)
	num := new(big.Int).Sub(u, one)
	den := new(big.Int).Add(u, one)
	den.Mod(den, p)
	if den.Sign() == 0 {
		return nil, errs.ErrIdentity.WithHint("peer key is not a usable X25519 point")
	}
	inv := new(big.Int).ModInverse(den, p)
	if inv == nil {
		return nil, errs.ErrIdentity.WithHint("peer key is not invertible")
	}
	y := new(big.Int).Mul(num, inv)
	y.Mod(y, p)
	out := make(ed25519.PublicKey, 32)
	intLittleEndian(y, out)
	// The sign bit of the original Edwards point is lost in this direction. It is
	// not needed for authentication: Noise already verified the static key against
	// the pinned one, and this value only exists so the caller can compare.
	return out, nil
}

func littleEndianInt(b []byte) *big.Int {
	rev := make([]byte, len(b))
	for i := range b {
		rev[len(b)-1-i] = b[i]
	}
	return new(big.Int).SetBytes(rev)
}

func intLittleEndian(v *big.Int, out []byte) {
	be := v.Bytes()
	for i := range out {
		out[i] = 0
	}
	for i := 0; i < len(be); i++ {
		pos := len(be) - 1 - i
		if pos < len(out) {
			out[pos] = be[i]
		}
	}
}
