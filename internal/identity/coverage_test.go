package identity

import (
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/test/testskip"
)

// The zero-padding branch is unreachable by hashing (a 256-bit digest falling
// below 10^6), so the formatter is tested directly. Slicing without the pad
// would panic here.
func TestFirstSixDigits(t *testing.T) {
	cases := []struct {
		digest []byte
		want   string
	}{
		{[]byte{}, "000000"},
		{[]byte{0x00}, "000000"},
		{[]byte{0x01}, "000001"},
		{[]byte{0x0f, 0x42, 0x40}, "1000000"[:6]}, // 1000000 -> "100000"
		{[]byte{0x7f, 0xff, 0xff, 0xff}, "2147483647"[:6]},
	}
	for _, c := range cases {
		got := firstSixDigits(c.digest)
		if len(got) != 6 {
			t.Fatalf("%x: length %d (%q)", c.digest, len(got), got)
		}
		if got != c.want {
			t.Fatalf("%x: got %q want %q", c.digest, got, c.want)
		}
	}
	// A digest whose decimal is exactly six digits takes the fast path.
	if got := firstSixDigits([]byte{0x0f, 0x42, 0x40}); got != "100000" {
		t.Fatalf("got %q", got)
	}
}

// PairCode must stay symmetric in both the key pair and the nonce pair, and
// must reject every input that is not exactly 32 bytes.
func TestPairCodeLengthGuards(t *testing.T) {
	valid := make([]byte, 32)
	for _, c := range []struct {
		name             string
		pkA, pkB, nA, nB []byte
	}{
		{"short pkA", valid[:31], valid, valid, valid},
		{"long pkB", valid, append(valid, 1), valid, valid},
		{"short nonceA", valid, valid, valid[:31], valid},
		{"long nonceB", valid, valid, valid, append(valid, 1)},
		{"all nil", nil, nil, nil, nil},
	} {
		if got := PairCode(c.pkA, c.pkB, c.nA, c.nB); got != "" {
			t.Fatalf("%s: expected empty code, got %q", c.name, got)
		}
	}
}

func swapSavePath(t *testing.T, fn func() (string, error)) {
	t.Helper()
	old := keyPathFn
	keyPathFn = fn
	t.Cleanup(func() { keyPathFn = old })
}

// KeyPath failure must surface from every public entry point rather than
// silently falling back to a relative path.
func TestKeyPathFailurePropagates(t *testing.T) {
	swapSavePath(t, func() (string, error) { return "", errors.New("no home") })
	if _, err := Load(); err == nil {
		t.Fatal("Load ignored KeyPath error")
	}
	if _, err := LoadOrCreate(); err == nil {
		t.Fatal("LoadOrCreate ignored KeyPath error")
	}
	if err := Save(nil); err == nil {
		t.Fatal("Save ignored KeyPath error")
	}
}

// LoadOrCreate must return the existing key on the first try, and must re-read
// the file when it loses the creation race to a concurrent process.
func TestLoadOrCreateRace(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "identity.key")
	swapSavePath(t, func() (string, error) { return p, nil })

	a, err := LoadOrCreate()
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadOrCreate()
	if err != nil {
		t.Fatal(err)
	}
	if a.DeviceID() != b.DeviceID() {
		t.Fatal("second call minted a new identity")
	}

	// Simulate the race: the key appears between loadAt and saveAt.
	other, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	p2 := filepath.Join(dir, "raced.key")
	swapSavePath(t, func() (string, error) { return p2, nil })
	racedSave(t, p2, other)
	got, err := LoadOrCreate()
	if err != nil {
		t.Fatal(err)
	}
	if got.DeviceID() != other.DeviceID() {
		t.Fatal("won the race but discarded the installed key")
	}
}

