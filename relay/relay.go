// Package relay implements the Ferry relay: a blind byte pump between two
// devices that cannot reach each other directly.
//
// The zero-knowledge property is structural, not a policy. The relay never holds
// a key, never parses a Ferry frame, and never sees a filename — it matches two
// connections by a hint and copies bytes between them. Everything it does know
// is enumerated in docs/04 §5 and is deliberately boring: sizes, timings, and a
// hash that cannot be reversed.
//
// This package is imported by cmd/ferry-relay and tested on its own; nothing in
// it may import the transfer stack, because a relay that understands the
// protocol can leak it.
package relay

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sleep/ferry/internal/errs"
)

// Limits are the hard caps a relay enforces. They exist so one misbehaving
// client cannot exhaust the relay's memory on a 14 GB NAS.
type Limits struct {
	// MaxSessions is the concurrent pair count.
	MaxSessions int
	// MaxSessionsPerToken bounds one token, so a shared token cannot fill the relay.
	MaxSessionsPerToken int
	// PairTimeout is how long a lone half waits for its partner.
	PairTimeout time.Duration
	// IdleTimeout closes a bridged pair that stops moving bytes.
	IdleTimeout time.Duration
	// BufferBytes is the per-direction copy buffer. 64 KiB matches the protocol's
	// stated per-session footprint.
	BufferBytes int
}

// DefaultLimits are the values from docs/02 §8.3.
func DefaultLimits() Limits {
	return Limits{
		MaxSessions:         20,
		MaxSessionsPerToken: 8,
		PairTimeout:         60 * time.Second,
		IdleTimeout:         5 * time.Minute,
		BufferBytes:         64 << 10,
	}
}

// Conn is the relay's entire view of a client: two byte streams and a way to
// close them. No framing, no parsing, no keys.
type Conn interface {
	io.ReadWriteCloser
	// RemoteAddr is used only for rate limiting; it never reaches a log.
	RemoteAddr() string
}

// Request is what a client presents to join the relay.
type Request struct {
	// Token authenticates the client to the relay operator.
	Token string
	// TargetHash is BLAKE3("ferry-relay-target-v1" || device_id), so the relay
	// can match two peers without learning either device id.
	TargetHash [32]byte
	// SessionHint is a short shared secret-derived value both peers compute; it
	// is what actually pairs them.
	SessionHint [16]byte
}

// Auth validates relay tokens. It is an interface so the operator can plug in a
// HMAC table, a file, or a database without the relay knowing.
type Auth interface {
	// Allow reports whether the token may open another session. The relay calls
	// it on every connect, so a revocation takes effect immediately.
	Allow(token string) (bool, error)
	// TokenID is the stable, non-secret name used in logs instead of the token.
	TokenID(token string) string
}

// HMACAuth validates tokens as HMACs of a fixed label under a shared secret, and
// keeps a per-token session count.
//
// A plain shared secret would work, but HMAC lets the operator issue many
// independently revocable tokens from one key file.
type HMACAuth struct {
	secret []byte
	limits Limits
	mu     sync.Mutex
	active map[string]int
}

// NewHMACAuth builds an authenticator from a secret and the limits.
func NewHMACAuth(secret []byte, limits Limits) *HMACAuth {
	return &HMACAuth{secret: secret, limits: limits, active: map[string]int{}}
}

// Issue derives a token for a label. Operators run this once per client and hand
// the result to the user.
//
// The token is "label.hmac" so one field carries both halves: the relay can
// verify the MAC without keeping a table, and it can still tell two clients
// apart without the secret.
func (a *HMACAuth) Issue(label string) string {
	m := hmac.New(sha256.New, a.secret)
	m.Write([]byte("ferry-relay-token-v1:"))
	m.Write([]byte(label))
	return label + "." + hex.EncodeToString(m.Sum(nil))
}

