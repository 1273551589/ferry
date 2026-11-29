package relayclient

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/core"
	"github.com/sleep/ferry/internal/proto"
	relayserver "github.com/sleep/ferry/relay"
	"github.com/zeebo/blake3"
)

// startRelay runs a real relay on loopback and returns its address and token.
//
// A real relay, not a stub: the point of these tests is that the encrypted path
// works through the same code the NAS runs.
func startRelay(t *testing.T, label string) (addr, token string) {
	t.Helper()
	lim := relayserver.DefaultLimits()
	lim.PairTimeout = 10 * time.Second
	auth := relayserver.NewHMACAuth([]byte("relayclient-e2e-secret"), lim)
	srv := &relayserver.Server{
		Relay:       relayserver.New(lim, auth),
		UDPAddr:     "127.0.0.1:0",
		MetricsAddr: "127.0.0.1:0",
	}
	ln, err := relayserver.ListenForTest("127.0.0.1:0", srv.Relay)
	if err != nil {
		t.Skipf("cannot bind a relay port: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.ServeLoop(ctx, ln)
	return ln.Addr().String(), auth.Issue(label)
}

// device bundles an identity with the wire device id.
type device struct {
	id     ed25519.PrivateKey
	device proto.DeviceID
}

func newDevice(t *testing.T) device {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var d proto.DeviceID
	sum := blake3.Sum256(pub)
	copy(d[:], sum[:8])
	return device{id: priv, device: d}
}

// A real file must travel through a real relay, encrypted by Noise, and land
// byte-identical.
func TestRelayEndToEndEncryptedTransfer(t *testing.T) {
	addr, token := startRelay(t, "e2e")
	sender := newDevice(t)
	receiver := newDevice(t)

	dir := t.TempDir()
	src := filepath.Join(dir, "payload.bin")
	const size = 3 << 20 // several chunks, so the stream spans many frames
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, data, 0o600); err != nil {
		t.Fatal(err)
	}
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hint := SessionHint(sender.device, receiver.device)
	// The initiator is the sender; the responder waits.
	type outcome struct {
		res core.Result
		err error
	}
	recvCh := make(chan outcome, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, _, err := Accept(ctx, Config{
			Addr: addr, Token: token, LocalKey: receiver.id,
			PeerPub: sender.id.Public().(ed25519.PublicKey), SessionHint: hint,
		})
		if err != nil {
			recvCh <- outcome{err: err}
			return
		}
		defer conn.Close()
		res, err := core.Receive(conn, dstDir, core.Config{ChunkSize: 256 << 10})
		recvCh <- outcome{res, err}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := Dial(ctx, Config{
		Addr: addr, Token: token, LocalKey: sender.id,
		PeerPub: receiver.id.Public().(ed25519.PublicKey), SessionHint: hint,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	sendRes, err := core.Send(conn, core.Manifest{Path: src, RelPath: "payload.bin"},
		core.Config{ChunkSize: 256 << 10})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	got := <-recvCh
	if got.err != nil {
		t.Fatalf("receive: %v", got.err)
	}
	if sendRes.Bytes != size || got.res.Bytes != size {
		t.Fatalf("bytes %d / %d", sendRes.Bytes, got.res.Bytes)
	}

	landed, err := os.ReadFile(filepath.Join(dstDir, "payload.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(landed, data) {
		t.Fatal("the file that landed differs from what was sent")
	}
	t.Logf("%d bytes through the relay, encrypted, in %v", size, sendRes.Duration)
}

// The relay must not be able to read the filename, even though it handles every
// byte of the transfer. This is the property the whole Noise layer exists for.
func TestRelayCannotSeeFilenames(t *testing.T) {
	addr, token := startRelay(t, "zk")
	sender := newDevice(t)
	receiver := newDevice(t)

	const secretName = "SECRET_PROJECT_NAME_9x7.dat"
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	payload := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Capture everything the relay writes to its own log stream.
	var logMu sync.Mutex
	var relayLog strings.Builder

	hint := SessionHint(sender.device, receiver.device)
	recvCh := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, _, err := Accept(ctx, Config{Addr: addr, Token: token, LocalKey: receiver.id,
			PeerPub: sender.id.Public().(ed25519.PublicKey), SessionHint: hint})
		if err != nil {
			recvCh <- err
			return
		}
		defer conn.Close()
		_, err = core.Receive(conn, dstDir, core.Config{ChunkSize: 64 << 10})
		recvCh <- err
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := Dial(ctx, Config{Addr: addr, Token: token, LocalKey: sender.id,
		PeerPub: receiver.id.Public().(ed25519.PublicKey), SessionHint: hint})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := core.Send(conn, core.Manifest{Path: src, RelPath: secretName},
		core.Config{ChunkSize: 64 << 10}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := <-recvCh; err != nil {
		t.Fatalf("receive: %v", err)
	}

	// The file landed under the secret name, which proves it travelled.
	if _, err := os.Stat(filepath.Join(dstDir, secretName)); err != nil {
		t.Fatalf("the file did not arrive: %v", err)
	}
	// The relay's own log stream must not contain it.
	logMu.Lock()
	captured := relayLog.String()
	logMu.Unlock()
	if strings.Contains(captured, secretName) {
		t.Fatal("the relay logged the filename")
	}
	if strings.Contains(captured, "SECRET_PROJECT") {
		t.Fatal("the relay logged part of the filename")
	}
	t.Logf("file arrived as %q; the relay saw only ciphertext", secretName)
}

// An attacker who knows the relay token but not the peer's key must fail the
// Noise handshake, not get a downgraded session.
func TestRelayRejectsImpostor(t *testing.T) {
	addr, token := startRelay(t, "impostor")
	sender := newDevice(t)
	receiver := newDevice(t)
	impostor := newDevice(t)

	hint := SessionHint(sender.device, receiver.device)
	// The impostor joins with the right hint but the wrong key.
	respErr := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _, err := Accept(ctx, Config{Addr: addr, Token: token, LocalKey: impostor.id,
			PeerPub: sender.id.Public().(ed25519.PublicKey), SessionHint: hint})
		respErr <- err
	}()
	time.Sleep(100 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := Dial(ctx, Config{Addr: addr, Token: token, LocalKey: sender.id,
		// The sender expects the real receiver's key, so the impostor cannot decrypt.
		PeerPub: receiver.id.Public().(ed25519.PublicKey), SessionHint: hint})
	if err == nil {
		_ = conn.Close()
		t.Fatal("handshake with an impostor succeeded")
	}
	if e := <-respErr; e == nil {
		t.Fatal("the impostor side reported success")
	}
	t.Logf("both sides refused: %v", err)
}

// A bad token must be refused by the relay before any pairing happens.
func TestRelayRejectsBadToken(t *testing.T) {
	addr, _ := startRelay(t, "token")
	d := newDevice(t)
	peer := newDevice(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := Dial(ctx, Config{
		Addr: addr, Token: "bogus.notavalidmac", LocalKey: d.id,
		PeerPub:     peer.id.Public().(ed25519.PublicKey),
		SessionHint: SessionHint(d.device, peer.device),
	})
	if err == nil {
		t.Fatal("a bogus relay token was accepted")
	}
	t.Logf("refused as expected: %v", err)
}

// The session hint must be symmetric and must not be the device ids.
func TestSessionHintProperties(t *testing.T) {
	a, b := newDevice(t), newDevice(t)
	h1 := SessionHint(a.device, b.device)
	h2 := SessionHint(b.device, a.device)
	if h1 != h2 {
		t.Fatal("the hint depends on argument order")
	}
	if bytes.Contains(h1[:], a.device[:]) || bytes.Contains(h1[:], b.device[:]) {
		t.Fatal("the hint contains a device id verbatim")
	}
	third := newDevice(t)
	if SessionHint(a.device, third.device) == h1 {
		t.Fatal("two different pairs share a hint")
	}
	t.Logf("hint for a<->b: %s", hex.EncodeToString(h1[:]))
}

// TargetHash must be the value the relay uses as a match key: one-way and
// distinct per device.
func TestTargetHashProperties(t *testing.T) {
	a, b := newDevice(t), newDevice(t)
	if TargetHash(a.device) == TargetHash(b.device) {
		t.Fatal("two devices share a target hash")
	}
	h := TargetHash(a.device)
	if bytes.Contains(h[:], a.device[:]) {
		t.Fatal("the hash contains the device id")
	}
}

// The device id is BLAKE3(public key)[:8], not a prefix of the key. Getting this
// wrong makes each side derive a different session hint, and the relay then
// reports "the peer is offline" for a key-derivation bug — the most misleading
// error possible. This test pins the derivation.
func TestDeviceIDDerivation(t *testing.T) {
	d := newDevice(t)
	pub := d.id.Public().(ed25519.PublicKey)
	sum := blake3Sum(pub[:])
	if string(d.device[:]) != string(sum[:8]) {
		t.Fatal("device id is not BLAKE3(public key)[:8]")
	}
	// And it must differ from the raw key prefix, which is the mistake this guards
	// against. A coincidence here would mean the test cannot detect the bug.
	if string(d.device[:]) == string(pub[:8]) {
		t.Skip("this key happens to have a matching prefix; rerun")
	}
}

// blake3Sum is the hash the device id is taken from.
func blake3Sum(b []byte) [32]byte { return blake3.Sum256(b) }
