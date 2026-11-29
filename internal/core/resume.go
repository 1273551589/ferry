package core

import (
	"errors"
	"fmt"
	"io"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/fs"
	"github.com/sleep/ferry/internal/proto"
)

// Resume describes how much of a transfer a receiver already holds.
type Resume struct {
	// Bytes is a whole number of chunks at the start of the file that are
	// already on disk.
	Bytes int64
	// Found is true when a usable part file was located. Bytes is zero for a
	// part that exists but cannot be built on.
	Found bool
}

// Resumable reports whether there is anything worth resuming.
func (r Resume) Resumable() bool { return r.Found && r.Bytes > 0 }

// discoverResume inspects the destination for a part file and decides how much
// can be kept.
//
// What this can and cannot prove:
//
//   - It CAN prove the part is a regular file inside the destination (that is
//     fs.OpenAtomicWriter's job), that it is no longer than the target, and that
//     it ends on a chunk boundary.
//   - It CANNOT prove the bytes are correct. The manifest carries only a
//     whole-file hash, and a hash does not let you verify a prefix. Verifying
//     against anything weaker would be security theatre.
//
// So a resume is an optimisation, never a trust decision. The file is published
// only after FILE_END confirms the whole-file hash, and a mismatch restarts the
// transfer once from zero rather than publishing anything. The worst case is a
// wasted round trip; it is never a corrupted file.
func discoverResume(dstDir string, item proto.FileItem, chunkSize uint32) Resume {
	if chunkSize == 0 {
		chunkSize = DefaultChunkSize
	}
	if !fs.PartExists(dstDir, item.RelPath) {
		return Resume{}
	}
	w, err := fs.OpenAtomicWriter(dstDir, item.RelPath)
	if err != nil {
		// A part we cannot open safely is not a resume candidate.
		return Resume{}
	}
	// This handle must be released WITHOUT deleting the part file: the decision
	// here is only "how much can be kept", and Close() on a writer aborts the
	// transfer by removing the part. Use Detach for that.
	defer w.Detach()

	size, err := w.Size()
	if err != nil || size <= 0 || uint64(size) > item.Size {
		return Resume{}
	}
	// Only whole chunks are resumable: the sender's progress is tracked in whole
	// chunks, and a partial chunk would leave a gap no ACK could describe.
	keep := size / int64(chunkSize) * int64(chunkSize)
	if keep == 0 {
		if uint64(size) == item.Size && size > 0 {
			return Resume{Bytes: size, Found: true}
		}
		return Resume{}
	}
	// A part longer than the number of whole chunks gets trimmed so every byte
	// kept is covered by an ACK. The trailing partial chunk has to be re-sent
	// anyway.
	if size != keep {
		if err := w.Truncate(keep); err != nil {
			return Resume{}
		}
	}
	return Resume{Bytes: keep, Found: true}
}

// discardResume removes a part file that cannot be trusted, so the retry starts
// from a clean slate rather than appending to known-bad bytes.
func discardResume(dstDir, rel string) {
	w, err := fs.OpenAtomicWriter(dstDir, rel)
	if err != nil {
		return
	}
	// Close without Commit removes the part file.
	_ = w.Close()
}

// resumeStateFrame builds the RESUME_STATE the receiver sends right after
// ACCEPT. The bitmap marks which chunks are already on disk; the sender uses it
// to decide where to start.
func resumeStateFrame(sid proto.SessionID, fileID uint32, bytes int64, chunkSize uint32) proto.Frame {
	if chunkSize == 0 {
		chunkSize = DefaultChunkSize
	}
	n := int((bytes + int64(chunkSize) - 1) / int64(chunkSize))
	words := make([]uint64, 0)
	if n > 0 {
		words = make([]uint64, (n+63)/64)
		for i := 0; i < n; i++ {
			words[i/64] |= 1 << (uint(i) % 64)
		}
	}
	return proto.Frame{Type: proto.ResumeStateType, Payload: proto.ResumeState{
		SessionID: sid,
		PerFile:   []proto.FileState{{FileID: fileID, Bitmap: proto.Bitmap{Base: 0, Words: words}}},
	}}
}

// readResumeState waits for the receiver's RESUME_STATE and returns how many
// bytes it already holds. A sender that gets anything else (or a bitmap for
// another session) starts from zero rather than guessing.
func readResumeState(conn Conn, sid proto.SessionID, chunkSize uint32, total int64) (int64, error) {
	f, err := conn.Recv()
	if err != nil {
		return 0, err
	}
	// A receiver that failed before it could compute a resume point sends ERROR.
	// Surfacing it here is what keeps a local failure on the far side from
	// looking like a hang on this side.
	if pe, isErr := f.Payload.(proto.Error); isErr {
		return 0, errs.New(pe.Code, pe.Msg).WithHint("receiver could not start the transfer")
	}
	st, ok := f.Payload.(proto.ResumeState)
	if !ok {
		return 0, errs.ErrFrame.Wrap(fmt.Errorf("expected RESUME_STATE, got %T", f.Payload))
	}
	if st.SessionID != sid {
		return 0, errs.ErrFrame.Wrap(errors.New("resume state for another session"))
	}
	if len(st.PerFile) == 0 {
		return 0, nil
	}
	// Count the leading run of set bits: a resume is only valid for a contiguous
	// prefix, and a hole would mean re-sending from the hole onward.
	words := st.PerFile[0].Bitmap.Words
	var set int
	for _, w := range words {
		if w == ^uint64(0) {
			set += 64
			continue
		}
		for bit := 0; bit < 64; bit++ {
			if w&(1<<uint(bit)) == 0 {
				goto done
			}
			set++
		}
	}
done:
	bytes := int64(set) * int64(chunkSize)
	if bytes > total {
		bytes = total
	}
	return bytes, nil
}

// hashExisting feeds the bytes already in the part file into h so the final
// whole-file hash covers them.
func hashExisting(w *fs.AtomicWriter, n int64, chunkSize uint32, h io.Writer) error {
	if n == 0 {
		return nil
	}
	if _, err := w.Seek(0, io.SeekStart); err != nil {
		return errs.ErrDiskIO.Wrap(err)
	}
	buf := make([]byte, chunkSize)
	var done int64
	for done < n {
		want := int64(chunkSize)
		if rest := n - done; rest < want {
			want = rest
		}
		if _, err := io.ReadFull(w, buf[:want]); err != nil {
			return errs.ErrDiskIO.Wrap(err)
		}
		if _, err := h.Write(buf[:want]); err != nil {
			return errs.ErrDiskIO.Wrap(err)
		}
		done += want
	}
	return nil
}
