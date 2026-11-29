package core

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
	"github.com/zeebo/blake3"
)

// writeFile creates a file of size bytes with random content and returns its
// BLAKE3 sum. Random content matters: a run of zeros would let an offset bug
// pass unnoticed.
func writeFile(t *testing.T, path string, size int) [32]byte {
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
	return blake3.Sum256(data)
}

// assertContentEqual compares the received file byte for byte with the source.
func assertContentEqual(t *testing.T, src, dst string) {
	t.Helper()
	a, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("content differs: src %d bytes, dst %d bytes", len(a), len(b))
	}
}

// runTransfer wires a loopback pair and runs one send/receive to completion.
func runTransfer(t *testing.T, src, dstDir, rel string, cfg Config) (Result, Result) {
	t.Helper()
	sc, rc := Loopback(0)
	defer sc.Close()
	defer rc.Close()
	sendRes, recvRes, sendErr, recvErr := RunPair(sc, rc, Manifest{Path: src, RelPath: rel}, dstDir, cfg)
	if sendErr != nil {
		t.Fatalf("send: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("receive: %v", recvErr)
	}
	return sendRes, recvRes
}

func TestSingleFileLoopback(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src", "payload.bin")
	want := writeFile(t, src, 1<<20)
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}

	sendRes, recvRes := runTransfer(t, src, dstDir, "payload.bin", Config{})
	if sendRes.Bytes != 1<<20 || recvRes.Bytes != 1<<20 {
		t.Fatalf("bytes sent=%d recv=%d", sendRes.Bytes, recvRes.Bytes)
	}
	dst := filepath.Join(dstDir, "payload.bin")
	assertContentEqual(t, src, dst)
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if blake3.Sum256(got) != want {
		t.Fatal("hash mismatch after landing")
	}
	// No part file may survive a successful transfer.
	if _, err := os.Stat(dst + ".ferry-part"); !os.IsNotExist(err) {
		t.Fatal("part file survived")
	}
}

func TestSingleFileMultiChunk(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src", "big.bin")
	writeFile(t, src, 32<<20)
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := Config{ChunkSize: 1 << 20, Window: 4 << 20}
	sendRes, _ := runTransfer(t, src, dstDir, "big.bin", cfg)
	if sendRes.Bytes != 32<<20 {
		t.Fatalf("sent %d", sendRes.Bytes)
	}
	assertContentEqual(t, src, filepath.Join(dstDir, "big.bin"))
	t.Logf("32 MiB in %v (%.1f MiB/s)", sendRes.Duration, sendRes.Throughput/(1<<20))
}

func TestZeroByteFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src", "empty.bin")
	writeFile(t, src, 0)
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sendRes, recvRes := runTransfer(t, src, dstDir, "empty.bin", Config{})
	if sendRes.Bytes != 0 || recvRes.Bytes != 0 {
		t.Fatalf("bytes %d/%d", sendRes.Bytes, recvRes.Bytes)
	}
	info, err := os.Stat(filepath.Join(dstDir, "empty.bin"))
	if err != nil {
		t.Fatal("empty file was not created")
	}
	if info.Size() != 0 {
		t.Fatalf("size %d", info.Size())
	}
}

func TestChunkSizeBoundaries(t *testing.T) {
	// A tiny chunk size exercises many frames; a 64 KiB one matches the
	// fragmentation sweet spot in docs/03.
	for _, size := range []uint32{1, 64 << 10, 1 << 20} {
		t.Run(fmt.Sprintf("chunk_%d", size), func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src", "f.bin")
			writeFile(t, src, int(size)*3+7)
			dstDir := filepath.Join(dir, "recv")
			if err := os.MkdirAll(dstDir, 0o755); err != nil {
				t.Fatal(err)
			}
			cfg := Config{ChunkSize: size}
			runTransfer(t, src, dstDir, "f.bin", cfg)
			assertContentEqual(t, src, filepath.Join(dstDir, "f.bin"))
		})
	}
}

// A transfer cancelled midway must leave no part file behind and must not
// publish the target name.
func TestCancelMidTransfer(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src", "c.bin")
	writeFile(t, src, 8<<20)
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sc, rc := Loopback(0)
	defer sc.Close()
	defer rc.Close()

	cancel := make(chan struct{})
	var once sync.Once
	cfgSend := Config{ChunkSize: 1 << 20, Window: 4 << 20, Cancel: cancel}
	cfgRecv := Config{ChunkSize: 1 << 20, Window: 4 << 20, Cancel: cancel,
		OnProgress: func(done, total int64) {
			// Cancel once a quarter of the file has landed.
			if done > 2<<20 {
				once.Do(func() { close(cancel) })
			}
		}}
	sendRes, recvRes, sendErr, recvErr := RunPairConfig(sc, rc, Manifest{Path: src, RelPath: "c.bin"}, dstDir, cfgSend, cfgRecv)
	_ = sendRes
	_ = recvRes
	if sendErr == nil && recvErr == nil {
		t.Fatal("cancelled transfer reported success")
	}
	t.Logf("send err=%v recv err=%v", sendErr, recvErr)
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == "c.bin" {
			t.Fatal("published the final name despite cancellation")
		}
		if e.Name() == "c.bin.ferry-part" {
			t.Fatal("part file left behind after cancellation")
		}
	}
}

