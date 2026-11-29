package transport

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
)

// Attempt is one way of reaching a peer.
//
// The path selector races attempts instead of trying them in order. A serial
// LAN -> WAN -> relay chain spends the LAN timeout before discovering the LAN is
// blocked, which is the difference between a 200ms transfer and a 9 second one.
type Attempt struct {
	// Kind is what the user sees in `ferry path`.
	Kind proto.PathKind
	// Name is a short label for logs: "lan", "wan", "relay".
	Name string
	// Dial establishes the connection. A nil result without an error is treated
	// as "this path is not applicable", not as a failure.
	Dial func(ctx context.Context) (Session, error)
	// Timeout bounds this attempt specifically. Zero uses the selector default.
	Timeout time.Duration
}

// PathSelector races attempts and keeps the winner.
type PathSelector struct {
	// TotalTimeout bounds the whole race. A WAN attempt that has not answered by
	// then is abandoned in favour of the relay.
	TotalTimeout time.Duration
	// CacheTTL is how long a winning path is reused before re-racing. Re-probing
	// on every transfer would add a round trip to every file.
	CacheTTL time.Duration
	// OnAttempt observes each attempt's outcome, for `ferry path --verbose`.
	OnAttempt func(name string, ok bool, d time.Duration, err error)

	mu    sync.Mutex
	cache map[string]cachedPath
}

type cachedPath struct {
	kind   proto.PathKind
	name   string
	at     time.Time
	rtt    time.Duration
	failed bool
}

// NewPathSelector returns a selector with the defaults from docs/01 FR-NAT.
func NewPathSelector() *PathSelector {
	return &PathSelector{
		TotalTimeout: 8 * time.Second,
		CacheTTL:     5 * time.Minute,
		cache:        map[string]cachedPath{},
	}
}

// Selection is the outcome of a race.
type Selection struct {
	Session Session
	Path    proto.PathKind
	Name    string
	RTT     time.Duration
	// Reused is true when the answer came from the cache.
	Reused bool
	// Log records every attempt in order, for the CLI's --verbose output.
	Log []AttemptLog
}

// AttemptLog is one line of the race.
type AttemptLog struct {
	Name string
	OK   bool
	Took time.Duration
	Err  error
}

// peerKey identifies a peer for caching. It is the device id, so the cache cannot
// be poisoned by a different device claiming the same address.
func peerKey(id proto.DeviceID) string { return string(id[:]) }

// Cached returns a fresh, previously winning path for this peer.
func (s *PathSelector) Cached(id proto.DeviceID) (Selection, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil {
		return Selection{}, false
	}
	c, ok := s.cache[peerKey(id)]
	if !ok || c.failed || time.Since(c.at) > s.CacheTTL {
		return Selection{}, false
	}
	return Selection{Path: c.kind, Name: c.name, RTT: c.rtt, Reused: true}, true
}

// Invalidate drops a cached path, for example after a transfer fails.
func (s *PathSelector) Invalidate(id proto.DeviceID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cache, peerKey(id))
}

// Remember records a path as the winner.
func (s *PathSelector) Remember(id proto.DeviceID, sel Selection) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil {
		s.cache = map[string]cachedPath{}
	}
	s.cache[peerKey(id)] = cachedPath{kind: sel.Path, name: sel.Name, at: time.Now(), rtt: sel.RTT}
}

// Race runs every attempt concurrently and returns the cheapest success.
//
// Ordering matters when several succeed: LAN beats WAN beats relay, because the
// cheapest path is also the fastest and a relay session costs the operator
// bandwidth. The race therefore collects answers rather than returning at the
// first one, but it never tries them serially — that would pay the LAN timeout
// before the relay was even attempted.
func (s *PathSelector) Race(ctx context.Context, id proto.DeviceID, attempts []Attempt) (Selection, error) {
	if len(attempts) == 0 {
		return Selection{}, errs.ErrInternal.WithHint("no paths to try")
	}
	if sel, ok := s.Cached(id); ok {
		return sel, nil
	}
	sorted := append([]Attempt(nil), attempts...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return pathRank(sorted[i].Kind) < pathRank(sorted[j].Kind)
	})

	type result struct {
		idx  int
		sess Session
		took time.Duration
		err  error
	}
	results := make(chan result, len(sorted))
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for i, a := range sorted {
		go func(i int, a Attempt) {
			actx := raceCtx
			if a.Timeout > 0 {
				var c context.CancelFunc
				actx, c = context.WithTimeout(raceCtx, a.Timeout)
				defer c()
			}
			start := time.Now()
			sess, err := a.Dial(actx)
			if err == nil && sess.Conn == nil {
				err = errs.ErrNotFound.WithHint("path not applicable")
			}
			results <- result{idx: i, sess: sess, took: time.Since(start), err: err}
		}(i, a)
	}

	var (
		log      []AttemptLog
		best     *Selection
		bestRank = 1 << 30
		// held keeps the winning session out of the loser cleanup below.
		held Session
	)
	deadline := time.NewTimer(s.TotalTimeout)
	defer deadline.Stop()
	// Wait for every attempt, but never past the budget.
	remaining := len(sorted)
	timedOut := false
	for remaining > 0 && !timedOut {
		var r result
		select {
		case r = <-results:
			remaining--
		case <-deadline.C:
			timedOut = true
			continue
		}
		a := sorted[r.idx]
		entry := AttemptLog{Name: a.Name, OK: r.err == nil, Took: r.took, Err: r.err}
		log = append(log, entry)
		if s.OnAttempt != nil {
			s.OnAttempt(a.Name, entry.OK, r.took, r.err)
		}
		if r.err != nil {
			continue
		}
		rank := pathRank(a.Kind)
		if best != nil && rank >= bestRank {
			// A cheaper path already won; close this connection instead of leaking.
			closeSession(r.sess)
			continue
		}
		if best != nil {
			closeSession(best.Session)
		}
		best = &Selection{Session: r.sess, Path: a.Kind, Name: a.Name, RTT: r.took}
		bestRank = rank
		held = r.sess
	}
	_ = held
	// Collect anything that answered after the decision, closing it. The wait is
	// short: a dial that ignores cancellation has nothing to close and would
	// otherwise hold the caller past its own budget.
	for grace := 0; grace < 20; grace++ {
		select {
		case r := <-results:
			if r.err == nil {
				closeSession(r.sess)
			}
			continue
		case <-time.After(10 * time.Millisecond):
		}
		break
	}
	if best == nil {
		return Selection{Log: log}, errs.ErrTimeout.WithHint("no path to the peer worked")
	}
	best.Log = log
	s.Remember(id, *best)
	return *best, nil
}

// closeSession releases a session if it has a closer.
func closeSession(s Session) {
	if s.Close != nil {
		_ = s.Close()
	}
}

// pathRank orders paths by cost: LAN is free, WAN is cheap, relay costs the
// operator bandwidth.
func pathRank(k proto.PathKind) int {
	switch k {
	case proto.PathLAN:
		return 0
	case proto.PathWAN:
		return 1
	case proto.PathWeb:
		return 2
	case proto.PathRelay:
		return 3
	}
	return 9
}

// ErrForceRelay is returned when a caller demanded the relay and none is
// configured, rather than silently falling back to a direct path the user
// explicitly did not ask for.
var ErrForceRelay = errors.New("relay required but not configured")
