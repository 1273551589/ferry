package web

import (
	"crypto/rand"
	"encoding/base32"
	"sync"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/fs"
	"github.com/sleep/ferry/internal/proto"
)

// TokenTTL is how long a QR code stays usable. Ten minutes is long enough to
// walk to the other room and short enough that a leaked screenshot expires.
const TokenTTL = 10 * time.Minute

// UploadToken is one browser grant.
//
// It is single use by design: the token is what a QR code carries, and a QR code
// gets photographed, forwarded, and screenshotted. Single use means the damage
// from a leaked image is limited to whoever used it first, and the sender sees a
// second attempt fail rather than silently succeed.
type UploadToken struct {
	Value     string
	CreatedAt time.Time
	// FP is the certificate fingerprint prefix shown to the user for manual
	// comparison against the browser's warning page.
	FP   string
	used bool
}

// Device is what the sender is offering to the browser.
type Device struct {
	Session proto.SessionID
	// Name is the label shown in the picker.
	Name string
	// Files maps a numeric id to a path under Root. The browser never sees a
	// filesystem path: it gets an index, and the server resolves it.
	Files []FileEntry
	// Root is the directory all Files are relative to.
	Root string
	// ChunkSize is advertised to the browser so it slices consistently.
	ChunkSize uint32
}

// FileEntry is one downloadable file.
type FileEntry struct {
	ID   uint32
	Name string
	Size int64
	Hash [32]byte
	// Rel is the path under Root. It is never serialised to the browser; the
	// struct field stays lowercase-free because the CLI builds entries.
	Rel string
}

// Session tracks one browser's progress.
type Session struct {
	ID        proto.SessionID
	CreatedAt time.Time
	ExpiresAt time.Time
	Device    *Device
	// received maps file id to the set of completed chunk indices.
	received map[uint32]map[int]bool
	// writers holds the in-progress part file per file id. It is created on the
	// first chunk and released by complete.
	writers map[uint32]*fs.AtomicWriter
	done    bool
	mu      sync.Mutex
}

// ReceivedChunks returns how many chunks of a file have landed.
func (s *Session) ReceivedChunks(fileID uint32) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.received[fileID])
}

// NextExpected is the lowest chunk index not yet stored. Chunks must arrive in
// order so a partially written file is always a clean prefix.
func (s *Session) NextExpected(fileID uint32) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := s.received[fileID]
	for i := 0; ; i++ {
		if !set[i] {
			return i
		}
	}
}

// mark stores a chunk index.
func (s *Session) mark(fileID uint32, idx int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.received[fileID] == nil {
		s.received[fileID] = map[int]bool{}
	}
	s.received[fileID][idx] = true
}

// Bitmap returns the received bitmap for a file, one bit per chunk, for the
// browser's resume logic.
func (s *Session) Bitmap(fileID uint32) []uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := s.received[fileID]
	highest := -1
	for i := range set {
		if i > highest {
			highest = i
		}
	}
	if highest < 0 {
		return nil
	}
	words := make([]uint64, (highest+64)/64)
	for i := range set {
		words[i/64] |= 1 << (uint(i) % 64)
	}
	return words
}

// Registry holds the outstanding tokens and live sessions.
type Registry struct {
	mu       sync.Mutex
	tokens   map[string]*UploadToken
	sessions map[proto.SessionID]*Session
	now      func() time.Time
}

// NewRegistry creates an empty registry with a real clock.
func NewRegistry() *Registry {
	return &Registry{
		tokens:   map[string]*UploadToken{},
		sessions: map[proto.SessionID]*Session{},
		now:      time.Now,
	}
}

// NewToken mints a 32-byte base32 token for a QR code.
func (r *Registry) NewToken() (UploadToken, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return UploadToken{}, errs.ErrInternal.Wrap(err)
	}
	// Base32 without padding: the token goes in a URL and a QR code, and "=" at
	// the end just costs space.
	val := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw[:])
	t := UploadToken{Value: val, CreatedAt: r.now()}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tokens[val] = &t
	return t, nil
}

// Redeem exchanges a token for a session. A token works once, and only before it
// expires.
func (r *Registry) Redeem(token string, dev *Device) (*Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tokens[token]
	if !ok {
		return nil, errs.ErrUnauthorized.WithHint("token is not valid")
	}
	if t.used {
		// A second use is either a forwarded screenshot or a retry. Both must fail:
		// retrying with a fresh scan is easy, distinguishing the two is not.
		return nil, errs.ErrUnauthorized.WithHint("token has already been used; scan a new code")
	}
	if r.now().Sub(t.CreatedAt) > TokenTTL {
		delete(r.tokens, token)
		return nil, errs.ErrTimeout.WithHint("token expired; scan a new code")
	}
	// Keep the entry (marked used) instead of deleting it: a caller retrying a
	// code deserves "already used", not "not valid". The entry is dropped by
	// Sweep once it ages out, so this costs a few bytes for ten minutes.
	t.used = true

	var sid proto.SessionID
	if _, err := rand.Read(sid[:]); err != nil {
		return nil, errs.ErrInternal.Wrap(err)
	}
	s := &Session{
		ID:        sid,
		CreatedAt: r.now(),
		ExpiresAt: r.now().Add(4 * time.Hour),
		Device:    dev,
		received:  map[uint32]map[int]bool{},
	}
	r.sessions[sid] = s
	return s, nil
}

// Get returns a live session.
func (r *Registry) Get(sid proto.SessionID) (*Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[sid]
	if !ok {
		return nil, errs.ErrNotFound.WithHint("session does not exist")
	}
	if r.now().After(s.ExpiresAt) {
		delete(r.sessions, sid)
		return nil, errs.ErrTimeout.WithHint("session expired")
	}
	return s, nil
}

// Release abandons any in-progress part files. An abandoned upload must not
// leave a .ferry-part behind: the next attempt would find it and the user would
// wonder what it is.
func (s *Session) Release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.writers {
		_ = w.Close()
	}
	s.writers = nil
}

// Sweep drops expired tokens and sessions.
func (r *Registry) Sweep() {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, t := range r.tokens {
		if now.Sub(t.CreatedAt) > TokenTTL {
			delete(r.tokens, k)
		}
	}
	for k, s := range r.sessions {
		if now.After(s.ExpiresAt) {
			s.Release()
			delete(r.sessions, k)
		}
	}
}

// ReleaseAll abandons every session immediately, regardless of expiry.
//
// Shutdown needs this: Sweep only drops expired sessions, so a server that stops
// while an upload is in flight leaves a .ferry-part behind and a test directory
// that cannot be removed on Windows. It is also what the CLI does on Ctrl-C.
func (r *Registry) ReleaseAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, s := range r.sessions {
		s.Release()
		delete(r.sessions, k)
	}
}