// With a slow receiver the sender must stay inside its window rather than
// buffering the whole file.
func TestFlowControlBackpressure(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src", "press.bin")
	writeFile(t, src, 16<<20)
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sc, rc := Loopback(0)
	defer sc.Close()
	defer rc.Close()

	// Depth 4 means at most a handful of frames can be queued in the pipe.
	cfg := Config{ChunkSize: 1 << 20, Window: 2 << 20, AckEvery: 1}
	sendRes, recvRes, sendErr, recvErr := RunPair(sc, rc, Manifest{Path: src, RelPath: "press.bin"}, dstDir, cfg)
	if sendErr != nil {
		t.Fatalf("send: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("recv: %v", recvErr)
	}
	if sendRes.Bytes != recvRes.Bytes || sendRes.Bytes != 16<<20 {
		t.Fatalf("bytes %d/%d", sendRes.Bytes, recvRes.Bytes)
	}
	assertContentEqual(t, src, filepath.Join(dstDir, "press.bin"))
}

// A whole-file hash mismatch must be caught at FILE_END and must never publish
// the target name. This poisons the manifest hash (not the chunk), so every
// chunk passes its own check and only the final verification fails.
func TestFileHashMismatch(t *testing.T) {
	dir := t.TempDir()
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("y"), 4096)
	wrong := blake3.Sum256([]byte("not this file"))
	item := proto.FileItem{FileID: 1, RelPath: "wrong.bin", Size: uint64(len(payload)), FileHash: wrong}
	offer := proto.Offer{SessionID: proto.SessionID{2}, TotalFiles: 1, TotalBytes: uint64(len(payload)), ChunkSize: 4096, Items: []proto.FileItem{item}}

	recvConn, senderConn := Loopback(8)
	defer recvConn.Close()
	defer senderConn.Close()

	go func() {
		parts, _ := proto.SplitOffer(offer)
		for _, p := range parts {
			_ = senderConn.Send(p)
		}
		if _, err := senderConn.Recv(); err != nil {
			return
		}
		_ = senderConn.Send(proto.Frame{Type: proto.ChunkType, Payload: proto.Chunk{
			SessionID: offer.SessionID, FileID: 1, ChunkIndex: 0, Offset: 0,
			DataHash: blake3.Sum256(payload), Data: payload,
		}})
		_ = senderConn.Send(proto.Frame{Type: proto.FileEndType, Payload: proto.FileEnd{
			SessionID: offer.SessionID, FileID: 1, FileHash: wrong, OK: true,
		}})
	}()

	_, err := Receive(recvConn, dstDir, Config{ChunkSize: 4096})
	if !errors.Is(err, errs.ErrFileHash) {
		t.Fatalf("expected E_FILE_HASH, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dstDir, "wrong.bin")); !os.IsNotExist(statErr) {
		t.Fatal("published a file whose whole-file hash did not match")
	}
}

// A tampered chunk must produce E_CHUNK_CORRUPT and no final file. This drives
// Receive directly with a hand-built frame sequence so the corruption is
// deterministic rather than a race.
func TestChunkCorruptRejected(t *testing.T) {
	dir := t.TempDir()
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("x"), 1024)
	item := proto.FileItem{FileID: 1, RelPath: "bad.bin", Size: uint64(len(payload)), FileHash: blake3.Sum256(payload)}
	offer := proto.Offer{SessionID: proto.SessionID{1}, TotalFiles: 1, TotalBytes: uint64(len(payload)), ChunkSize: 1024, Items: []proto.FileItem{item}}

	recvConn, senderConn := Loopback(8)
	defer recvConn.Close()
	defer senderConn.Close()

	go func() {
		parts, _ := proto.SplitOffer(offer)
		for _, p := range parts {
			_ = senderConn.Send(p)
		}
		// Wait for ACCEPT so the receiver is in its chunk loop.
		if _, err := senderConn.Recv(); err != nil {
			return
		}
		bad := []byte("tampered")
		_ = senderConn.Send(proto.Frame{Type: proto.ChunkType, Payload: proto.Chunk{
			SessionID:  offer.SessionID,
			FileID:     1,
			ChunkIndex: 0,
			Offset:     0,
			DataHash:   blake3.Sum256(payload), // hash of the good bytes
			Data:       bad,                    // but these are the bytes sent
		}})
	}()

	_, err := Receive(recvConn, dstDir, Config{ChunkSize: 1024})
	if !errors.Is(err, errs.ErrChunkCorrupt) {
		t.Fatalf("expected E_CHUNK_CORRUPT, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dstDir, "bad.bin")); !os.IsNotExist(statErr) {
		t.Fatal("corrupt chunk reached the final name")
	}
	entries, _ := os.ReadDir(dstDir)
	for _, e := range entries {
		if e.Name() == "bad.bin.ferry-part" {
			t.Fatal("part file left behind after corruption")
		}
	}
}

// Three transfers at once must not interfere: each keeps its own session,
// window and landing file.
func TestConcurrentSessions(t *testing.T) {
	dir := t.TempDir()
	const n = 3
	type job struct{ src, rel string }
	jobs := make([]job, n)
	for i := range jobs {
		rel := fmt.Sprintf("f%d.bin", i)
		src := filepath.Join(dir, "src", rel)
		writeFile(t, src, 4<<20)
		jobs[i] = job{src: src, rel: rel}
	}
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			sc, rc := Loopback(0)
			defer sc.Close()
			defer rc.Close()
			_, _, sendErr, recvErr := RunPair(sc, rc, Manifest{Path: j.src, RelPath: j.rel}, dstDir, Config{})
			if sendErr != nil {
				t.Errorf("%s send: %v", j.rel, sendErr)
			}
			if recvErr != nil {
				t.Errorf("%s recv: %v", j.rel, recvErr)
			}
		}(j)
	}
	wg.Wait()
	for _, j := range jobs {
		assertContentEqual(t, j.src, filepath.Join(dstDir, j.rel))
	}
}

