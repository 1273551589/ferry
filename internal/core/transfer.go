package core

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/fs"
	"github.com/sleep/ferry/internal/proto"
	"github.com/zeebo/blake3"
)

// DefaultChunkSize matches docs/03's performance budget: the smallest unit of
// resumable progress that still amortises a frame header.
const DefaultChunkSize = 1 << 20

// Config tunes one transfer. Zero values are replaced by defaults, so the
// caller only sets what it cares about.
type Config struct {
	ChunkSize uint32
	// Window is the flow-control ceiling: bytes that may be in flight before the
	// sender must wait for an ACK. It bounds sender memory.
	Window int64
	// AckEvery sends an ACK after this many chunks even if the window is not
	// full, so a slow trickle still makes durable progress. The receiver also
	// ACKs on every half window of bytes, which is what keeps a sender whose
	// window is full from stalling.
	AckEvery int
	// OnProgress is called after each chunk lands. It must not block.
	OnProgress func(done, total int64)
	// Cancel, when closed, aborts the transfer on the local side: the sender
	// stops producing and tells the peer, the receiver discards the part file.
	// A nil channel never fires.
	Cancel <-chan struct{}
}

func (c Config) chunkSize() uint32 {
	if c.ChunkSize == 0 {
		return DefaultChunkSize
	}
	return c.ChunkSize
}

func (c Config) window() int64 {
	if c.Window <= 0 {
		// The window has to cover one bandwidth-delay product, or the sender
		// stalls every round trip waiting for an ACK. On a 1 Gbps LAN with 18ms
		// RTT that is about 2.2 MB; the old 2-chunk default (2 MiB) sat right on
		// that edge and measured 10 MiB/s against a 113 MiB/s loopback baseline.
		//
		// 16 chunks keeps the memory bounded (16 MiB per transfer) while leaving
		// room for a WAN path with a much larger BDP.
		const defaultWindowChunks = 16
		return int64(defaultWindowChunks) * int64(c.chunkSize())
	}
	return c.Window
}

func (c Config) ackEvery() int {
	if c.AckEvery <= 0 {
		// ACK every other chunk. The receiver also flushes on half a window of
		// bytes, so this only decides how coarse a healthy stream is; with a 16
		// chunk window, waiting for 8 chunks means the sender stalls first.
		return 2
	}
	return c.AckEvery
}

// Manifest describes one file to send.
type Manifest struct {
	// Path is the local file to read.
	Path string
	// RelPath is the receiver-side relative path. It is untrusted input at the
	// far end and is validated there by fs.SafeJoin.
	RelPath string
}

// Result summarises a completed transfer.
type Result struct {
	Files      int
	Bytes      int64
	Duration   time.Duration
	Throughput float64 // bytes per second
}

func hashFile(path string, chunkSize uint32) ([32]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [32]byte{}, errs.ErrNotFound.Wrap(err)
	}
	defer f.Close()
	h := blake3.New()
	buf := make([]byte, chunkSize)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return [32]byte{}, errs.ErrDiskIO.Wrap(err)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

func newSessionID() (proto.SessionID, error) {
	var id proto.SessionID
	if _, err := rand.Read(id[:]); err != nil {
		return id, errs.ErrInternal.Wrap(err)
	}
	return id, nil
}

