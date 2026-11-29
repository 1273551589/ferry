// Package identity manages Ferry device keys and trusted peers.
package identity

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/zeebo/blake3"
)

const keyVersion byte = 1
const keySize = 1 + ed25519.SeedSize

// Identity never exposes its seed to formatting/logging. PublicKey returns a copy.
type Identity struct{ key ed25519.PrivateKey }

func (i *Identity) String() string   { return "Ferry identity (private key redacted)" }
func (i *Identity) GoString() string { return i.String() }
func (i *Identity) PublicKey() ed25519.PublicKey {
	return append(ed25519.PublicKey(nil), i.key[32:]...)
}
func (i *Identity) DeviceID() string    { return DeviceID(i.PublicKey()) }
func (i *Identity) Fingerprint() string { return Fingerprint(i.PublicKey()) }

// Sign signs authenticated protocol data without exposing the private key.
func (i *Identity) Sign(message []byte) []byte { return ed25519.Sign(i.key, message) }

// keyPathFn resolves the on-disk key location. It is a variable so that the
// error branch of every public entry point can be exercised; production code
// always uses KeyPath.
var keyPathFn = KeyPath

func KeyPath() (string, error) {
	h, e := os.UserHomeDir()
	if e != nil {
		return "", errs.ErrIdentity.Wrap(e)
	}
	return filepath.Join(h, ".local", "share", "ferry", "identity.key"), nil
}

// randReadFn and the two filesystem handles below are seams for the failure
// branches of key generation and key storage. Production always uses the
// crypto/rand and os defaults installed here.
var (
	randReadFn    = rand.Read
	openRootDirFn = os.OpenRoot
	openKeyFileFn = func(r *os.Root, n string) (*os.File, error) { return r.Open(n) }
	// saveTempFileFn creates the private staging file that is later hard-linked
	// into place, so a failure here must abort without publishing a key.
	saveTempFileFn = func(r *os.Root, n string) (*os.File, error) {
		return r.OpenFile(n, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	}
)

func Generate() (*Identity, error) {
	var seed [ed25519.SeedSize]byte
	if _, e := randReadFn(seed[:]); e != nil {
		return nil, errs.ErrIdentity.Wrap(e)
	}
	// ed25519.NewKeyFromSeed accepts only 32 bytes, so a failed fill is caught
	// above rather than producing a partially seeded key.
	return &Identity{key: ed25519.NewKeyFromSeed(seed[:])}, nil
}
func Load() (*Identity, error) {
	p, e := keyPathFn()
	if e != nil {
		return nil, e
	}
	return loadAt(p)
}
func LoadOrCreate() (*Identity, error) {
	p, e := keyPathFn()
	if e != nil {
		return nil, e
	}
	i, e := loadAt(p)
	if e == nil {
		return i, nil
	}
	if !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	i, e = Generate()
	if e != nil {
		return nil, e
	}
	e = saveAt(p, i)
	if errors.Is(e, os.ErrExist) {
		return loadAt(p)
	}
	if e != nil {
		return nil, e
	}
	return i, nil
}

// Save installs a NEW identity without overwriting an existing key. Rotation is
// a higher-level operation that must revoke trust before removing the old key.
func Save(i *Identity) error {
	p, e := keyPathFn()
	if e != nil {
		return e
	}
	return saveAt(p, i)
}
func loadAt(p string) (*Identity, error) {
	r, e := openRootDirFn(filepath.Dir(p))
	if e != nil {
		return nil, errs.ErrIdentity.Wrap(e)
	}
	defer r.Close()
	name := filepath.Base(p)
	st, e := r.Lstat(name)
	if e != nil {
		return nil, errs.ErrIdentity.Wrap(e)
	}
	if !st.Mode().IsRegular() || (runtime.GOOS != "windows" && st.Mode().Perm() != 0600) {
		return nil, errs.ErrPerm.WithHint("identity.key must be a regular 0600 file")
	}
	f, e := openKeyFileFn(r, name)
	if e != nil {
		return nil, errs.ErrIdentity.Wrap(e)
	}
	defer f.Close()
	actual, e := f.Stat()
	if e != nil {
		return nil, errs.ErrIdentity.Wrap(e)
	}
	if !os.SameFile(st, actual) {
		return nil, errs.ErrIdentity
	}
	b, e := io.ReadAll(io.LimitReader(f, keySize+1))
	if e != nil {
		return nil, errs.ErrIdentity.Wrap(e)
	}
	return decode(b)
}
func saveAt(p string, i *Identity) error {
	if i == nil || len(i.key) != ed25519.PrivateKeySize {
		return errs.ErrIdentity
	}
	if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		return errs.ErrPerm.Wrap(e)
	}
	r, e := openRootDirFn(filepath.Dir(p))
	if e != nil {
		return errs.ErrPerm.Wrap(e)
	}
	defer r.Close()
	// Private random temporary name, then exclusive hard-link publication. A
	// competing creator cannot observe an incomplete key or overwrite identity.
	var nonce [16]byte
	if _, e = randReadFn(nonce[:]); e != nil {
		return errs.ErrIdentity.Wrap(e)
	}
	tmp := ".identity-" + hex.EncodeToString(nonce[:])
	f, e := saveTempFileFn(r, tmp)
	if e != nil {
		return errs.ErrPerm.Wrap(e)
	}
	defer func() { _ = f.Close(); _ = r.Remove(tmp) }()
	b := append([]byte{keyVersion}, i.key.Seed()...)
	if _, e = f.Write(b); e != nil {
		return errs.ErrIdentity.Wrap(e)
	}
	if e = f.Sync(); e != nil {
		return errs.ErrIdentity.Wrap(e)
	}
	if e = r.Link(tmp, filepath.Base(p)); e != nil {
		return errs.ErrIdentity.Wrap(e)
	}
	return nil
}
func decode(b []byte) (*Identity, error) {
	if len(b) != keySize || b[0] != keyVersion {
		return nil, errs.ErrIdentity.WithHint("identity.key has an unsupported format")
	}
	return &Identity{key: ed25519.NewKeyFromSeed(b[1:])}, nil
}
func DeviceID(pk ed25519.PublicKey) string { h := blake3.Sum256(pk); return hex.EncodeToString(h[:8]) }
func Fingerprint(pk ed25519.PublicKey) string {
	h := blake3.Sum256(pk)
	return hex.EncodeToString(h[:])
}