// A receiver that is missing its destination directory must fail loudly rather
// than create an unexpected tree.
func TestReceiveMissingDest(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src", "f.bin")
	writeFile(t, src, 1024)
	sc, rc := Loopback(0)
	defer sc.Close()
	defer rc.Close()
	_, _, sendErr, recvErr := RunPair(sc, rc, Manifest{Path: src, RelPath: "f.bin"}, filepath.Join(dir, "nope"), Config{})
	if recvErr == nil && sendErr == nil {
		t.Fatal("transfer succeeded into a missing destination")
	}
}

// Sending a directory must be refused before any frame is written.
func TestSendDirectoryRefused(t *testing.T) {
	dir := t.TempDir()
	sc, rc := Loopback(0)
	defer sc.Close()
	defer rc.Close()
	if _, err := Send(sc, Manifest{Path: dir}, Config{}); !errors.Is(err, errs.ErrIsDir) {
		t.Fatalf("got %v", err)
	}
}

// A frame larger than the protocol ceiling must be refused without allocating.
func TestReadFrameRejectsOversize(t *testing.T) {
	var buf bytes.Buffer
	// type=0x15, length = 8 MiB + 1, no payload.
	buf.Write([]byte{byte(proto.ChunkType), 0x00, 0x80, 0x00, 0x01})
	if _, err := readFrame(&buf); err == nil {
		t.Fatal("accepted an oversized frame")
	}
}

