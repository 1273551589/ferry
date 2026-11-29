package store

import (
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/sleep/ferry/internal/errs"
)

type queryer interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

// beginner is implemented by *sql.DB and *sql.Tx. ChunkRepository needs it
// because a bitmap merge is a read-modify-write that must be atomic: two ACKs
// for the same file would otherwise interleave and lose bits.
type beginner interface {
	Begin() (*sql.Tx, error)
}
type Session struct {
	SessionID, ResumeToken          []byte
	Role                            string
	PeerID                          []byte
	Direction                       string
	ChunkSize, CreatedAt, UpdatedAt int64
	State                           string
	TotalBytes, DoneBytes           int64
}
type SessionRepo struct {
	q     queryer
	store *Store
}

func (r *SessionRepo) Create(x Session) error {
	if !validSession(x) {
		return invalid("session")
	}
	_, e := r.q.Exec(`INSERT INTO sessions VALUES(?,?,?,?,?,?,?,?,?,?,?)`, x.SessionID, x.ResumeToken, x.Role, x.PeerID, x.Direction, x.ChunkSize, x.CreatedAt, x.UpdatedAt, x.State, x.TotalBytes, x.DoneBytes)
	return storeErr("create session", e)
}
func (r *SessionRepo) Get(id []byte) (Session, error) {
	var x Session
	e := r.q.QueryRow(`SELECT session_id,resume_token,role,peer_id,direction,chunk_size,created_at,updated_at,state,total_bytes,done_bytes FROM sessions WHERE session_id=?`, id).Scan(&x.SessionID, &x.ResumeToken, &x.Role, &x.PeerID, &x.Direction, &x.ChunkSize, &x.CreatedAt, &x.UpdatedAt, &x.State, &x.TotalBytes, &x.DoneBytes)
	return x, storeErr("get session", e)
}
func (r *SessionRepo) Update(x Session) error {
	if !validSession(x) {
		return invalid("session")
	}
	res, e := r.q.Exec(`UPDATE sessions SET resume_token=?,role=?,peer_id=?,direction=?,chunk_size=?,created_at=?,updated_at=?,state=?,total_bytes=?,done_bytes=? WHERE session_id=?`, x.ResumeToken, x.Role, x.PeerID, x.Direction, x.ChunkSize, x.CreatedAt, x.UpdatedAt, x.State, x.TotalBytes, x.DoneBytes, x.SessionID)
	return affected(res, e, "update session")
}
func (r *SessionRepo) List() ([]Session, error) {
	rows, e := r.q.Query(`SELECT session_id,resume_token,role,peer_id,direction,chunk_size,created_at,updated_at,state,total_bytes,done_bytes FROM sessions ORDER BY created_at,session_id`)
	if e != nil {
		return nil, storeErr("list sessions", e)
	}
	defer rows.Close()
	out := []Session{}
	for rows.Next() {
		var x Session
		if e = rows.Scan(&x.SessionID, &x.ResumeToken, &x.Role, &x.PeerID, &x.Direction, &x.ChunkSize, &x.CreatedAt, &x.UpdatedAt, &x.State, &x.TotalBytes, &x.DoneBytes); e != nil {
			return nil, storeErr("scan session", e)
		}
		out = append(out, x)
	}
	return out, storeErr("list sessions", rows.Err())
}
func (r *SessionRepo) Delete(id []byte) error {
	if r.store != nil {
		return r.store.WithTx(func(tx *Tx) error { return tx.Sessions.Delete(id) })
	}
	_, e := r.q.Exec(`DELETE FROM chunks WHERE session_id=?`, id)
	if e != nil {
		return storeErr("delete chunks", e)
	}
	_, e = r.q.Exec(`DELETE FROM files WHERE session_id=?`, id)
	if e != nil {
		return storeErr("delete files", e)
	}
	res, e := r.q.Exec(`DELETE FROM sessions WHERE session_id=?`, id)
	return affected(res, e, "delete session")
}
func validSession(x Session) bool {
	return oneOf(x.Role, "send", "recv") && len(x.SessionID) > 0 && len(x.ResumeToken) > 0 && len(x.PeerID) > 0 && x.ChunkSize > 0 && x.TotalBytes >= 0 && x.DoneBytes >= 0 && x.DoneBytes <= x.TotalBytes && oneOf(x.State, "active", "suspended", "done", "cancelled")
}

type File struct {
	SessionID []byte
	FileID    int64
	RelPath   string
	Size      int64
	FileHash  []byte
	State     string
	TmpPath   *string
}
type FileRepo struct {
	q     queryer
	store *Store
}