// Send pushes one file over conn and waits for DONE. It is synchronous: the
// caller gets a Result or an error, never a half-finished transfer that looks
// successful.
func Send(conn Conn, m Manifest, cfg Config) (Result, error) {
	if conn == nil {
		return Result{}, errs.ErrInternal.Wrap(errors.New("nil conn"))
	}
	if m.Path == "" {
		return Result{}, errs.ErrNotFound.Wrap(errors.New("empty path"))
	}
	info, err := os.Stat(m.Path)
	if err != nil {
		return Result{}, errs.ErrNotFound.Wrap(err)
	}
	if info.IsDir() {
		return Result{}, errs.ErrIsDir
	}
	chunkSize := cfg.chunkSize()
	start := time.Now()

	sum, err := hashFile(m.Path, chunkSize)
	if err != nil {
		return Result{}, err
	}
	sid, err := newSessionID()
	if err != nil {
		return Result{}, err
	}
	rel := m.RelPath
	if rel == "" {
		rel = filepath.Base(m.Path)
	}
	// Check the destination name locally so the user gets a clear error instead
	// of a remote refusal. This checks the rel path itself and does not touch the
	// filesystem, so it works regardless of where the receiver writes.
	if err := checkRelPath(rel); err != nil {
		return Result{}, errs.ErrPathEscape.WithHint(fmt.Sprintf(
			"destination name %q is not a safe relative path", rel))
	}
	offer := proto.Offer{
		SessionID:  sid,
		TotalFiles: 1,
		TotalBytes: uint64(info.Size()),
		ChunkSize:  chunkSize,
		Items: []proto.FileItem{{
			FileID:   1,
			RelPath:  rel,
			Size:     uint64(info.Size()),
			Mode:     uint32(info.Mode().Perm()),
			MtimeMS:  info.ModTime().UnixMilli(),
			FileHash: sum,
		}},
	}
	parts, err := proto.SplitOffer(offer)
	if err != nil {
		return Result{}, err
	}
	for _, p := range parts {
		if err := conn.Send(p); err != nil {
			return Result{}, err
		}
	}
	f, err := conn.Recv()
	if err != nil {
		return Result{}, err
	}
	switch p := f.Payload.(type) {
	case proto.Accept:
		if p.SessionID != sid {
			return Result{}, errs.ErrFrame.Wrap(errors.New("accept for another session"))
		}
	case proto.Reject:
		return Result{}, errs.ErrUnauthorized.WithHint(rejectReason(p.Reason))
	default:
		return Result{}, errs.ErrFrame.Wrap(fmt.Errorf("expected ACCEPT, got %T", f.Payload))
	}

	total := info.Size()
	// A receiver that already has part of the file announces it before any chunk
	// arrives, so the sender can start at the right offset instead of re-sending
	// bytes that are already on disk.
	startAt, err := readResumeState(conn, sid, chunkSize, total)
	if err != nil {
		return Result{}, err
	}
	// One channel carries whatever the ACK reader sees that is not an ACK, so the
	// connection always has exactly one consumer.
	deferred := make(chan proto.Frame, 4)

	errCh := make(chan error, 1)
	if err := sendChunks(conn, sid, m.Path, chunkSize, total, startAt, deferred, errCh, cfg); err != nil {
		return Result{}, err
	}
	if err := conn.Send(proto.Frame{Type: proto.FileEndType, Payload: proto.FileEnd{
		SessionID: sid, FileID: 1, FileHash: sum, OK: true,
	}}); err != nil {
		return Result{}, err
	}
	// The receiver verifies the whole-file hash before it says DONE. Anything
	// less would let a corrupt transfer report success. Trailing ACKs may still
	// be in flight, so keep reading until the terminal frame arrives.
	var done proto.Done
	gotDone := false
	for !gotDone {
		var f proto.Frame
		select {
		case f = <-deferred:
		case err := <-errCh:
			return Result{}, err
		}
		switch p := f.Payload.(type) {
		case proto.Done:
			done, gotDone = p, true
		case proto.Ack:
			continue
		case proto.Error:
			return Result{}, errs.New(p.Code, p.Msg).WithHint("receiver reported a failure")
		default:
			return Result{}, errs.ErrFrame.Wrap(fmt.Errorf("expected DONE, got %T", f.Payload))
		}
	}
	if done.SessionID != sid || done.BytesVerified != uint64(total) {
		return Result{}, errs.ErrFileHash.Wrap(fmt.Errorf("done reports %d/%d bytes", done.BytesVerified, total))
	}
	elapsed := time.Since(start)
	r := Result{Files: 1, Bytes: total, Duration: elapsed}
	if s := elapsed.Seconds(); s > 0 {
		r.Throughput = float64(total) / s
	}
	return r, nil
}

