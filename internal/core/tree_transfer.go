package core

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/fs"
	"github.com/sleep/ferry/internal/proto"
	"github.com/zeebo/blake3"
)

// TreeConfig extends Config with the options a directory transfer needs.
type TreeConfig struct {
	Config
	// Root is the local directory (or file) to send.
	Root string
	// Conflict is the receiver-side collision policy.
	Conflict Conflict
	// FollowSymlinks walks through links.
	FollowSymlinks bool
	// OnSkip reports entries left out of the manifest.
	OnSkip func(path, reason string)
	// OnFile is called as each file starts and finishes.
	OnFile func(rel string, size int64, done bool)
}

// TreeResult summarises a directory transfer.
type TreeResult struct {
	Files    int
	Dirs     int
	Bytes    int64
	Skipped  int
	Duration time.Duration
}

// SendTree transfers every item in a manifest, one file at a time.
//
// One file at a time is deliberate: parallel files would multiply the sender's
// memory by the number of concurrent streams, and the win is small on a LAN
// where the receiver's disk is the bottleneck. Multi-stream is a later
// optimisation, not a correctness requirement.
func SendTree(conn Conn, cfg TreeConfig) (TreeResult, error) {
	start := time.Now()
	items, total, err := BuildManifest(cfg.Root, TreeOptions{
		FollowSymlinks: cfg.FollowSymlinks,
		OnSkip:         cfg.OnSkip,
	})
	if err != nil {
		return TreeResult{}, err
	}
	sid, err := newSessionID()
	if err != nil {
		return TreeResult{}, err
	}
	offer := proto.Offer{
		SessionID:  sid,
		TotalFiles: uint32(len(items)),
		TotalBytes: uint64(total),
		ChunkSize:  cfg.chunkSize(),
		Items:      items,
	}
	parts, err := proto.SplitOffer(offer)
	if err != nil {
		return TreeResult{}, err
	}
	for _, p := range parts {
		if err := conn.Send(p); err != nil {
			return TreeResult{}, err
		}
	}
	f, err := conn.Recv()
	if err != nil {
		return TreeResult{}, err
	}
	accepted := map[uint32]bool{}
	switch p := f.Payload.(type) {
	case proto.Accept:
		for _, id := range p.AcceptedIDs {
			accepted[id] = true
		}
	case proto.Reject:
		return TreeResult{}, errs.ErrUnauthorized.WithHint(rejectReason(p.Reason))
	case proto.Error:
		// A conflict rejection arrives as ERROR with the offending path, which is
		// the only way the sender can tell the user what to rename.
		return TreeResult{}, errs.New(p.Code, p.Msg).WithHint("receiver refused the transfer")
	default:
		return TreeResult{}, errs.ErrFrame.Wrap(fmt.Errorf("expected ACCEPT, got %T", f.Payload))
	}
	// The receiver always follows ACCEPT with RESUME_STATE, even for a tree where
	// nothing resumes. Consuming it here keeps the frame stream aligned; skipping
	// it would make the first file's ACK look like a resume reply.
	if _, err := readResumeState(conn, sid, cfg.chunkSize(), total); err != nil {
		return TreeResult{}, err
	}
	// A receiver may decline individual files (already present under the skip
	// policy). Everything it did accept still has to be sent.
	res := TreeResult{}
	for _, item := range items {
		if item.Mode&uint32(os.ModeDir) != 0 {
			// Directories carry no frames: the receiver creates them from the
			// manifest. Sending FILE_BEGIN for one would make it wait for a DONE
			// that the receiver never sends, because there is no file to finish.
			if accepted[item.FileID] {
				res.Dirs++
			}
			continue
		}
		if !accepted[item.FileID] {
			res.Skipped++
			continue
		}
		if cfg.OnFile != nil {
			cfg.OnFile(item.RelPath, int64(item.Size), false)
		}
		n, err := sendOne(conn, sid, cfg.Root, item, cfg.Config)
		if err != nil {
			return res, err
		}
		res.Bytes += n
		res.Files++
		if cfg.OnFile != nil {
			cfg.OnFile(item.RelPath, int64(item.Size), true)
		}
	}
	// Every accepted file was acknowledged with its own DONE, so the count is
	// already known: the receiver answered file by file, not once at the end.
	res.Duration = time.Since(start)
	return res, nil
}

