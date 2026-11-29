// Package integration exercises the whole stack: a real QUIC connection on
// loopback, the Ferry handshake on top of it, and core's scheduler moving real
// bytes into a directory. Everything below the filesystem is real.
package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/core"
	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/identity"
	"github.com/sleep/ferry/internal/proto"
	"github.com/sleep/ferry/internal/transport"
	"github.com/zeebo/blake3"
)

// device bundles an identity with the device id the wire format uses.
type device struct {
	id     *identity.Identity
	device proto.DeviceID
	name   string
}

func newDevice(t *testing.T, name string) device {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	var d proto.DeviceID
	copy(d[:], deviceIDOf(id.PublicKey()))
	return device{id: id, device: d, name: name}
}

// deviceIDOf mirrors the transport's derivation so the two packages agree; the
// transport has its own test asserting this equality.
func deviceIDOf(pk ed25519.PublicKey) []byte {
	h := blake3.Sum256(pk)
	return h[:8]
}

// errorsIs is errors.Is, aliased so the intent stays readable at call sites.
func errorsIs(err, target error) bool { return errors.Is(err, target) }

// trust is the in-memory PeerVerifier both sides consult.
type trust struct {
	keys map[proto.DeviceID]ed25519.PublicKey
}

func newTrust() *trust { return &trust{keys: map[proto.DeviceID]ed25519.PublicKey{}} }

func (t *trust) add(d device) { t.keys[d.device] = d.id.PublicKey() }

func (t *trust) VerifyPeer(id proto.DeviceID, pk ed25519.PublicKey) (bool, error) {
	want, ok := t.keys[id]
	if !ok {
		return false, nil
	}
	return want.Equal(pk), nil
}

func cfgFor(d device, v transport.PeerVerifier) transport.Config {
	return transport.Config{
		Identity:      d.id,
		Verifier:      v,
		LocalDeviceID: d.device,
		LocalName:     d.name,
		Platform:      1,
		Features:      proto.FeatureResume,
		ChunkSize:     1 << 20,
		Timeout:       5 * time.Second,
	}
}

// writeRandom creates a file of size bytes with incompressible content.
func writeRandom(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestEndToEndOverQUIC(t *testing.T) {
	sender := newDevice(t, "mac")
	receiver := newDevice(t, "nas")
	senderTrust := newTrust()
	senderTrust.add(receiver)
	receiverTrust := newTrust()
	receiverTrust.add(sender)

	ln, err := transport.Listen("127.0.0.1:0", cfgFor(receiver, receiverTrust))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	dir := t.TempDir()
	src := filepath.Join(dir, "src", "report.pdf")
	const size = 12 << 20 // multi-chunk, non-round size on purpose
	writeRandom(t, src, size+1237)
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}

	type recvOutcome struct {
		res core.Result
		err error
	}
	recvCh := make(chan recvOutcome, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		sess, err := ln.Accept(ctx)
		if err != nil {
			recvCh <- recvOutcome{err: err}
			return
		}
		defer sess.CloseNow()
		// transport.Session.Conn satisfies core.Conn: same three methods.
		res, err := core.Receive(sess.Conn, dstDir, core.Config{})
		recvCh <- recvOutcome{res: res, err: err}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sess, err := transport.Dial(ctx, ln.Addr().String(), cfgFor(sender, senderTrust), receiver.id.PublicKey())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer sess.CloseNow()
	start := time.Now()
	sendRes, err := core.Send(sess.Conn, core.Manifest{Path: src, RelPath: "docs/report.pdf"}, core.Config{})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	elapsed := time.Since(start)

	got := <-recvCh
	if got.err != nil {
		t.Fatalf("receive: %v", got.err)
	}
	if sendRes.Bytes != int64(size)+1237 || got.res.Bytes != sendRes.Bytes {
		t.Fatalf("bytes sent=%d recv=%d", sendRes.Bytes, got.res.Bytes)
	}

	// Byte-for-byte equality is the only acceptable outcome.
	want, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, err := os.ReadFile(filepath.Join(dstDir, "docs", "report.pdf"))
	if err != nil {
		t.Fatalf("landed file: %v", err)
	}
	if !bytes.Equal(want, gotBytes) {
		t.Fatalf("content differs: %d vs %d bytes", len(want), len(gotBytes))
	}
	throughput := float64(sendRes.Bytes) / elapsed.Seconds() / (1 << 20)
	t.Logf("%d bytes end-to-end over QUIC in %v (%.1f MiB/s)", sendRes.Bytes, elapsed, throughput)

	// No staging file may survive a successful transfer.
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == "docs" {
			sub, _ := os.ReadDir(filepath.Join(dstDir, "docs"))
			for _, f := range sub {
				if filepath.Ext(f.Name()) == ".ferry-part" || f.Name() == "report.pdf.ferry-part" {
					t.Fatalf("staging file survived: %s", f.Name())
				}
			}
		}
	}
}