func rejectReason(r uint8) string {
	switch r {
	case 1:
		return "receiver rejected the offer"
	case 2:
		return "receiver is not paired"
	case 3:
		return "receiver has no space"
	}
	return "receiver rejected the transfer"
}

// sendChunks pushes CHUNK frames while honouring the in-flight window. One
// goroutine produces frames and one consumes them over a bounded channel, so
// the producer blocks on backpressure instead of growing a buffer, and the
// connection sees exactly one sender and one receiver at all times.
func sendChunks(conn Conn, sid proto.SessionID, path string, chunkSize uint32, total, startAt int64, deferred chan<- proto.Frame, readerErr chan error, cfg Config) error {
	f, err := os.Open(path)
	if err != nil {
		return errs.ErrNotFound.Wrap(err)
	}
	defer f.Close()
	return sendChunksFor(conn, sid, f, 1, total, chunkSize, startAt, deferred, readerErr, cfg)
}

// sendChunksFor is the shared pump: it reads from r and emits CHUNK frames for
// fileID while honouring the in-flight window. Single-file and tree transfers
// both go through here so flow control has exactly one implementation.
func sendChunksFor(conn Conn, sid proto.SessionID, f io.ReadSeeker, fileID uint32, total int64, chunkSize uint32, startAt int64, deferred chan<- proto.Frame, readerErr chan error, cfg Config) error {

	window := cfg.window()
	// Leave room for one more than the window so the producer can always hand off
	// the chunk that fills the window before it starts waiting for an ACK.
	depth := int(window/int64(chunkSize)) + 1
	if depth < 2 {
		depth = 2
	}
	outbound := make(chan proto.Frame, depth)

	var acked int64
	var mu sync.Mutex
	ackSignal := make(chan struct{}, 1)
	readDone := make(chan struct{})
	writerErr := make(chan error, 1)

	// Reader: the only goroutine that calls Recv.
	go func() {
		defer close(readDone)
		for {
			frame, err := conn.Recv()
			if err != nil {
				readerErr <- err
				return
			}
			switch p := frame.Payload.(type) {
			case proto.Ack:
				if p.SessionID != sid {
					readerErr <- errs.ErrFrame.Wrap(errors.New("ack for another session"))
					return
				}
				if p.FileID != fileID {
					// An ACK for a different file: hand it on and keep reading, so a
					// tree transfer's per-file pumps do not steal each other's frames.
					if deferred != nil {
						deferred <- frame
					}
					continue
				}
				mu.Lock()
				// AckedBytes is cumulative for the file: replace, never add.
				if int64(p.AckedBytes) > acked {
					acked = int64(p.AckedBytes)
				}
				mu.Unlock()
				select {
				case ackSignal <- struct{}{}:
				default:
				}
			case proto.Cancel:
				// A cancel can arrive at any moment. Hand it to the scheduler so
				// the producer stops instead of filling a queue nobody drains.
				select {
				case deferred <- frame:
				default:
				}
				readerErr <- errs.ErrTimeout.WithHint(fmt.Sprintf("peer cancelled: reason %d", p.Reason))
				return
			default:
				// Anything that is not an ACK belongs to a later phase (DONE or an
				// ERROR). Hand it over instead of competing for the connection.
				if deferred != nil {
					deferred <- frame
				}
				return
			}
		}
	}()

	// Writer: the only goroutine that calls Send. It exits when outbound closes.
	go func() {
		for frame := range outbound {
			if err := conn.Send(frame); err != nil {
				writerErr <- err
				return
			}
		}
		writerErr <- nil
	}()

	produce := func() error {
		if startAt > 0 {
			if _, err := f.Seek(startAt, io.SeekStart); err != nil {
				return errs.ErrDiskIO.Wrap(err)
			}
			if cfg.OnProgress != nil {
				// The bytes already on disk count as progress from the user's
				// point of view; reporting zero would look like a stall.
				cfg.OnProgress(startAt, total)
			}
		}
		buf := make([]byte, chunkSize)
		// Chunk indices continue from where the previous attempt stopped, so the
		// receiver's bitmap stays consistent across restarts.
		index := uint32(startAt / int64(chunkSize))
		sent := startAt
		for {
			n, rerr := io.ReadFull(f, buf)
			if rerr == io.EOF {
				return nil
			}
			if rerr != nil && rerr != io.ErrUnexpectedEOF {
				return errs.ErrDiskIO.Wrap(rerr)
			}
			data := buf[:n]
			// Copy out of the read buffer: frames may sit in a queue while the
			// next chunk overwrites buf, so sharing it would corrupt payloads in
			// flight. A real transport marshals immediately, but that is the
			// transport's guarantee to make, not something the scheduler bets on.
			payload := make([]byte, n)
			copy(payload, data)
			frame := proto.Frame{Type: proto.ChunkType, Payload: proto.Chunk{
				SessionID:  sid,
				FileID:     fileID,
				ChunkIndex: index,
				Offset:     uint64(sent),
				DataHash:   blake3.Sum256(payload),
				Data:       payload,
			}}
			// A full outbound queue means the peer has not consumed enough frames;
			// wait for either room or an ACK instead of deadlocking on the send.
			for queued := false; !queued; {
				select {
				case outbound <- frame:
					queued = true
				case err := <-readerErr:
					return err
				case <-ackSignal:
					// An ACK frees window space, which is what the consumer needs.
				case <-cfg.Cancel:
					return errs.ErrTimeout.WithHint("transfer cancelled locally")
				}
			}
			sent += int64(n)
			index++
			if cfg.OnProgress != nil {
				cfg.OnProgress(sent, total)
			}
			if rerr == io.ErrUnexpectedEOF {
				return nil
			}
			for {
				mu.Lock()
				outstanding := sent - acked
				mu.Unlock()
				if outstanding <= window {
					break
				}
				select {
				case <-ackSignal:
				case err := <-readerErr:
					return err
				}
			}
		}
	}

	produceErr := produce()
	close(outbound)
	sendErr := <-writerErr
	if produceErr != nil {
		return produceErr
	}
	if sendErr != nil {
		return sendErr
	}
	// The reader stays alive: it is the only consumer of the connection and will
	// deliver the terminal frame to the deferred channel when it arrives.
	_ = readDone
	return nil
}