func (r *FileRepo) ListBySession(id []byte) ([]File, error) {
	rows, e := r.q.Query(`SELECT session_id,file_id,rel_path,size,file_hash,state,tmp_path FROM files WHERE session_id=? ORDER BY file_id`, id)
	if e != nil {
		return nil, storeErr("list files", e)
	}
	defer rows.Close()
	out := []File{}
	for rows.Next() {
		var f File
		if e = rows.Scan(&f.SessionID, &f.FileID, &f.RelPath, &f.Size, &f.FileHash, &f.State, &f.TmpPath); e != nil {
			return nil, storeErr("scan file", e)
		}
		out = append(out, f)
	}
	return out, storeErr("list files", rows.Err())
}
func (r *FileRepo) UpsertMany(fs []File) error {
	if r.store != nil {
		return r.store.WithTx(func(tx *Tx) error { return tx.Files.UpsertMany(fs) })
	}
	for _, f := range fs {
		if len(f.SessionID) == 0 || f.FileID < 0 || f.Size < 0 || f.RelPath == "" || !oneOf(f.State, "pending", "partial", "done", "failed") {
			return invalid("file")
		}
		_, e := r.q.Exec(`INSERT INTO files VALUES(?,?,?,?,?,?,?) ON CONFLICT(session_id,file_id) DO UPDATE SET rel_path=excluded.rel_path,size=excluded.size,file_hash=excluded.file_hash,state=excluded.state,tmp_path=excluded.tmp_path`, f.SessionID, f.FileID, f.RelPath, f.Size, f.FileHash, f.State, f.TmpPath)
		if e != nil {
			return storeErr("upsert file", e)
		}
	}
	return nil
}
func (r *FileRepo) UpdateState(sid []byte, id int64, state string) error {
	if !oneOf(state, "pending", "partial", "done", "failed") {
		return invalid("file state")
	}
	res, e := r.q.Exec(`UPDATE files SET state=? WHERE session_id=? AND file_id=?`, state, sid, id)
	return affected(res, e, "update file")
}

type ChunkRepo struct{ q queryer }

// Read returns the combined bitmap indexed by 64-chunk words, with bit zero at the first represented chunk.
func (r *ChunkRepo) Read(sid []byte, fileID int64) ([]uint64, error) {
	rows, e := r.q.Query(`SELECT base,word_count,bitmap FROM chunks WHERE session_id=? AND file_id=? ORDER BY base`, sid, fileID)
	if e != nil {
		return nil, storeErr("read chunks", e)
	}
	defer rows.Close()
	out := []uint64{}
	for rows.Next() {
		var base int64
		var count int
		var b []byte
		if e = rows.Scan(&base, &count, &b); e != nil {
			return nil, storeErr("scan chunks", e)
		}
		if count < 0 || len(b) != count*8 || base < 0 || base%64 != 0 || base > 1<<30 {
			return nil, invalid("bitmap encoding")
		}
		end := int(base/64) + count
		if end > len(out) {
			out = append(out, make([]uint64, end-len(out))...)
		}
		for i := 0; i < count; i++ {
			out[int(base/64)+i] |= binary.LittleEndian.Uint64(b[i*8:])
		}
	}
	return out, storeErr("read chunks", rows.Err())
}

// Write replaces the addressed aligned words. base is a chunk index and must be 64-aligned.
func (r *ChunkRepo) Write(sid []byte, fileID, base int64, words []uint64) error {
	if base%64 != 0 {
		return invalid("unaligned bitmap write")
	}
	return r.put(sid, fileID, base, words, false)
}

// Merge ORs ACK bits, including unaligned and overlapping ACK ranges, atomically.
func (r *ChunkRepo) Merge(sid []byte, fileID, base int64, words []uint64) error {
	return r.put(sid, fileID, base, words, true)
}