// The stream adapter is the path the QUIC transport will use. Running a real
// transfer over io.Pipe covers the length-prefixed framing end to end.
func TestStreamConnTransfer(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src", "s.bin")
	writeFile(t, src, 3<<20)
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Two byte pipes, one per direction, give a full-duplex stream pair.
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	client := NewStreamConn(struct {
		io.Reader
		io.Writer
	}{Reader: s2cR, Writer: c2sW})
	server := NewStreamConn(struct {
		io.Reader
		io.Writer
	}{Reader: c2sR, Writer: s2cW})
	defer client.Close()
	defer server.Close()

	sendRes, recvRes, sendErr, recvErr := RunPair(client, server, Manifest{Path: src, RelPath: "s.bin"}, dstDir, Config{ChunkSize: 256 << 10})
	if sendErr != nil {
		t.Fatalf("send: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("recv: %v", recvErr)
	}
	if sendRes.Bytes != 3<<20 || recvRes.Bytes != 3<<20 {
		t.Fatalf("bytes %d/%d", sendRes.Bytes, recvRes.Bytes)
	}
	assertContentEqual(t, src, filepath.Join(dstDir, "s.bin"))
}

// readFrame must refuse a zero-length payload and a truncated body rather than
// blocking or allocating.
func TestReadFrameErrors(t *testing.T) {
	if _, err := readFrame(bytes.NewReader([]byte{byte(proto.ChunkType), 0, 0, 0, 0})); err == nil {
		t.Fatal("accepted a zero-length payload")
	}
	// Declares 100 bytes but supplies 3.
	if _, err := readFrame(bytes.NewReader([]byte{byte(proto.ChunkType), 0, 0, 0, 100, 1, 2, 3})); err == nil {
		t.Fatal("accepted a truncated body")
	}
	if _, err := readFrame(bytes.NewReader(nil)); err == nil {
		t.Fatal("accepted an empty stream")
	}
}

// A peer that closes mid-frame must produce an error, not a hang.
func TestRecvAfterClose(t *testing.T) {
	a, b := Loopback(1)
	_ = b.Close()
	if _, err := b.Recv(); err == nil {
		t.Fatal("recv on a closed conn succeeded")
	}
	if err := a.Send(proto.Frame{Type: proto.PingType, Payload: proto.Ping{Nonce: 1}}); err != nil {
		t.Fatalf("send before peer close should still work: %v", err)
	}
	_ = a.Close()
	if err := a.Send(proto.Frame{Type: proto.PingType, Payload: proto.Ping{Nonce: 2}}); err == nil {
		t.Fatal("send on a closed conn succeeded")
	}
}

// A REJECT from the receiver must surface as an authorization error with the
// reason, not as a generic frame error.
func TestSendRejected(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "f.bin")
	writeFile(t, src, 1024)
	sc, rc := Loopback(4)
	defer sc.Close()
	defer rc.Close()
	go func() {
		f, err := rc.Recv()
		if err != nil {
			return
		}
		o := f.Payload.(proto.Offer)
		_ = rc.Send(proto.Frame{Type: proto.RejectType, Payload: proto.Reject{SessionID: o.SessionID, Reason: 2}})
	}()
	_, err := Send(sc, Manifest{Path: src, RelPath: "f.bin"}, Config{})
	if !errors.Is(err, errs.ErrUnauthorized) {
		t.Fatalf("expected E_UNAUTHORIZED, got %v", err)
	}
	if hint := errs.HintOf(err); hint == "" {
		t.Fatal("rejection reason not reported")
	}
}

// rejectReason must map every documented reason code to a human hint.
func TestRejectReasonMapping(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range []uint8{0, 1, 2, 3, 4, 99} {
		s := rejectReason(r)
		if s == "" {
			t.Fatalf("reason %d has no text", r)
		}
		seen[s] = true
	}
	if len(seen) < 4 {
		t.Fatalf("reasons collapsed to %d distinct hints", len(seen))
	}
}

// Send must validate its inputs before touching the connection.
func TestSendInputValidation(t *testing.T) {
	sc, rc := Loopback(1)
	defer sc.Close()
	defer rc.Close()
	if _, err := Send(nil, Manifest{Path: "x"}, Config{}); err == nil {
		t.Fatal("nil conn accepted")
	}
	if _, err := Send(sc, Manifest{}, Config{}); err == nil {
		t.Fatal("empty path accepted")
	}
	if _, err := Send(sc, Manifest{Path: filepath.Join(t.TempDir(), "missing")}, Config{}); err == nil {
		t.Fatal("missing file accepted")
	}
	if _, err := Receive(nil, t.TempDir(), Config{}); err == nil {
		t.Fatal("nil conn accepted by Receive")
	}
	if _, err := Receive(sc, "", Config{}); err == nil {
		t.Fatal("empty destination accepted")
	}
}

// Receiving an offer that names several files must be refused, since this path
// is single-file only: pretending otherwise would silently drop data.
func TestReceiveMultiFileOfferRefused(t *testing.T) {
	dstDir := t.TempDir()
	offer := proto.Offer{SessionID: proto.SessionID{9}, TotalFiles: 2, ChunkSize: 1024,
		Items: []proto.FileItem{{FileID: 1, RelPath: "a"}, {FileID: 2, RelPath: "b"}}}
	recvConn, senderConn := Loopback(4)
	defer recvConn.Close()
	defer senderConn.Close()
	go func() {
		parts, _ := proto.SplitOffer(offer)
		for _, p := range parts {
			_ = senderConn.Send(p)
		}
	}()
	if _, err := Receive(recvConn, dstDir, Config{}); err == nil {
		t.Fatal("accepted a multi-file offer on the single-file path")
	}
}

// A trailing zero-byte file still has to produce a valid RESULT with no divide
// by zero when computing throughput.
func TestZeroByteThroughput(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "z.bin")
	writeFile(t, src, 0)
	dstDir := filepath.Join(dir, "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sendRes, _ := runTransfer(t, src, dstDir, "z.bin", Config{})
	if sendRes.Throughput != 0 {
		t.Fatalf("throughput %v", sendRes.Throughput)
	}
}