// An untrusted device must fail before a single byte of the file is read.
func TestEndToEndRejectsUntrustedDevice(t *testing.T) {
	sender := newDevice(t, "mac")
	receiver := newDevice(t, "nas")
	// The receiver has never paired with the sender.
	receiverTrust := newTrust()
	senderTrust := newTrust()
	senderTrust.add(receiver)

	ln, err := transport.Listen("127.0.0.1:0", cfgFor(receiver, receiverTrust))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	dir := t.TempDir()
	src := filepath.Join(dir, "secret.txt")
	writeRandom(t, src, 4096)
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = ln.Accept(ctx)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	sess, err := transport.Dial(ctx, ln.Addr().String(), cfgFor(sender, senderTrust), receiver.id.PublicKey())
	if err == nil {
		defer sess.CloseNow()
		_, err = core.Send(sess.Conn, core.Manifest{Path: src, RelPath: "secret.txt"}, core.Config{})
	}
	if err == nil {
		t.Fatal("transfer to an unpaired device succeeded")
	}
	if !errorsIs(err, errs.ErrUnauthorized) && !errorsIs(err, errs.ErrIdentity) {
		t.Fatalf("expected an authorization error, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dstDir, "secret.txt")); !os.IsNotExist(statErr) {
		t.Fatal("an unpaired device managed to create a file")
	}
}

// The negotiate path must survive a receiver that proposes a smaller chunk size
// than the sender wants: the transfer still has to be correct.
func TestEndToEndNegotiatedChunkSize(t *testing.T) {
	sender := newDevice(t, "mac")
	receiver := newDevice(t, "nas")
	senderTrust := newTrust()
	senderTrust.add(receiver)
	receiverTrust := newTrust()
	receiverTrust.add(sender)

	rcfg := cfgFor(receiver, receiverTrust)
	rcfg.ChunkSize = 64 << 10
	ln, err := transport.Listen("127.0.0.1:0", rcfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	dir := t.TempDir()
	src := filepath.Join(dir, "src", "chunked.bin")
	writeRandom(t, src, 3<<20)
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		sess transport.Session
		err  error
	}
	accCh := make(chan outcome, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		s, err := ln.Accept(ctx)
		accCh <- outcome{sess: s, err: err}
	}()

	scfg := cfgFor(sender, senderTrust)
	scfg.ChunkSize = 1 << 20
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sess, err := transport.Dial(ctx, ln.Addr().String(), scfg, receiver.id.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	defer sess.CloseNow()
	acc := <-accCh
	if acc.err != nil {
		t.Fatal(acc.err)
	}
	defer acc.sess.CloseNow()
	// Both sides must agree on the negotiated size.
	if sess.ChunkSize != acc.sess.ChunkSize {
		t.Fatalf("client negotiated %d, server %d", sess.ChunkSize, acc.sess.ChunkSize)
	}
	if sess.ChunkSize != 64<<10 {
		t.Fatalf("expected the smaller proposal to win, got %d", sess.ChunkSize)
	}

	go func() {
		_, _ = core.Receive(acc.sess.Conn, dstDir, core.Config{})
	}()
	if _, err := core.Send(sess.Conn, core.Manifest{Path: src, RelPath: "chunked.bin"}, core.Config{}); err != nil {
		t.Fatalf("send: %v", err)
	}
	want, _ := os.ReadFile(src)
	gotBytes, err := os.ReadFile(filepath.Join(dstDir, "chunked.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, gotBytes) {
		t.Fatal("content differs after chunk size negotiation")
	}
}