// sendOne sends a single manifest item and waits for its FILE_END ack.
//
// Unlike the single-file path this pump does not run a concurrent ACK reader.
// A tree transfer owns one connection for many files, and a background reader
// per file would race the next file's frames. One goroutine per file keeps the
// frame stream strictly ordered: send chunks, send FILE_END, read until DONE.
func sendOne(conn Conn, sid proto.SessionID, root string, item proto.FileItem, cfg Config) (int64, error) {
	// Manifest paths are relative to root's base name, so the source is root's
	// parent joined with the rel path.
	src := filepath.Join(filepath.Dir(filepath.Clean(root)), filepath.FromSlash(item.RelPath))

	f, err := os.Open(src)
	if err != nil {
		return 0, errs.ErrNotFound.Wrap(err)
	}
	defer f.Close()

	if err := conn.Send(proto.Frame{Type: proto.FileBeginType, Payload: proto.FileBegin{
		SessionID: sid, FileID: item.FileID, ChunkSize: cfg.chunkSize(),
	}}); err != nil {
		return 0, err
	}

	chunkSize := cfg.chunkSize()
	window := cfg.window()
	buf := make([]byte, chunkSize)
	var sent, acked int64
	var index uint32
	for {
		n, rerr := io.ReadFull(f, buf)
		if rerr == io.EOF {
			break
		}
		if rerr != nil && rerr != io.ErrUnexpectedEOF {
			return 0, errs.ErrDiskIO.Wrap(rerr)
		}
		payload := append([]byte(nil), buf[:n]...)
		if err := conn.Send(proto.Frame{Type: proto.ChunkType, Payload: proto.Chunk{
			SessionID:  sid,
			FileID:     item.FileID,
			ChunkIndex: index,
			Offset:     uint64(sent),
			DataHash:   blake3.Sum256(payload),
			Data:       payload,
		}}); err != nil {
			return 0, err
		}
		sent += int64(n)
		index++
		if rerr == io.ErrUnexpectedEOF {
			break
		}
		// Wait only when the window is actually full. A small file never fills it,
		// and the receiver only ACKs at FILE_END for those, so any unconditional
		// read here would deadlock on a perfectly healthy transfer.
		for window > 0 && sent-acked > window {
			// The receiver may already have finished (a small file whose ACKs were
			// batched away). A DONE means there is nothing left to wait for, so the
			// window check must not keep blocking on an ACK that will never come.
			fr, err := conn.Recv()
			if err != nil {
				return 0, err
			}
			switch p := fr.Payload.(type) {
			case proto.Ack:
				if p.SessionID != sid || p.FileID != item.FileID {
					return 0, errs.ErrFrame.Wrap(errors.New("ack for another file"))
				}
				if int64(p.AckedBytes) > acked {
					acked = int64(p.AckedBytes)
				}
			case proto.Done:
				return sent, verifyDone(p, item)
			case proto.Cancel:
				return 0, errs.ErrTimeout.WithHint(fmt.Sprintf("peer cancelled: reason %d", p.Reason))
			case proto.Error:
				return 0, errs.New(p.Code, p.Msg).WithHint(item.RelPath)
			default:
				return 0, errs.ErrFrame.Wrap(fmt.Errorf("unexpected %T while sending %s", fr.Payload, item.RelPath))
			}
		}
	}
	if err := conn.Send(proto.Frame{Type: proto.FileEndType, Payload: proto.FileEnd{
		SessionID: sid, FileID: item.FileID, FileHash: item.FileHash, OK: true,
	}}); err != nil {
		return 0, err
	}
	for {
		fr, err := conn.Recv()
		if err != nil {
			return 0, err
		}
		switch p := fr.Payload.(type) {
		case proto.Done:
			return sent, verifyDone(p, item)
		case proto.Ack:
			// A trailing ACK may still be in flight; the DONE is the answer we want.
			continue
		case proto.Error:
			return 0, errs.New(p.Code, p.Msg).WithHint(item.RelPath)
		default:
			return 0, errs.ErrFrame.Wrap(fmt.Errorf("expected DONE for %s, got %T", item.RelPath, fr.Payload))
		}
	}
}

// verifyDone checks that the receiver stored exactly the bytes we sent.
func verifyDone(p proto.Done, item proto.FileItem) error {
	if p.BytesVerified != item.Size {
		return errs.ErrFileHash.WithHint(fmt.Sprintf("%s: receiver stored %d of %d bytes",
			item.RelPath, p.BytesVerified, item.Size))
	}
	return nil
}