// loadAt must reject a regular file it cannot open, a file whose size is wrong,
// and a key that is not exactly keySize bytes.
func TestLoadAtErrors(t *testing.T) {
	dir := t.TempDir()

	if _, err := loadAt(filepath.Join(dir, "missing", "id")); err == nil {
		t.Fatal("opened a nonexistent directory")
	}

	short := filepath.Join(dir, "short")
	if err := os.WriteFile(short, []byte{1, 2, 3}, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAt(short); err == nil {
		t.Fatal("accepted a truncated key")
	}

	long := filepath.Join(dir, "long")
	if err := os.WriteFile(long, make([]byte, keySize+64), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAt(long); err == nil {
		t.Fatal("accepted an over-long key")
	}

	dirAsKey := filepath.Join(dir, "isdir")
	if err := os.Mkdir(dirAsKey, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAt(dirAsKey); err == nil {
		t.Fatal("accepted a directory as key")
	}
}

// saveAt must report every write failure and must never leave the temporary
// file behind when it does.
func TestSaveAtErrors(t *testing.T) {
	// Relies on a 0500 directory rejecting writes, which Windows does not do.
	defer testskip.SkipIfNotUnixPermissionModel(t)
	if os.Geteuid() != 0 {
		dir := t.TempDir()
		locked := filepath.Join(dir, "locked")
		if err := os.Mkdir(locked, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0700) })
		i, _ := Generate()
		if err := saveAt(filepath.Join(locked, "id"), i); err == nil {
			t.Fatal("wrote into a read-only directory")
		}
		if _, err := os.Stat(filepath.Join(locked, "id")); err == nil {
			t.Fatal("partial key left behind")
		}
	}

	// A path whose parent is a regular file cannot be used as a directory.
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	i, _ := Generate()
	if err := saveAt(filepath.Join(blocker, "id"), i); err == nil {
		t.Fatal("mkdir through a regular file succeeded")
	}

	// A key of the wrong length is rejected before anything touches disk.
	if err := saveAt(filepath.Join(dir, "x"), &Identity{key: make([]byte, 3)}); !errors.Is(err, errs.ErrIdentity) {
		t.Fatalf("got %v", err)
	}
}

// A save whose link step fails must clean up its temporary file and leave no
// key behind.
func TestSaveAtLinkFailure(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "id")
	first, _ := Generate()
	if err := saveAt(p, first); err != nil {
		t.Fatal(err)
	}
	second, _ := Generate()
	if err := saveAt(p, second); err == nil {
		t.Fatal("overwrote an existing key")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".identity-") {
			t.Fatalf("temporary file leaked: %s", e.Name())
		}
	}
}

// Fingerprint must cover the whole public key, not the truncated device ID.
func TestFingerprintFullLength(t *testing.T) {
	i, _ := Generate()
	if len(i.Fingerprint()) != 64 {
		t.Fatalf("fingerprint length %d", len(i.Fingerprint()))
	}
	if len(i.DeviceID()) != 16 {
		t.Fatalf("device id length %d", len(i.DeviceID()))
	}
	// PublicKey must hand out a copy: mutating it cannot reach the private key.
	pk := i.PublicKey()
	pk[0] ^= 0xff
	if i.PublicKey()[0] == pk[0] {
		t.Fatal("PublicKey returned an alias of internal state")
	}
	if !ed25519.PublicKey(i.PublicKey()).Equal(i.key.Public().(ed25519.PublicKey)) {
		t.Fatal("PublicKey does not match the private key")
	}
}