// Receive accepts one offered file, lands it atomically and verifies the hash.
// dstDir is the receive root; every RelPath is validated against it.
func Receive(conn Conn, dstDir string, cfg Config) (Result, error) {
	if conn == nil {
		return Result{}, errs.ErrInternal.Wrap(errors.New("nil conn"))
	}
	if dstDir == "" {
		return Result{}, errs.ErrNotFound.Wrap(errors.New("empty destination"))
	}
	start := time.Now()

	// OFFER may arrive in shards; join until a full manifest is assembled.
	var parts []proto.Frame
	var offer proto.Offer
	for {
		f, err := conn.Recv()
		if err != nil {
			return Result{}, err
		}
		if f.Type != proto.OfferType {
			return Result{}, errs.ErrFrame.Wrap(fmt.Errorf("expected OFFER, got %T", f.Payload))
		}
		parts = append(parts, f)
		offer, err = proto.JoinOffers(parts)
		if err == nil {
			break
		}
		if len(parts) > 4096 {
			return Result{}, errs.ErrFrame.Wrap(errors.New("offer never completed"))
		}
	}
	if offer.TotalFiles != 1 || len(offer.Items) != 1 {
		return Result{}, errs.ErrFrame.Wrap(fmt.Errorf("this transfer path handles one file, offer had %d", offer.TotalFiles))
	}
	item := offer.Items[0]
	// SafeJoin is the security boundary: it rejects traversal, reserved names,
	// links and over-long components before any byte touches disk.
	target, err := fs.SafeJoin(dstDir, item.RelPath)
	if err != nil {
		_ = conn.Send(proto.Frame{Type: proto.RejectType, Payload: proto.Reject{SessionID: offer.SessionID, Reason: 4}})
		return Result{}, err
	}
	if err := fs.CheckSpace(dstDir, item.Size); err != nil {
		_ = conn.Send(proto.Frame{Type: proto.RejectType, Payload: proto.Reject{SessionID: offer.SessionID, Reason: 3}})
		return Result{}, err
	}
	// Parent directories must exist; AtomicWriter deliberately does not create
	// them, so a missing path is reported instead of guessed at.
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return Result{}, errs.ErrPerm.Wrap(err)
	}
	// The offered chunk size governs the resume arithmetic; a zero offer means
	// the sender used the default.
	chunkSize := cfg.chunkSize()
	if offer.ChunkSize != 0 {
		chunkSize = offer.ChunkSize
	}
	// Decide whether this is a resume BEFORE creating a writer: NewAtomicWriter
	// uses O_EXCL and would fail on the part file an interrupted transfer left
	// behind, which is exactly the case resume exists for.
	resume := discoverResume(dstDir, item, chunkSize)
	var w *fs.AtomicWriter
	if resume.Resumable() {
		w, err = fs.OpenAtomicWriter(dstDir, item.RelPath)
	} else {
		if fs.PartExists(dstDir, item.RelPath) {
			// A part exists but cannot be resumed (wrong length, unreadable). It
			// has to go, or the exclusive create below fails and the peer waits
			// forever for a reply it will never get.
			if fw, ferr := fs.OpenAtomicWriter(dstDir, item.RelPath); ferr == nil {
				_ = fw.Close()
			}
		}
		w, err = fs.NewAtomicWriter(dstDir, item.RelPath)
	}
	if err != nil {
		// Tell the sender before giving up: a silent return leaves it blocked
		// waiting for RESUME_STATE.
		_ = conn.Send(proto.Frame{Type: proto.ErrorType, Payload: proto.Error{
			Code: errs.CodeOf(err), Msg: "cannot open destination", Retryable: false,
		}})
		return Result{}, err
	}
	done := false
	// keepPart decides whether a failed transfer leaves its bytes behind. A user
	// cancel means "stop, I do not want this"; anything else means "try again
	// later", and resuming is the whole point of keeping the part.
	//
	// It defaults to true and is cleared on an explicit cancel, so every failure
	// path — including ones that return before the loop — keeps the data. The
	// opposite default silently threw away usable bytes on any early error.
	keepPart := true
	defer func() {
		if done {
			return
		}
		if keepPart {
			w.Detach()
			return
		}
		_ = w.Close()
	}()

	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return Result{}, errs.ErrInternal.Wrap(err)
	}
	// Running state is declared before the resume decision because a resumed
	// transfer starts with bytes already on disk.
	whole := blake3.New()
	words := make([]uint64, 1)
	sinceAck := 0
	ackedBytes := int64(0)
	var received int64
	highest := int64(0)
	// A resumed file already has bytes in it: the writer starts at the end, the
	// bitmap starts with the chunks that are present, and the running whole-file
	// hash covers what is already on disk.
	if resume.Resumable() {
		if _, err := w.Seek(resume.Bytes, io.SeekStart); err != nil {
			return Result{}, errs.ErrDiskIO.Wrap(err)
		}
		received = resume.Bytes
		highest = resume.Bytes
		n := int((resume.Bytes + int64(chunkSize) - 1) / int64(chunkSize))
		if n > 0 {
			words = make([]uint64, (n+63)/64)
			for i := 0; i < n; i++ {
				words[i/64] |= 1 << (uint(i) % 64)
			}
		}
		if err := hashExisting(w, resume.Bytes, chunkSize, whole); err != nil {
			return Result{}, err
		}
		if _, err := w.Seek(resume.Bytes, io.SeekStart); err != nil {
			return Result{}, errs.ErrDiskIO.Wrap(err)
		}
	}

	if err := conn.Send(proto.Frame{Type: proto.AcceptType, Payload: proto.Accept{
		SessionID:   offer.SessionID,
		ResumeToken: token,
		AcceptedIDs: []uint32{item.FileID},
	}}); err != nil {
		return Result{}, err
	}
	// Tell the sender exactly which chunks are already present. An empty bitmap
	// means "start from zero", which is also what a fresh transfer sends.
	if err := conn.Send(resumeStateFrame(offer.SessionID, item.FileID, resume.Bytes, chunkSize)); err != nil {
		return Result{}, err
	}

	// The offer names the chunk size the sender used; it only affects the size
	// hint for resume, since chunks carry their own length.
	// Trigger an ACK after half a window of new bytes so the sender's window
	// never fills completely while it waits for us.
	ackBytes := cfg.window() / 2
	if ackBytes < int64(cfg.chunkSize()) {
		ackBytes = int64(cfg.chunkSize())
	}
	flush := func() error {
		if sinceAck == 0 {
			return nil
		}
		sinceAck = 0
		ackedBytes = highest
		return conn.Send(proto.Frame{Type: proto.AckType, Payload: proto.Ack{
			SessionID:  offer.SessionID,
			FileID:     item.FileID,
			Bitmap:     proto.Bitmap{Base: 0, Words: append([]uint64(nil), words...)},
			AckedBytes: uint64(highest),
		}})
	}
	for {
		select {
		case <-cfg.Cancel:
			keepPart = false
			_ = conn.Send(proto.Frame{Type: proto.CancelType, Payload: proto.Cancel{
				SessionID: offer.SessionID, Reason: 1,
			}})
			return Result{}, errs.ErrTimeout.WithHint("transfer cancelled locally")
		default:
		}
		f, err := conn.Recv()
		if err != nil {
			if cfg.Cancel != nil {
				select {
				case <-cfg.Cancel:
					// A local cancel discards; it is not something to resume.
					return Result{}, err
				default:
				}
			}
			// The link failed mid-transfer. Whatever landed is worth resuming, so
			// keep the part rather than throwing away usable data.
			keepPart = true
			return Result{}, err
		}
		switch p := f.Payload.(type) {
		case proto.Chunk:
			if p.SessionID != offer.SessionID || p.FileID != item.FileID {
				return Result{}, errs.ErrFrame.Wrap(errors.New("chunk for another session"))
			}
			// Verify the chunk before writing: a corrupt chunk must never reach
			// the part file, or the whole-file hash would be computed over bad
			// data.
			if got := blake3.Sum256(p.Data); got != p.DataHash {
				_ = conn.Send(proto.Frame{Type: proto.ErrorType, Payload: proto.Error{
					Code: errs.CodeChunkCorrupt, Msg: "chunk hash mismatch", Retryable: true,
				}})
				return Result{}, errs.ErrChunkCorrupt
			}
			if p.Offset != uint64(received) {
				return Result{}, errs.ErrFrame.Wrap(fmt.Errorf("chunk offset %d, expected %d", p.Offset, received))
			}
			if _, err := w.Write(p.Data); err != nil {
				return Result{}, err
			}
			// Keep a running hash over exactly the bytes accepted into the file,
			// so FILE_END verifies what landed rather than what was intended.
			_, _ = whole.Write(p.Data)
			received += int64(len(p.Data))
			if received > highest {
				highest = received
			}
			idx := int(p.ChunkIndex / 64)
			for idx >= len(words) {
				words = append(words, 0)
			}
			words[idx] |= 1 << (p.ChunkIndex % 64)
			sinceAck++
			if cfg.OnProgress != nil {
				cfg.OnProgress(received, int64(item.Size))
			}
			if sinceAck >= cfg.ackEvery() || received-ackedBytes >= ackBytes {
				if err := flush(); err != nil {
					return Result{}, err
				}
			}
		case proto.Cancel:
			// A cancel from the peer is still a "stop", not a "retry": discard.
			keepPart = false
			// The peer will not send anything else, and waiting for an
			// acknowledgement of our own error frame would deadlock: return now
			// and let Close tear the connection down.
			_ = conn.Send(proto.Frame{Type: proto.ErrorType, Payload: proto.Error{
				Code: errs.CodeTimeout, Msg: "cancelled by sender",
			}})
			return Result{}, errs.ErrTimeout.WithHint(fmt.Sprintf("sender cancelled: reason %d", p.Reason))
		case proto.FileEnd:
			if p.SessionID != offer.SessionID {
				return Result{}, errs.ErrFrame.Wrap(errors.New("file end for another session"))
			}
			if received != int64(item.Size) {
				return Result{}, errs.ErrFileHash.Wrap(fmt.Errorf("received %d of %d bytes", received, item.Size))
			}
			if err := flush(); err != nil {
				return Result{}, err
			}
			// Every chunk was hash-checked before it was written, so the running
			// hash over the accepted chunk bytes is the hash of the part file.
			var got [32]byte
			copy(got[:], whole.Sum(nil))
			if got != item.FileHash {
				// The bytes are wrong, so the part must go: keeping it would make
				// the next attempt resume onto known-bad data.
				keepPart = false
				_ = conn.Send(proto.Frame{Type: proto.ErrorType, Payload: proto.Error{
					Code: errs.CodeFileHash, Msg: "file hash mismatch", Retryable: false,
				}})
				return Result{}, errs.ErrFileHash
			}
			if err := w.Commit(); err != nil {
				return Result{}, err
			}
			done = true
			if err := conn.Send(proto.Frame{Type: proto.DoneType, Payload: proto.Done{
				SessionID:     offer.SessionID,
				FilesDone:     1,
				BytesVerified: uint64(received),
			}}); err != nil {
				return Result{}, err
			}
			// DONE has been handed to the transport. Give the peer a moment to
			// read it before the caller closes the connection, or a fast close
			// races the last frame and the sender reports a broken pipe after a
			// transfer that actually succeeded.
			time.Sleep(doneGrace)
			elapsed := time.Since(start)
			r := Result{Files: 1, Bytes: received, Duration: elapsed}
			if s := elapsed.Seconds(); s > 0 {
				r.Throughput = float64(received) / s
			}
			return r, nil
		default:
			return Result{}, errs.ErrFrame.Wrap(fmt.Errorf("unexpected %T while receiving", f.Payload))
		}
	}
}