// readAck blocks until an ACK for this file arrives.
func readAck(conn Conn, sid proto.SessionID, fileID uint32) (proto.Ack, error) {
	for {
		fr, err := conn.Recv()
		if err != nil {
			return proto.Ack{}, err
		}
		switch p := fr.Payload.(type) {
		case proto.Ack:
			if p.SessionID != sid || p.FileID != fileID {
				return proto.Ack{}, errs.ErrFrame.Wrap(errors.New("ack for another file"))
			}
			return p, nil
		case proto.Cancel:
			return proto.Ack{}, errs.ErrTimeout.WithHint(fmt.Sprintf("peer cancelled: reason %d", p.Reason))
		case proto.Error:
			return proto.Ack{}, errs.New(p.Code, p.Msg)
		default:
			return proto.Ack{}, errs.ErrFrame.Wrap(fmt.Errorf("unexpected %T while waiting for an ACK", fr.Payload))
		}
	}
}

// ReceiveTree accepts a directory manifest and writes every item.
func ReceiveTree(conn Conn, dstDir string, cfg TreeConfig) (TreeResult, error) {
	start := time.Now()
	conflict := cfg.Conflict
	if conflict == "" {
		conflict = ConflictRename
	}
	var parts []proto.Frame
	var offer proto.Offer
	for {
		f, err := conn.Recv()
		if err != nil {
			return TreeResult{}, err
		}
		if f.Type != proto.OfferType {
			return TreeResult{}, errs.ErrFrame.Wrap(fmt.Errorf("expected OFFER, got %T", f.Payload))
		}
		parts = append(parts, f)
		offer, err = proto.JoinOffers(parts)
		if err == nil {
			break
		}
		if len(parts) > 8192 {
			return TreeResult{}, errs.ErrFrame.Wrap(errors.New("offer never completed"))
		}
	}
	chunkSize := cfg.chunkSize()
	if offer.ChunkSize != 0 {
		chunkSize = offer.ChunkSize
	}
	// Decide every path before accepting anything, so a manifest with one hostile
	// entry is refused as a whole instead of leaving a half-delivered tree.
	type plan struct {
		item proto.FileItem
		rel  string
		keep bool
	}
	plans := make([]plan, 0, len(offer.Items))
	accepted := make([]uint32, 0, len(offer.Items))
	for _, item := range offer.Items {
		if _, err := fs.SafeJoin(dstDir, item.RelPath); err != nil {
			_ = conn.Send(proto.Frame{Type: proto.RejectType, Payload: proto.Reject{SessionID: offer.SessionID, Reason: 4}})
			return TreeResult{}, err
		}
		rel, keep, err := ResolveConflict(dstDir, item, conflict)
		if err != nil {
			// Tell the sender which path collided. A bare Reject leaves it with a
			// closed connection and no idea what to rename.
			_ = conn.Send(proto.Frame{Type: proto.ErrorType, Payload: proto.Error{
				Code: errs.CodePerm,
				Msg:  "conflict: " + item.RelPath + " already exists",
			}})
			return TreeResult{}, err
		}
		plans = append(plans, plan{item: item, rel: rel, keep: keep})
		if keep {
			accepted = append(accepted, item.FileID)
		}
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return TreeResult{}, errs.ErrInternal.Wrap(err)
	}
	if err := conn.Send(proto.Frame{Type: proto.AcceptType, Payload: proto.Accept{
		SessionID:   offer.SessionID,
		ResumeToken: token,
		AcceptedIDs: accepted,
	}}); err != nil {
		return TreeResult{}, err
	}
	// A tree transfer never resumes per-file: the manifest is the unit, and each
	// file is small enough that the round trip saved would not pay for the state.
	if err := conn.Send(resumeStateFrame(offer.SessionID, 0, 0, chunkSize)); err != nil {
		return TreeResult{}, err
	}

	res := TreeResult{}
	var received int64
	for _, p := range plans {
		if !p.keep {
			res.Skipped++
			continue
		}
		item := p.item
		if item.Mode&uint32(os.ModeDir) != 0 {
			// Directory items carry no bytes; the walk emits them in order, so the
			// parent already exists by the time a child arrives.
			if err := os.MkdirAll(filepath.Join(dstDir, p.rel), 0o755); err != nil {
				return res, errs.ErrPerm.Wrap(err)
			}
			res.Dirs++
		} else {
			// A tree manifest may omit a parent when the sender's walk skipped it
			// (an unreadable subdirectory, a filtered entry). Creating the parent
			// here keeps a partial tree deliverable instead of failing the whole
			// transfer on one missing level.
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dstDir, p.rel)), 0o755); err != nil {
				return res, errs.ErrPerm.Wrap(err)
			}
			n, err := receiveOne(conn, dstDir, p.rel, item, chunkSize, offer.SessionID, cfg.Config)
			if err != nil {
				return res, err
			}
			received += n
			res.Files++
			res.Bytes += n
		}
	}
	// Each file was acknowledged by its own DONE while it was being written, so
	// there is nothing left to report here. Pausing briefly keeps the socket alive
	// long enough for the sender to read the last of them.
	time.Sleep(doneGrace)
	res.Duration = time.Since(start)
	return res, nil
}