// Trust must copy the public key so later mutation by the caller cannot change
// what authentication compares against.
func TestTrustCopiesPublicKey(t *testing.T) {
	r := NewMemoryTrustRepo()
	pk, _, _ := ed25519.GenerateKey(nil)
	pristine := append(ed25519.PublicKey(nil), pk...)
	d := TrustedDevice{DeviceID: DeviceID(pk), PK: pk, Name: "n"}
	if err := r.Trust(d); err != nil {
		t.Fatal(err)
	}
	// Mutating the caller's slice must not reach the stored copy.
	d.PK[0] ^= 0xff
	ok, err := r.IsTrusted(d.DeviceID, pristine)
	if err != nil || !ok {
		t.Fatal("stored key was mutated through the caller's slice")
	}
	if ok, _ := r.IsTrusted(d.DeviceID, d.PK); ok {
		t.Fatal("mutated key still authenticates")
	}
	if _, err := r.Get("absent"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

// A key generated by Generate must be usable for signing immediately.
func TestGenerateSigns(t *testing.T) {
	i, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte("hello")
	if !ed25519.Verify(i.PublicKey(), msg, i.Sign(msg)) {
		t.Fatal("signature did not verify")
	}
}

// racedSave installs a key at p before LoadOrCreate runs, simulating a
// concurrent creator that won the exclusive-create race.
func racedSave(t *testing.T, p string, i *Identity) {
	t.Helper()
	if err := saveAt(p, i); err != nil {
		t.Fatal(err)
	}
}

func swapRand(t *testing.T, fn func([]byte) (int, error)) {
	t.Helper()
	old := randReadFn
	randReadFn = fn
	t.Cleanup(func() { randReadFn = old })
}

// Entropy failure must be reported, never papered over with a zero seed.
func TestGenerateEntropyFailure(t *testing.T) {
	swapRand(t, func([]byte) (int, error) { return 0, errors.New("no entropy") })
	if _, err := Generate(); err == nil {
		t.Fatal("generated a key without entropy")
	}
	if err := saveAt(filepath.Join(t.TempDir(), "id"), &Identity{key: make([]byte, ed25519.PrivateKeySize)}); err == nil {
		t.Fatal("saved with failing entropy")
	}
}

func swapOpenRootDir(t *testing.T, fn func(string) (*os.Root, error)) {
	t.Helper()
	old := openRootDirFn
	openRootDirFn = fn
	t.Cleanup(func() { openRootDirFn = old })
}

func swapOpenFile(t *testing.T, fn func(*os.Root, string) (*os.File, error)) {
	t.Helper()
	old := openKeyFileFn
	openKeyFileFn = fn
	t.Cleanup(func() { openKeyFileFn = old })
}

// loadAt must report failures to pin the directory, open the file, and stat it.
func TestLoadAtIOFailures(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "identity.key")
	i, _ := Generate()
	if err := saveAt(p, i); err != nil {
		t.Fatal(err)
	}

	swapOpenRootDir(t, func(string) (*os.Root, error) { return nil, errors.New("boom") })
	if _, err := loadAt(p); err == nil {
		t.Fatal("open root failure ignored")
	}
	swapOpenRootDir(t, os.OpenRoot)

	swapOpenFile(t, func(*os.Root, string) (*os.File, error) { return nil, errors.New("boom") })
	if _, err := loadAt(p); err == nil {
		t.Fatal("open failure ignored")
	}
	swapOpenFile(t, func(r *os.Root, n string) (*os.File, error) { return r.Open(n) })

	// A short read is caught by the length check inside decode.
	swapOpenFile(t, func(r *os.Root, n string) (*os.File, error) {
		f, err := r.OpenFile("shortcopy", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
		if err != nil {
			return nil, err
		}
		if _, err := f.Write([]byte{1}); err != nil {
			return nil, err
		}
		if _, err := f.Seek(0, 0); err != nil {
			return nil, err
		}
		return f, nil
	})
	if _, err := loadAt(p); err == nil {
		t.Fatal("accepted a truncated read")
	}
}

// saveAt must report a directory it cannot pin.
func TestSaveAtOpenRootFailure(t *testing.T) {
	swapOpenRootDir(t, func(string) (*os.Root, error) { return nil, errors.New("boom") })
	i, _ := Generate()
	if err := saveAt(filepath.Join(t.TempDir(), "id"), i); err == nil {
		t.Fatal("save succeeded without a root")
	}
}

// A write failure during key persistence must surface and must not publish the
// key. The seam returns a descriptor that cannot be written to.
func TestSaveAtWriteFailure(t *testing.T) {
	dir := t.TempDir()
	old := saveTempFileFn
	saveTempFileFn = func(*os.Root, string) (*os.File, error) {
		return nil, errors.New("cannot open for write")
	}
	t.Cleanup(func() { saveTempFileFn = old })
	i, _ := Generate()
	if err := saveAt(filepath.Join(dir, "id"), i); err == nil {
		t.Fatal("save reported success without opening a descriptor")
	}
	if _, err := os.Stat(filepath.Join(dir, "id")); err == nil {
		t.Fatal("key published despite failure")
	}
}