// RunPair drives Send and Receive against a connected pair. It exists so tests
// and the CLI share exactly one scheduling path.
func RunPair(sender, receiver Conn, m Manifest, dstDir string, cfg Config) (sendRes, recvRes Result, sendErr, recvErr error) {
	return RunPairConfig(sender, receiver, m, dstDir, cfg, cfg)
}

// RunPairConfig is RunPair with independent per-side configuration, which a
// cancellation test needs: the receiver decides when to abort.
func RunPairConfig(sender, receiver Conn, m Manifest, dstDir string, sendCfg, recvCfg Config) (sendRes, recvRes Result, sendErr, recvErr error) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		recvRes, recvErr = Receive(receiver, dstDir, recvCfg)
	}()
	sendRes, sendErr = Send(sender, m, sendCfg)
	wg.Wait()
	return
}

// checkRelPath applies the same segment rules fs.SafeJoin enforces, without a
// base directory. It exists so a sender can refuse a name it knows will be
// rejected, and say why, instead of learning it from a closed connection.
func checkRelPath(rel string) error {
	if rel == "" || len(rel) > 65535 {
		return errs.ErrPathEscape
	}
	norm := strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(path.Clean(norm), "/") {
		return errs.ErrPathEscape
	}
	for _, part := range strings.Split(norm, "/") {
		if part == "" || part == "." || part == ".." {
			return errs.ErrPathEscape
		}
		if len(part) > 255 {
			return errs.ErrPathEscape
		}
		if strings.ContainsAny(part, ":\x00") {
			return errs.ErrPathEscape
		}
		for _, r := range part {
			if r < 0x20 || r == 0x7f {
				return errs.ErrPathEscape
			}
		}
	}
	return nil
}

// doneGrace is how long a receiver waits after sending DONE before its caller
// may close the connection. It is a fixed small delay, not a timeout: the frame
// is already written, this only keeps the socket alive while the peer reads it.
const doneGrace = 20 * time.Millisecond
