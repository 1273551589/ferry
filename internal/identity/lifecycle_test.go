package identity

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/sleep/ferry/test/testskip"
)

func TestKeyPerm(t *testing.T) { TestKeyRoundTripAndPermission(t) }
func TestPublicLifecycle(t *testing.T) {
	defer testskip.SkipIfNotUnixPermissionModel(t)
	t.Setenv("HOME", t.TempDir())
	p, e := KeyPath()
	if e != nil {
		t.Fatal(e)
	}
	if _, e = Load(); e == nil {
		t.Fatal("missing load")
	}
	i, e := LoadOrCreate()
	if e != nil {
		t.Fatal(e)
	}
	j, e := LoadOrCreate()
	if e != nil || j.DeviceID() != i.DeviceID() {
		t.Fatal(e)
	}
	j, e = Load()
	if e != nil || j.Fingerprint() != i.Fingerprint() {
		t.Fatal(e)
	}
	msg := []byte("authentication transcript")
	if !ed25519.Verify(j.PublicKey(), msg, j.Sign(msg)) {
		t.Fatal("signature")
	}
	for _, s := range []string{fmt.Sprintf("%v", i), fmt.Sprintf("%#v", i)} {
		if stringsContainsSecret(s, i.key) {
			t.Fatal("private key logging")
		}
	}
	if e = Save(i); !errors.Is(e, os.ErrExist) {
		t.Fatal("must not overwrite", e)
	}
	if e = os.Remove(p); e != nil {
		t.Fatal(e)
	}
	if e = Save(i); e != nil {
		t.Fatal(e)
	}
	if e = os.Chmod(p, 0644); e != nil {
		t.Fatal(e)
	}
	if _, e = LoadOrCreate(); e == nil {
		t.Fatal("weak permissions")
	}
}
func stringsContainsSecret(s string, key []byte) bool {
	return bytes.Contains([]byte(s), key) || bytes.Contains([]byte(s), key[:32])
}
func TestMissingHome(t *testing.T) {
	// KeyPath resolves the home directory from HOME on Unix and USERPROFILE on
	// Windows, so clearing HOME proves nothing there.
	if runtime.GOOS == "windows" {
		t.Skip("HOME is not how Windows names the home directory")
	}
	t.Setenv("HOME", "")
	if _, e := KeyPath(); e == nil {
		t.Fatal("home")
	}
	if _, e := Load(); e == nil {
		t.Fatal("load")
	}
	if _, e := LoadOrCreate(); e == nil {
		t.Fatal("load create")
	}
	if e := Save(nil); e == nil {
		t.Fatal("save")
	}
}
func TestKeyFailures(t *testing.T) {
	dir := t.TempDir()
	if e := saveAt(filepath.Join(dir, "id"), nil); e == nil {
		t.Fatal("nil identity")
	}
	p := filepath.Join(dir, "not-dir")
	_ = os.WriteFile(p, nil, 0600)
	i, _ := Generate()
	if e := saveAt(filepath.Join(p, "id"), i); e == nil {
		t.Fatal("mkdir")
	}
	if _, e := loadAt(p); e == nil {
		t.Fatal("empty key")
	}
	if _, e := loadAt(filepath.Join(p, "id")); e == nil {
		t.Fatal("open parent")
	}
	var r MemoryTrustRepo
	pk := i.PublicKey()
	d := TrustedDevice{DeviceID: DeviceID(pk), PK: pk}
	if e := r.Trust(d); e != nil {
		t.Fatal(e)
	}
	d.PK[0] ^= 1
	stored, e := r.Get(d.DeviceID)
	if e != nil {
		t.Fatal(e)
	}
	if bytes.Equal(d.PK, stored.PK) {
		t.Fatal("alias retained")
	}
	stored.PK[0] ^= 1
	list, e := r.List()
	if e != nil {
		t.Fatal(e)
	}
	if bytes.Equal(stored.PK, list[0].PK) {
		t.Fatal("get alias")
	}
	if _, e = r.Get("missing"); e == nil {
		t.Fatal("missing get")
	}
}
func TestConcurrentTrust(t *testing.T) {
	r := NewMemoryTrustRepo()
	i, _ := Generate()
	d := TrustedDevice{DeviceID: i.DeviceID(), PK: i.PublicKey()}
	var wg sync.WaitGroup
	for n := 0; n < 8; n++ {
		wg.Go(func() {
			for j := 0; j < 100; j++ {
				if e := r.Trust(d); e != nil {
					t.Error(e)
				}
				_, _ = r.IsTrusted(d.DeviceID, d.PK)
				_, _ = r.List()
				_, _ = r.Get(d.DeviceID)
				_ = r.Revoke(d.DeviceID)
			}
		})
	}
	wg.Wait()
}

type badRandom struct{}

func (badRandom) Read([]byte) (int, error) { return 0, errors.New("entropy unavailable") }