// put stores the whole years-long bitmap of one file in a single row, exactly
// as docs/02 §9.1 defines the table: `base` is the first chunk of the row and
// `bitmap` is word_count*8 bytes of consecutive bits from there. Keeping one
// row per file is what makes an ACK of many words a single round trip, and it
// is what keeps two overlapping ACK ranges from disagreeing about a word.
func (r *ChunkRepo) put(sid []byte, fileID, base int64, words []uint64, merge bool) error {
	if b, ok := r.q.(beginner); ok {
		tx, e := b.Begin()
		if e != nil {
			return storeErr("begin bitmap", e)
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()
		if e = putOn(tx, sid, fileID, base, words, merge); e != nil {
			return e
		}
		if e = tx.Commit(); e != nil {
			return storeErr("commit bitmap", e)
		}
		committed = true
		return nil
	}
	return putOn(r.q, sid, fileID, base, words, merge)
}

func putOn(q queryer, sid []byte, fileID, base int64, words []uint64, merge bool) error {
	const maxWords = 1 << 20 // 8 MiB bitmap == the protocol's frame payload limit
	if base < 0 || base > 1<<40 || len(sid) == 0 || fileID < 0 || len(words) == 0 {
		return invalid("bitmap")
	}
	first := int(base / 64)
	shift := uint(base % 64)
	// A range starting mid-word needs one more word, because bit 0 of the input
	// is chunk `base`, not chunk first*64 (docs/02 line 320).
	span := len(words)
	if shift != 0 {
		span++
	}
	if first+span > maxWords {
		return invalid("bitmap")
	}
	cur, e := readBitmap(q, sid, fileID)
	if e != nil {
		return e
	}
	size := first + span
	if len(cur) > size {
		size = len(cur)
	}
	next := make([]uint64, size)
	copy(next, cur)
	if !merge {
		for i := 0; i < span; i++ {
			next[first+i] = 0
		}
	}
	for i, w := range words {
		if shift == 0 {
			next[first+i] |= w
			continue
		}
		next[first+i] |= w << shift
		next[first+i+1] |= w >> (64 - shift)
	}
	// Trailing zero words carry no information; trimming them keeps word_count
	// equal to the highest chunk index actually represented.
	for len(next) > 1 && next[len(next)-1] == 0 {
		next = next[:len(next)-1]
	}
	ins := `INSERT INTO chunks(session_id,file_id,base,word_count,bitmap) VALUES (?,?,0,?,?)
	      ON CONFLICT(session_id,file_id,base) DO UPDATE SET
	       word_count=excluded.word_count, bitmap=excluded.bitmap`
	_, e = q.Exec(ins, sid, fileID, len(next), encode(next))
	return storeErr("write bitmap", e)
}

// readBitmap returns the stored bitmap for one file, or nil when none is
// recorded yet.
func readBitmap(q queryer, sid []byte, fileID int64) ([]uint64, error) {
	var count int
	var b []byte
	e := q.QueryRow(`SELECT word_count,bitmap FROM chunks WHERE session_id=? AND file_id=? ORDER BY base LIMIT 1`, sid, fileID).Scan(&count, &b)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, storeErr("read bitmap", e)
	}
	if count < 0 || len(b) != count*8 {
		return nil, invalid("bitmap encoding")
	}
	return decode(b), nil
}

func decode(b []byte) []uint64 {
	out := make([]uint64, len(b)/8)
	for i := range out {
		out[i] = binary.LittleEndian.Uint64(b[i*8:])
	}
	return out
}

func encode(w []uint64) []byte {
	b := make([]byte, len(w)*8)
	for i, v := range w {
		binary.LittleEndian.PutUint64(b[i*8:], v)
	}
	return b
}

type TrustedDevice struct {
	DeviceID, PK []byte
	Name         string
	PairedAt     int64
	LastSeen     *int64
	AutoAccept   bool
	RecvDir      *string
}
type TrustRepo struct{ q queryer }

func (r *TrustRepo) Trust(d TrustedDevice) error {
	if len(d.DeviceID) == 0 || d.Name == "" {
		return invalid("trusted device")
	}
	_, e := r.q.Exec(`INSERT INTO trusted_devices VALUES(?,?,?,?,?,?,?) ON CONFLICT(device_id) DO UPDATE SET pk=excluded.pk,name=excluded.name,paired_at=excluded.paired_at,last_seen=excluded.last_seen,auto_accept=excluded.auto_accept,recv_dir=excluded.recv_dir`, d.DeviceID, d.PK, d.Name, d.PairedAt, d.LastSeen, d.AutoAccept, d.RecvDir)
	return storeErr("trust device", e)
}
func (r *TrustRepo) Revoke(id []byte) error {
	res, e := r.q.Exec(`DELETE FROM trusted_devices WHERE device_id=?`, id)
	return affected(res, e, "revoke device")
}
func (r *TrustRepo) IsTrusted(id []byte) (bool, error) {
	var n int
	e := r.q.QueryRow(`SELECT EXISTS(SELECT 1 FROM trusted_devices WHERE device_id=?)`, id).Scan(&n)
	return n != 0, storeErr("check trust", e)
}
func (r *TrustRepo) List() ([]TrustedDevice, error) {
	rows, e := r.q.Query(`SELECT device_id,pk,name,paired_at,last_seen,auto_accept,recv_dir FROM trusted_devices ORDER BY paired_at,device_id`)
	if e != nil {
		return nil, storeErr("list trusted devices", e)
	}
	defer rows.Close()
	out := []TrustedDevice{}
	for rows.Next() {
		var d TrustedDevice
		if e = rows.Scan(&d.DeviceID, &d.PK, &d.Name, &d.PairedAt, &d.LastSeen, &d.AutoAccept, &d.RecvDir); e != nil {
			return nil, storeErr("scan trusted device", e)
		}
		out = append(out, d)
	}
	return out, storeErr("list trusted devices", rows.Err())
}

func oneOf(s string, values ...string) bool {
	for _, v := range values {
		if s == v {
			return true
		}
	}
	return false
}
func invalid(what string) error { return errs.ErrFrame.Wrap(fmt.Errorf("invalid %s", what)) }
func affected(res sql.Result, e error, op string) error {
	if e != nil {
		return storeErr(op, e)
	}
	n, er := res.RowsAffected()
	if er != nil {
		return storeErr(op, er)
	}
	if n == 0 {
		return errs.ErrNotFound.Wrap(fmt.Errorf("%s: %w", op, sql.ErrNoRows))
	}
	return nil
}
