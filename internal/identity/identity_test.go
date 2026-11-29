package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeebo/blake3"

	"github.com/sleep/ferry/test/testskip"
)

func TestKeyRoundTripAndPermission(t *testing.T) {
	// Asserts a 0600 mode, which Windows cannot express.
	defer testskip.SkipIfNotUnixPermissionModel(t)
	p := filepath.Join(t.TempDir(), "identity.key")
	i, e := Generate()
	if e != nil {
		t.Fatal(e)
	}
	if e = saveAt(p, i); e != nil {
		t.Fatal(e)
	}
	st, e := os.Stat(p)
	if e != nil {
		t.Fatal(e)
	}
	if st.Mode().Perm() != 0600 {
		t.Fatalf("mode %o", st.Mode().Perm())
	}
	j, e := loadAt(p)
	if e != nil {
		t.Fatal(e)
	}
	if string(i.PublicKey()) != string(j.PublicKey()) {
		t.Fatal("public keys differ")
	}
	b, e := os.ReadFile(p)
	if e != nil {
		t.Fatal(e)
	}
	if len(b) != 33 || b[0] != 1 {
		t.Fatalf("bad format %d", len(b))
	}
	if strings.Contains(i.String(), hex.EncodeToString(i.key.Seed())) {
		t.Fatal("secret leaked")
	}
}
func TestDecodeRejectsMalformed(t *testing.T) {
	for _, b := range [][]byte{nil, make([]byte, 32), make([]byte, 34), append([]byte{2}, make([]byte, 32)...)} {
		if _, e := decode(b); e == nil {
			t.Fatalf("accepted %x", b)
		}
	}
}
func TestFingerprints(t *testing.T) {
	pk, _, _ := ed25519.GenerateKey(rand.Reader)
	h := blake3.Sum256(pk)
	if DeviceID(pk) != hex.EncodeToString(h[:8]) || Fingerprint(pk) != hex.EncodeToString(h[:]) {
		t.Fatal("hash mismatch")
	}
}
func TestPairCodeSymmetricAndFixed(t *testing.T) {
	a, b := make([]byte, 32), make([]byte, 32)
	na, nb := make([]byte, 32), make([]byte, 32)
	for i := range a {
		a[i] = byte(i)
		b[i] = byte(31 - i)
		na[i] = byte(i + 8)
		nb[i] = byte(200 - i)
	}
	got := PairCode(a, b, na, nb)
	if len(got) != 6 {
		t.Fatal(got)
	}
	for _, c := range got {
		if c < '0' || c > '9' {
			t.Fatal(got)
		}
	}
	if got != PairCode(b, a, nb, na) {
		t.Fatal("not symmetric")
	}
	if PairCode(a[:31], b, na, nb) != "" {
		t.Fatal("invalid input")
	}
	t.Logf("vector=%s", got)
}
func TestMemoryTrust(t *testing.T) {
	r := NewMemoryTrustRepo()
	pk, _, _ := ed25519.GenerateKey(rand.Reader)
	d := TrustedDevice{DeviceID: DeviceID(pk), PK: pk, Name: "peer", PairedAt: time.Now()}
	if e := r.Trust(d); e != nil {
		t.Fatal(e)
	}
	ok, e := r.IsTrusted(d.DeviceID, pk)
	if e != nil || !ok {
		t.Fatal(ok, e)
	}
	pk2 := append(ed25519.PublicKey(nil), pk...)
	pk2[0] ^= 1
	ok, e = r.IsTrusted(d.DeviceID, pk2)
	if e != nil || ok {
		t.Fatal("public key mismatch trusted")
	}
	if _, e = r.Get(d.DeviceID); e != nil {
		t.Fatal(e)
	}
	if lenMust(r.List()) != 1 {
		t.Fatal("list")
	}
	if e = r.Revoke(d.DeviceID); e != nil {
		t.Fatal(e)
	}
	ok, e = r.IsTrusted(d.DeviceID, pk)
	if e != nil || ok {
		t.Fatal("revoke ineffective")
	}
	if e = r.Revoke(d.DeviceID); e != nil {
		t.Fatal("revoke should be idempotent", e)
	}
	if e = r.Trust(TrustedDevice{DeviceID: "bad", PK: pk}); e == nil {
		t.Fatal("accepted inconsistent ID")
	}
}
func lenMust(v []TrustedDevice, e error) int {
	if e != nil {
		return -1
	}
	return len(v)
}
func TestLoadRejectsPermAndSymlink(t *testing.T) {
	// The permission half of this test needs Unix modes; the symlink half needs
	// symlink privilege Windows does not grant by default.
	defer testskip.SkipIfNotUnixPermissionModel(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "identity.key")
	i, _ := Generate()
	if e := saveAt(p, i); e != nil {
		t.Fatal(e)
	}
	if e := os.Chmod(p, 0644); e != nil {
		t.Fatal(e)
	}
	if _, e := loadAt(p); e == nil {
		t.Fatal("accepted weak mode")
	}
	_ = os.Remove(p)
	target := filepath.Join(dir, "target")
	_ = os.WriteFile(target, append([]byte{1}, make([]byte, 32)...), 0600)
	if e := os.Symlink(target, p); e != nil {
		t.Fatal(e)
	}
	if _, e := loadAt(p); e == nil {
		t.Fatal("accepted symlink")
	}
}
func TestSaveNoOverwrite(t *testing.T) {
	p := filepath.Join(t.TempDir(), "id")
	a, _ := Generate()
	b, _ := Generate()
	if e := saveAt(p, a); e != nil {
		t.Fatal(e)
	}
	if e := saveAt(p, b); e == nil {
		t.Fatal("overwrote identity")
	}
	c, e := loadAt(p)
	if e != nil || string(c.PublicKey()) != string(a.PublicKey()) {
		t.Fatal("identity changed", e)
	}
}
