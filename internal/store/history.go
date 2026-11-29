package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
)

// History writes finished transfers into the sessions/files tables so `ferry
// history` has something to show.
//
// It is deliberately append-mostly: a transfer that finished is history, and a
// record that changes after the fact is worse than no record. The only update is
// the final byte count and state, written once when the transfer ends.
//
// A failure to record must never fail the transfer: the file already arrived, and
// telling the user "we could not remember this" is less useful than telling them
// it worked. Callers get the error so they can log it.
type History struct {
	store *Store
	// Now is injectable so tests get deterministic timestamps.
	Now func() time.Time
}

// NewHistory wraps a store.
func NewHistory(s *Store) *History {
	return &History{store: s, Now: time.Now}
}

// Record describes one finished transfer.
type Record struct {
	// SessionID is the wire session id, so a history row can be correlated with a
	// protocol trace. Empty means "generate one".
	SessionID proto.SessionID
	// PeerID is the other device's id.
	PeerID proto.DeviceID
	// Role is "send" or "recv".
	Role string
	// Direction is the transfer direction from this device's point of view.
	Direction string
	ChunkSize int64
	State     string
	Bytes     int64
	// Files lists what moved. Empty for a failed transfer with no manifest.
	Files []FileRecord
}

// FileRecord is one entry of a finished transfer.
type FileRecord struct {
	ID      uint32
	RelPath string
	Size    int64
	Hash    [32]byte
	State   string
}

// validRole and validState mirror the CHECK constraints the repos enforce, so a
// bad value is caught here with a clear message instead of a SQL error.
func validRole(s string) bool { return s == "send" || s == "recv" }
func validState(s string) bool {
	switch s {
	case "active", "suspended", "done", "cancelled", "failed":
		return true
	}
	return false
}

// Write records a transfer. A nil History is a no-op so callers do not need to
// guard every call.
func (h *History) Write(r Record) error {
	if h == nil || h.store == nil {
		return nil
	}
	if !validRole(r.Role) {
		return errs.ErrInternal.WithHint("history role must be send or recv")
	}
	// The schema only knows four states. A failed transfer is recorded as
	// "cancelled" rather than inventing a fifth value the repo rejects: what the
	// history needs to preserve is that it did not complete, not why.
	state := r.State
	if state == "failed" {
		state = "cancelled"
	}
	if !oneOf(state, "active", "suspended", "done", "cancelled") {
		return errs.ErrInternal.WithHint("history state is not one of the known values")
	}
	// The repo requires a non-empty peer id and a positive chunk size. A history
	// row for a transfer with no manifest still deserves to exist, so fill in
	// honest placeholders rather than refusing to record it.
	peer := r.PeerID[:]
	if allZero(peer) {
		peer = []byte("unknown0")
	}
	chunkSize := r.ChunkSize
	if chunkSize <= 0 {
		chunkSize = 1 << 20
	}
	now := h.Now().Unix()
	sid := r.SessionID[:]
	if len(sid) != 16 || allZero(sid) {
		var fresh proto.SessionID
		if _, err := rand.Read(fresh[:]); err != nil {
			return errs.ErrInternal.Wrap(err)
		}
		sid = fresh[:]
	}
	// The schema wants a resume token; history rows never resume, so an empty one
	// would violate NOT NULL, and a zero one would look like a real token. A
	// random value is the least surprising: it is unusable and obviously so.
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return errs.ErrInternal.Wrap(err)
	}
	hash := func(b []byte) []byte { return append([]byte(nil), b...) }
	_ = hash
	direction := r.Direction
	if direction == "" {
		direction = r.Role
	}

	// One transaction: a session row without its files is a lie about what moved.
	return h.store.WithTx(func(tx *Tx) error {
		if err := tx.Sessions.Create(Session{
			SessionID: sid, ResumeToken: token[:], Role: r.Role,
			PeerID: peer, Direction: direction,
			ChunkSize: chunkSize, CreatedAt: now, UpdatedAt: now,
			State: state, TotalBytes: r.Bytes, DoneBytes: r.Bytes,
		}); err != nil {
			return err
		}
		if len(r.Files) == 0 {
			return nil
		}
		files := make([]File, 0, len(r.Files))
		for _, f := range r.Files {
			h := f.Hash[:]
			files = append(files, File{
				SessionID: sid,
				FileID:    int64(f.ID),
				RelPath:   f.RelPath,
				Size:      f.Size,
				FileHash:  h,
				State:     f.State,
			})
		}
		return tx.Files.UpsertMany(files)
	})
}

// Entry is one row of `ferry history`.
type Entry struct {
	SessionID string
	Role      string
	PeerID    string
	State     string
	Bytes     int64
	CreatedAt time.Time
	UpdatedAt time.Time
	FileCount int
}

// Recent returns the last n sessions, newest first.
func (h *History) Recent(n int) ([]Entry, error) {
	if h == nil || h.store == nil {
		return nil, nil
	}
	if n <= 0 {
		n = 20
	}
	rows, err := h.store.DB().Query(`
		SELECT s.session_id, s.role, s.peer_id, s.state, s.total_bytes,
		       s.created_at, s.updated_at,
		       (SELECT COUNT(*) FROM files f WHERE f.session_id = s.session_id)
		FROM sessions s
		ORDER BY s.created_at DESC
		LIMIT ?`, n)
	if err != nil {
		return nil, storeErr("read history", err)
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var (
			sid, peer              []byte
			roleS, stateS          string
			total, created, update int64
			count                  int
		)
		if err := rows.Scan(&sid, &roleS, &peer, &stateS, &total, &created, &update, &count); err != nil {
			return nil, storeErr("scan history", err)
		}
		out = append(out, Entry{
			SessionID: hex.EncodeToString(sid),
			Role:      roleS,
			PeerID:    hex.EncodeToString(peer),
			State:     stateS,
			Bytes:     total,
			CreatedAt: time.Unix(created, 0),
			UpdatedAt: time.Unix(update, 0),
			FileCount: count,
		})
	}
	return out, storeErr("read history", rows.Err())
}

// Prune drops sessions older than keep, with their files and chunk bitmaps.
func (h *History) Prune(keep time.Duration) (int, error) {
	if h == nil || h.store == nil {
		return 0, nil
	}
	cutoff := h.Now().Add(-keep).Unix()
	var removed int
	err := h.store.WithTx(func(tx *Tx) error {
		rows, err := tx.tx.Query(`SELECT session_id FROM sessions WHERE created_at < ?`, cutoff)
		if err != nil {
			return err
		}
		var ids [][]byte
		for rows.Next() {
			var id []byte
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, append([]byte(nil), id...))
		}
		rows.Close()
		for _, id := range ids {
			if err := tx.Sessions.Delete(id); err != nil {
				return err
			}
			removed++
		}
		return nil
	})
	if err != nil {
		return removed, err
	}
	return removed, nil
}

func allZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}

var _ = fmt.Sprintf
var _ = errors.Is