// receiveOne reads one file's frames and lands it atomically.
func receiveOne(conn Conn, dstDir, rel string, item proto.FileItem, chunkSize uint32, sid proto.SessionID, cfg Config) (int64, error) {
	h := blake3.New()
	var received int64
	var words []uint64
	sinceAck := 0
	w, err := fs.NewAtomicWriter(dstDir, rel)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = w.Close()
		}
	}()
	ackBytes := cfg.window() / 2
	if ackBytes < int64(chunkSize) {
		ackBytes = int64(chunkSize)
	}
	var ackedBytes int64
	flush := func() error {
		if sinceAck == 0 {
			return nil
		}
		sinceAck = 0
		ackedBytes = received
		return conn.Send(proto.Frame{Type: proto.AckType, Payload: proto.Ack{
			SessionID:  sid,
			FileID:     item.FileID,
			Bitmap:     proto.Bitmap{Base: 0, Words: append([]uint64(nil), words...)},
			AckedBytes: uint64(received),
		}})
	}
	for {
		f, err := conn.Recv()
		if err != nil {
			return received, err
		}
		switch p := f.Payload.(type) {
		case proto.FileBegin:
			// The sender announces each file before its chunks. Ignoring the frame
			// instead of consuming it would leave it for the next file's loop.
			if p.FileID != item.FileID || p.SessionID != sid {
				return received, errs.ErrFrame.Wrap(errors.New("file begin for another file"))
			}
			continue
		case proto.Chunk:
			if p.FileID != item.FileID || p.SessionID != sid {
				return received, errs.ErrFrame.Wrap(errors.New("chunk for another file"))
			}
			if got := blake3.Sum256(p.Data); got != p.DataHash {
				return received, errs.ErrChunkCorrupt
			}
			if p.Offset != uint64(received) {
				return received, errs.ErrFrame.Wrap(fmt.Errorf("chunk offset %d, expected %d", p.Offset, received))
			}
			if _, err := w.Write(p.Data); err != nil {
				return received, err
			}
			_, _ = h.Write(p.Data)
			received += int64(len(p.Data))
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
					return received, err
				}
			}
		case proto.FileEnd:
			if p.SessionID != sid {
				return received, errs.ErrFrame.Wrap(errors.New("file end for another session"))
			}
			if received != int64(item.Size) {
				return received, errs.ErrFileHash.WithHint(fmt.Sprintf("%s: %d of %d bytes", rel, received, item.Size))
			}
			if err := flush(); err != nil {
				return received, err
			}
			var got [32]byte
			copy(got[:], h.Sum(nil))
			if got != item.FileHash {
				return received, errs.ErrFileHash.WithHint(rel)
			}
			if err := w.Commit(); err != nil {
				return received, err
			}
			committed = true
			// Acknowledge this file immediately. The sender waits for one DONE per
			// file so it can tell which item failed; a single end-of-tree DONE would
			// make every failure look like the last file's.
			if err := conn.Send(proto.Frame{Type: proto.DoneType, Payload: proto.Done{
				SessionID: sid, FilesDone: 1, BytesVerified: uint64(received),
			}}); err != nil {
				return received, err
			}
			// Restore the mode the sender recorded. Windows ignores it.
			if item.Mode != 0 && item.Mode&uint32(os.ModeDir) == 0 {
				_ = os.Chmod(filepath.Join(dstDir, rel), os.FileMode(item.Mode&0o777))
			}
			return received, nil
		case proto.Cancel:
			return received, errs.ErrTimeout.WithHint("sender cancelled")
		default:
			return received, errs.ErrFrame.Wrap(fmt.Errorf("unexpected %T while receiving %s", f.Payload, rel))
		}
	}
}