// PairCode implements docs/02 §0x04 clarification v1.1. Invalid fixed-width
// inputs return no code (never a valid-looking fallback); the decoder must reject them.
func PairCode(pkA, pkB, nonceA, nonceB []byte) string {
	if len(pkA) != 32 || len(pkB) != 32 || len(nonceA) != 32 || len(nonceB) != 32 {
		return ""
	}
	a, b := pkA, pkB
	if bytes.Compare(a, b) > 0 {
		a, b = b, a
	}
	na, nb := nonceA, nonceB
	if bytes.Compare(na, nb) > 0 {
		na, nb = nb, na
	}
	h := blake3.New()
	for _, p := range [][]byte{[]byte("ferry-pair-code-v1"), a, b, na, nb} {
		_, _ = h.Write(p)
	}
	return firstSixDigits(h.Sum(nil))
}

// firstSixDigits renders the digest as an unsigned big-endian decimal and takes
// the leftmost six digits, left-padding with zeros when the decimal is shorter.
// The short case is astronomically unlikely (a 256-bit value below 10^6) but it
// must still return six digits rather than slicing past the end.
func firstSixDigits(digest []byte) string {
	s := new(big.Int).SetBytes(digest).String()
	if len(s) >= 6 {
		return s[:6]
	}
	return strings.Repeat("0", 6-len(s)) + s
}

type TrustedDevice struct {
	DeviceID   string
	PK         ed25519.PublicKey
	Name       string
	PairedAt   time.Time
	LastSeen   time.Time
	AutoAccept bool
	RecvDir    string
}

// TrustRepo is synchronous and SQLite-friendly: persistence errors must not
// become false authentication success. Each AUTH must call IsTrusted anew;
// complete public key comparison, not a short ID, is the security decision.
type TrustRepo interface {
	Trust(TrustedDevice) error
	Revoke(deviceID string) error
	IsTrusted(deviceID string, pk ed25519.PublicKey) (bool, error)
	Get(deviceID string) (TrustedDevice, error)
	List() ([]TrustedDevice, error)
}
type MemoryTrustRepo struct {
	mu      sync.RWMutex
	devices map[string]TrustedDevice
}

func NewMemoryTrustRepo() *MemoryTrustRepo {
	return &MemoryTrustRepo{devices: make(map[string]TrustedDevice)}
}
func (r *MemoryTrustRepo) Trust(d TrustedDevice) error {
	if len(d.PK) != 32 || d.DeviceID != DeviceID(d.PK) {
		return errs.ErrIdentity
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.devices == nil {
		r.devices = make(map[string]TrustedDevice)
	}
	d.PK = append(ed25519.PublicKey(nil), d.PK...)
	r.devices[d.DeviceID] = d
	return nil
}

// Revoke is idempotent, matching DELETE semantics for Step 3.
func (r *MemoryTrustRepo) Revoke(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.devices, id)
	return nil
}
func (r *MemoryTrustRepo) IsTrusted(id string, pk ed25519.PublicKey) (bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.devices[id]
	return ok && len(pk) == 32 && bytes.Equal(pk, d.PK), nil
}
func (r *MemoryTrustRepo) Get(id string) (TrustedDevice, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.devices[id]
	if !ok {
		return TrustedDevice{}, errs.ErrNotFound
	}
	d.PK = append(ed25519.PublicKey(nil), d.PK...)
	return d, nil
}
func (r *MemoryTrustRepo) List() ([]TrustedDevice, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]TrustedDevice, 0, len(r.devices))
	for _, d := range r.devices {
		d.PK = append(ed25519.PublicKey(nil), d.PK...)
		out = append(out, d)
	}
	return out, nil
}

var _ TrustRepo = (*MemoryTrustRepo)(nil)

// PrivateKeyForRelay returns the raw Ed25519 private key so the Noise layer can
// use it as a static key.
//
// This is the one place the private key leaves the identity type. It exists
// because Noise needs the key material itself, not a signing oracle. The caller
// must not persist or log it; relayclient uses it only to derive a session key.
func (i *Identity) PrivateKeyForRelay() ed25519.PrivateKey {
	return append(ed25519.PrivateKey(nil), i.key...)
}