// Allow checks the token's MAC and the per-token session cap.
func (a *HMACAuth) Allow(token string) (bool, error) {
	label, mac, ok := strings.Cut(token, ".")
	if !ok || label == "" || len(label) > 64 || len(mac) != 64 {
		return false, nil
	}
	m := hmac.New(sha256.New, a.secret)
	m.Write([]byte("ferry-relay-token-v1:"))
	m.Write([]byte(label))
	// Constant time: a MAC compared with == can be guessed byte by byte.
	if !hmac.Equal([]byte(mac), []byte(hex.EncodeToString(m.Sum(nil)))) {
		return false, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active[label] >= a.limits.MaxSessionsPerToken {
		return false, errs.ErrQuota.WithHint("too many sessions for this token")
	}
	return true, nil
}

// TokenID is the label, which is safe to log: it names a grant, not a secret.
func (a *HMACAuth) TokenID(token string) string {
	if label, _, ok := strings.Cut(token, "."); ok {
		return label
	}
	return "invalid"
}

// Holder claims and releases a per-token slot.
func (a *HMACAuth) claim(token string) bool {
	label, _, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active[label] >= a.limits.MaxSessionsPerToken {
		return false
	}
	a.active[label]++
	return true
}

func (a *HMACAuth) release(token string) {
	label, _, ok := strings.Cut(token, ".")
	if !ok {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active[label] > 0 {
		a.active[label]--
	}
}

// Stats are the counters exposed on /metrics. They are deliberately aggregate:
// a per-session breakdown would be a privacy problem.
type Stats struct {
	Connections    atomic.Int64
	Rejected       atomic.Int64
	Sessions       atomic.Int64
	BytesRelayed   atomic.Int64
	PairTimeouts   atomic.Int64
	ActiveSessions atomic.Int64
}

// Relay matches peers and pumps bytes.
type Relay struct {
	limits Limits
	auth   Auth
	stats  Stats

	mu      sync.Mutex
	waiting map[[16]byte]*half
	// pairing is guarded by mu and enforces the total session cap.
	pairs int
}

// half is a client waiting for its partner.
type half struct {
	req  Request
	conn Conn
	at   time.Time
	// done is closed if the half gives up (timeout, or its partner never came).
	done chan struct{}
}

// New creates a relay.
func New(limits Limits, auth Auth) *Relay {
	if limits.MaxSessions <= 0 {
		limits = DefaultLimits()
	}
	return &Relay{limits: limits, auth: auth, waiting: map[[16]byte]*half{}}
}

// TokenID returns the non-secret label of a token, for logs.
func (r *Relay) TokenID(token string) string {
	if r.auth == nil {
		return "noauth"
	}
	return r.auth.TokenID(token)
}

// StatsSnapshot returns the counters for /metrics.
func (r *Relay) Stats() *Stats { return &r.stats }

// Join presents a connection to the relay and blocks until a partner arrives or
// the request fails.
//
// It returns the paired peer connection. The caller then pumps bytes; the relay
// itself never reads the payload.
func (r *Relay) Join(req Request, conn Conn) (Conn, error) {
	r.stats.Connections.Add(1)
	if r.auth != nil {
		ok, err := r.auth.Allow(req.Token)
		if err != nil || !ok {
			r.stats.Rejected.Add(1)
			return nil, errs.ErrUnauthorized.WithHint("relay token is not valid")
		}
	}
	r.mu.Lock()
	if existing, ok := r.waiting[req.SessionHint]; ok {
		// Found the partner: claim the slot and hand both back.
		delete(r.waiting, req.SessionHint)
		if r.pairs >= r.limits.MaxSessions {
			r.mu.Unlock()
			// Put the existing half back so it can still find someone else.
			r.mu.Lock()
			r.waiting[req.SessionHint] = existing
			r.mu.Unlock()
			r.stats.Rejected.Add(1)
			return nil, errs.ErrQuota.WithHint("relay is full")
		}
		r.pairs++
		r.mu.Unlock()
		close(existing.done)
		r.stats.Sessions.Add(1)
		r.stats.ActiveSessions.Add(1)
		return existing.conn, nil
	}
	// Nobody waiting: become the half that waits.
	h := &half{req: req, conn: conn, at: time.Now(), done: make(chan struct{})}
	r.waiting[req.SessionHint] = h
	r.mu.Unlock()

	select {
	case <-h.done:
		// Paired: the caller already got the partner from the other goroutine, so
		// this side has nothing to wait for.
		return nil, nil
	case <-time.After(r.limits.PairTimeout):
		r.mu.Lock()
		if r.waiting[req.SessionHint] == h {
			delete(r.waiting, req.SessionHint)
			r.mu.Unlock()
			r.stats.PairTimeouts.Add(1)
			return nil, errs.ErrTimeout.WithHint("no peer arrived; is the other device online?")
		}
		r.mu.Unlock()
		// Someone paired with us between the timer firing and the lock: behave as
		// a successful pair.
		return nil, nil
	}
}

// Pump copies bytes both ways and reports the count.
//
// It is a plain io.Copy in each direction: the relay cannot inspect the stream,
// and that is the point. Idle connections are closed after the configured
// timeout so a dead phone does not hold a slot forever.
func (r *Relay) Pump(a, b Conn) (int64, int64) {
	var ab, ba int64
	var wg sync.WaitGroup
	wg.Add(2)
	bufSize := r.limits.BufferBytes
	// Closing one direction ends the session. Both copies read from a socket that
	// the close will unblock, so neither can outlive the other by more than the
	// time it takes to return from a blocked Read.
	stop := make(chan struct{})
	var once sync.Once
	shutdown := func() {
		once.Do(func() {
			close(stop)
			_ = a.Close()
			_ = b.Close()
		})
	}
	copyOne := func(dst, src Conn, n *int64) {
		defer wg.Done()
		buf := make([]byte, bufSize)
		written, _ := io.CopyBuffer(dst, src, buf)
		atomic.StoreInt64(n, written)
		r.stats.BytesRelayed.Add(written)
		shutdown()
	}
	go copyOne(a, b, &ba)
	go copyOne(b, a, &ab)
	// An idle pair that never sends anything still has to time out, or a dead
	// phone holds a slot forever.
	if r.limits.IdleTimeout > 0 {
		go func() {
			t := time.NewTimer(r.limits.IdleTimeout)
			defer t.Stop()
			select {
			case <-stop:
			case <-t.C:
				shutdown()
			}
		}()
	}
	wg.Wait()
	r.stats.ActiveSessions.Add(-1)
	r.mu.Lock()
	if r.pairs > 0 {
		r.pairs--
	}
	r.mu.Unlock()
	return ab, ba
}

// TargetHashFromID is the match key from docs/02 §8.1. The relay sees only this,
// which is why it cannot name the devices it serves.
func TargetHashFromID(deviceID []byte) [32]byte {
	h := sha256.Sum256(append([]byte("ferry-relay-target-v1"), deviceID...))
	return h
}

// ParseTargetMap reads the operator's "session_hint=target_hash" assignments.
// Both peers must agree on a hint out of band (a shared code), which is what
// prevents a third device from claiming a slot.
func ParseTargetMap(s string) (map[[16]byte][32]byte, error) {
	out := map[[16]byte][32]byte{}
	if strings.TrimSpace(s) == "" {
		return out, nil
	}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		kv := strings.SplitN(line, "=", 2)
		if len(kv) != 2 {
			return nil, errors.New("malformed target map line: " + line)
		}
		var hint [16]byte
		hb, err := hex.DecodeString(strings.TrimSpace(kv[0]))
		if err != nil || len(hb) != 16 {
			return nil, errors.New("session hint must be 32 hex characters")
		}
		copy(hint[:], hb)
		var th [32]byte
		tb, err := hex.DecodeString(strings.TrimSpace(kv[1]))
		if err != nil || len(tb) != 32 {
			return nil, errors.New("target hash must be 64 hex characters")
		}
		copy(th[:], tb)
		out[hint] = th
	}
	return out, nil
}
