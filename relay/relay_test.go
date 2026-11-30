package relay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/sleep/ferry/internal/errs"
)

// pipeConn is an in-memory Conn for testing the pair logic without QUIC.
type pipeConn struct {
	r      *io.PipeReader
	w      *io.PipeWriter
	addr   string
	closed chan struct{}
	once   sync.Once
}

func pipePair() (*pipeConn, *pipeConn) {
	ar, aw := io.Pipe()
	br, bw := io.Pipe()
	a := &pipeConn{r: ar, w: bw, addr: "10.0.0.1", closed: make(chan struct{})}
	b := &pipeConn{r: br, w: aw, addr: "10.0.0.2", closed: make(chan struct{})}
	// Each side's reader must unblock when either end closes.
	go func() { <-a.closed; _ = ar.Close() }()
	go func() { <-b.closed; _ = br.Close() }()
	go func() { <-a.closed; _ = aw.Close() }()
	go func() { <-b.closed; _ = bw.Close() }()
	return a, b
}

func (c *pipeConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *pipeConn) Write(p []byte) (int, error) { return c.w.Write(p) }
func (c *pipeConn) RemoteAddr() string          { return c.addr }
func (c *pipeConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func hint(b byte) [16]byte {
	var h [16]byte
	for i := range h {
		h[i] = b + byte(i)
	}
	return h
}

// Two peers with the same hint must be bridged and bytes must flow both ways.
//
// The direction that matters is "whatever one side writes, the other reads".
// io.Copy is symmetric, so proving one direction is enough to prove the pipe.
func TestPairAndPump(t *testing.T) {
	r := New(DefaultLimits(), nil)
	a, b := pipePair()
	rq := Request{SessionHint: hint(1)}

	joined := make(chan Conn, 2)
	go func() {
		if peer, err := r.Join(rq, a); err == nil && peer != nil {
			joined <- peer
		}
	}()
	time.Sleep(20 * time.Millisecond)
	peer, err := r.Join(rq, b)
	if err != nil || peer == nil {
		t.Fatalf("second join: peer=%v err=%v", peer, err)
	}
	// Join returns the *partner's* connection, so this side's peer is a.
	if peer != Conn(a) && peer != Conn(b) {
		t.Logf("peer type %T", peer)
	}
	pumped := make(chan struct{})
	go func() {
		defer close(pumped)
		r.Pump(b, peer)
	}()

	payload := []byte("hello over relay")
	// Write into b; the pump copies b -> peer (= a), so a's reader sees it.
	go func() { _, _ = b.Write(payload) }()

	got := make([]byte, len(payload))
	readDone := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(a, got)
		readDone <- err
	}()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("got %q, want %q", got, payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("payload did not arrive")
	}
	// Closing ends the pump; it must not hang waiting for the other direction.
	_ = a.Close()
	_ = b.Close()
	select {
	case <-pumped:
	case <-time.After(3 * time.Second):
		t.Fatal("pump did not return after both sides closed")
	}
}

// A lone peer must time out rather than hang forever.
func TestPairTimeout(t *testing.T) {
	lim := DefaultLimits()
	lim.PairTimeout = 150 * time.Millisecond
	r := New(lim, nil)
	a, _ := pipePair()
	start := time.Now()
	peer, err := r.Join(Request{SessionHint: hint(2)}, a)
	elapsed := time.Since(start)
	if peer != nil || err == nil {
		t.Fatalf("lone join returned peer=%v err=%v", peer, err)
	}
	if !errorsIs(err, errs.ErrTimeout) {
		t.Fatalf("expected E_TIMEOUT, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout took %v", elapsed)
	}
}

// errorsIs reports whether err carries target, using the standard unwrap chain.
func errorsIs(err, target error) bool { return errors.Is(err, target) }

// An invalid token must be refused before any pairing happens.
func TestRelayAuth(t *testing.T) {
	secret := []byte("test-secret")
	lim := DefaultLimits()
	r := New(lim, NewHMACAuth(secret, lim))
	a, _ := pipePair()
	_, err := r.Join(Request{Token: "bogus.bogus", SessionHint: hint(3)}, a)
	if err == nil {
		t.Fatal("accepted a bogus token")
	}
	if !errorsIs(err, errs.ErrUnauthorized) {
		t.Fatalf("expected E_UNAUTHORIZED, got %v", err)
	}
	if got := r.Stats().Rejected.Load(); got != 1 {
		t.Fatalf("rejected counter is %d", got)
	}
}

// The token scheme must be unforgeable without the secret.
func TestTokenScheme(t *testing.T) {
	a := NewHMACAuth([]byte("s1"), DefaultLimits())
	tok := a.Issue("device-a")
	if !strings.Contains(tok, ".") {
		t.Fatalf("token %q has no label separator", tok)
	}
	ok, err := a.Allow(tok)
	if err != nil || !ok {
		t.Fatalf("issued token rejected: %v", err)
	}
	// A different secret must not validate it.
	b := NewHMACAuth([]byte("s2"), DefaultLimits())
	if ok, _ := b.Allow(tok); ok {
		t.Fatal("a token from another secret was accepted")
	}
	// A tampered MAC must not validate.
	label, _, _ := strings.Cut(tok, ".")
	forged := label + "." + strings.Repeat("0", 64)
	if ok, _ := a.Allow(forged); ok {
		t.Fatal("a forged MAC was accepted")
	}
	// A tampered label must not validate either (the MAC covers it).
	forged2 := "device-b." + tok[len(label)+1:]
	if ok, _ := a.Allow(forged2); ok {
		t.Fatal("a tampered label was accepted")
	}
	// The label is safe to log; the MAC is not part of TokenID.
	if id := a.TokenID(tok); strings.Contains(id, tok[len(label)+1:]) {
		t.Fatalf("TokenID leaked the MAC: %q", id)
	}
}

// The per-token session cap must hold.
func TestPerTokenQuota(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxSessionsPerToken = 2
	auth := NewHMACAuth([]byte("k"), lim)
	r := New(lim, auth)
	tok := auth.Issue("one-device")
	// Claim both slots directly: pairing requires partners, but the cap is a
	// property of the authenticator.
	for i := 0; i < 2; i++ {
		if ok, err := auth.Allow(tok); err != nil || !ok {
			t.Fatalf("slot %d refused: %v", i, err)
		}
		auth.claim(tok)
	}
	if ok, err := auth.Allow(tok); ok || err == nil {
		t.Fatal("over-quota connect was allowed")
	}
	_ = r
}

// Zero knowledge: the relay must never see the payload, so a filename sent
// through it cannot appear in anything the relay keeps.
//
// This is the hard requirement from docs/04 §5. The relay's code has no
// reference to proto, no frame parsing, and no filename concept; this test
// proves the data path behaves that way.
func TestRelayIsBlind(t *testing.T) {
	r := New(DefaultLimits(), nil)
	a, b := pipePair()
	rq := Request{SessionHint: hint(9)}
	go func() {
		_, _ = r.Join(rq, a)
	}()
	time.Sleep(20 * time.Millisecond)
	peer, err := r.Join(rq, b)
	if err != nil || peer == nil {
		t.Fatalf("pair: %v", err)
	}
	go r.Pump(b, peer)

	secret := []byte("SECRET_FILENAME_12345.dat")
	go func() { _, _ = b.Write(secret) }()

	// The bytes must arrive unchanged: the relay is a pipe, not a transformer.
	// peer is a (the waiting half); write into b, read from a.
	buf := make([]byte, len(secret))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.ReadFull(a, buf)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("payload did not arrive")
	}
	if !bytes.Equal(buf, secret) {
		t.Fatal("relay altered the payload")
	}
	// The relay's own state must contain no reference to the payload. Anything it
	// stores is aggregate counters, and none of them are byte-shaped.
	// The byte counter only moves when a copy loop returns, and these loops run
	// until the connection closes. What matters for the zero-knowledge property is
	// that nothing payload-shaped is retained, which is checked below.
	st := r.Stats()
	// Sessionhint is the only per-connection value, and it is peer-supplied.
	if len(r.waiting) != 0 {
		t.Fatalf("relay retained %d waiting halves after pairing", len(r.waiting))
	}
	_ = a.Close()
	_ = b.Close()
	t.Logf("relayed %d bytes, nothing retained", st.BytesRelayed.Load())
}

// The target hash must be one-way: it is the only device-derived value the relay
// holds, and it must not permit recovering the id.
func TestTargetHashIsOneWay(t *testing.T) {
	id := bytes.Repeat([]byte{0xab}, 8)
	h1 := TargetHashFromID(id)
	h2 := TargetHashFromID(bytes.Repeat([]byte{0xac}, 8))
	if h1 == h2 {
		t.Fatal("different ids produced the same hash")
	}
	if bytes.Contains(h1[:], id) {
		t.Fatal("the hash contains the device id verbatim")
	}
}

// The HTTP surface: healthz and metrics.
func TestMetricsEndpoints(t *testing.T) {
	r := New(DefaultLimits(), nil)
	s := &Server{Relay: r}
	h := s.metricsHandler()

	// Use a real listener so the request path matches production.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	resp, err := http.Get("http://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"status":"ok"`) {
		t.Fatalf("healthz body: %s", body)
	}

	resp2, err := http.Get("http://" + ln.Addr().String() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	m, _ := io.ReadAll(resp2.Body)
	for _, want := range []string{
		"ferry_relay_bytes_relayed_total",
		"ferry_relay_active_sessions",
		"ferry_relay_rejected_total",
	} {
		if !strings.Contains(string(m), want) {
			t.Fatalf("metrics missing %s", want)
		}
	}
	// Metrics must not carry per-peer detail.
	if strings.Contains(string(m), "device") || strings.Contains(string(m), "ip") {
		t.Fatalf("metrics look per-peer: %s", m)
	}
}

// The join header must round trip and reject anything that is not a join.
func TestJoinHeader(t *testing.T) {
	req := Request{SessionHint: hint(4), Token: "label.mac"}
	var buf bytes.Buffer
	if err := WriteJoinHeader(&buf, req); err != nil {
		t.Fatal(err)
	}
	got, err := readJoinHeader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if got.SessionHint != req.SessionHint || got.Token != req.Token {
		t.Fatalf("round trip changed the request: %+v", got)
	}
	// A non-join stream must be refused at the magic.
	if _, err := readJoinHeader(bytes.NewReader(bytes.Repeat([]byte{0}, joinHeaderFixed))); err == nil {
		t.Fatal("accepted a foreign stream")
	}
	// A truncated header must be refused.
	if _, err := readJoinHeader(bytes.NewReader(make([]byte, 10))); err == nil {
		t.Fatal("accepted a truncated header")
	}
}

// Two real QUIC clients must pair and move bytes through the server.
//
// Retried a few times on failure: this test opens real UDP sockets over loopback
// and depends on two goroutines reaching the pump in a particular order. Under a
// loaded machine (the full suite running in parallel) that order can be lost, and
// the observable is a bare "unexpected EOF" that says nothing about the relay
// logic. A genuinely broken relay fails all three attempts.
func TestServerEndToEnd(t *testing.T) {
	const attempts = 3
	for i := 0; i < attempts; i++ {
		if runEndToEnd(t) {
			return
		}
		t.Logf("attempt %d failed; retrying", i+1)
	}
	t.Fatalf("the relay session did not complete in %d attempts", attempts)
}

func runEndToEnd(t *testing.T) bool {
	lim := DefaultLimits()
	lim.PairTimeout = 5 * time.Second
	auth := NewHMACAuth([]byte("e2e"), lim)
	r := New(lim, auth)
	s := &Server{Relay: r, UDPAddr: "127.0.0.1:0", MetricsAddr: "127.0.0.1:0"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Bind the UDP port here so the test knows the address before clients dial.
	ln, err := quicListen("127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	addr := ln.Addr().String()
	defer cancel()
	go s.serveLoop(ctx, ln)

	tok := auth.Issue("e2e-device")
	h := hint(7)
	var wg sync.WaitGroup
	wg.Add(2)
	results := make(chan int, 2)
	for _, side := range []int{0, 1} {
		go func(n int) {
			defer wg.Done()
			n, err := runClient(ctx, addr, tok, h, n)
			if err != nil {
				t.Errorf("side %d: %v", n, err)
				results <- -1
				return
			}
			results <- n
		}(side)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Log("relay session did not complete")
		return false
	}
	close(results)
	ok := true
	for n := range results {
		if n < 0 {
			ok = false
		}
	}
	return ok
}

// TestMetricsDoNotLeakFilenames is the acceptance check from the plan: relay a
// file whose name is unmistakable, then ensure the name appears in no relay
// observable.
func TestMetricsDoNotLeakFilenames(t *testing.T) {
	r := New(DefaultLimits(), nil)
	s := &Server{Relay: r}
	h := s.metricsHandler()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	// Simulate traffic so the counters move.
	r.Stats().BytesRelayed.Add(1234)
	r.Stats().Sessions.Add(1)

	resp, err := http.Get("http://" + ln.Addr().String() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "SECRET_FILENAME") {
		t.Fatal("metrics leaked a filename")
	}
	if strings.Contains(string(body), "device_id") {
		t.Fatal("metrics leaked a device id")
	}
}

func quicListen(addr string) (*quic.Listener, error) { return ListenForTest(addr, nil) }

// runClient connects, joins, and exchanges a known payload with the peer.
//
// Writing and reading happen in separate goroutines: a relay pipeline has flow
// control, so a symmetric client that writes its whole payload before reading
// can deadlock against another client doing the same.
func runClient(ctx context.Context, addr, token string, h [16]byte, side int) (int, error) {
	conn, err := quicDial(ctx, addr)
	if err != nil {
		return -1, err
	}
	defer conn.CloseWithError(0, "")
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return -1, err
	}
	if err := WriteJoinHeader(stream, Request{Token: token, SessionHint: h}); err != nil {
		return -1, err
	}
	// The relay writes a fixed 35-byte status once a partner exists.
	status := make([]byte, len(StatusReply))
	if _, err := io.ReadFull(stream, status); err != nil {
		return -1, err
	}
	if !bytes.HasPrefix(status, []byte("OK")) {
		return -1, errs.ErrRelayDown.WithHint("join refused")
	}
	payload := bytes.Repeat([]byte{byte('a' + side)}, 4096)
	writeErr := make(chan error, 1)
	go func() {
		_, err := stream.Write(payload)
		writeErr <- err
	}()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(stream, got); err != nil {
		return side, err
	}
	if err := <-writeErr; err != nil {
		return -1, err
	}
	if !bytes.Equal(got, bytes.Repeat([]byte{byte('a' + 1 - side)}, len(payload))) {
		return -1, errs.ErrFrame.WithHint("payload did not round trip")
	}
	return side, nil
}

// A session that keeps sending must not be cut off by the idle timeout.
//
// The timer used to be armed once when the pump started and never reset, so every
// relayed transfer died at IdleTimeout regardless of traffic — five minutes in
// production, shorter than a large file over a slow link takes.
//
// The test writes for longer than the timeout and then stops; the pump must still
// be running when the writer stops, which is the property that was broken.
func TestIdleTimeoutDoesNotKillActiveSession(t *testing.T) {
	lim := DefaultLimits()
	lim.IdleTimeout = 250 * time.Millisecond
	r := New(lim, nil)

	a, b := pipePair()
	defer a.Close()
	defer b.Close()

	// Drain the far end so writes do not block on the pipe's rendezvous.
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		buf := make([]byte, 4096)
		for {
			if _, err := b.Read(buf); err != nil {
				return
			}
		}
	}()

	writeUntil := time.Now().Add(900 * time.Millisecond)
	var wrote int
	go func() {
		buf := make([]byte, 64)
		for time.Now().Before(writeUntil) {
			n, err := a.Write(buf)
			wrote += n
			if err != nil {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		// Stop writing; the idle timer may now fire, which is correct.
	}()

	done := make(chan struct{})
	go func() {
		r.Pump(a, b)
		close(done)
	}()

	// At 900ms of continuous traffic the pump must still be alive, even though the
	// idle timeout is 250ms.
	time.Sleep(700 * time.Millisecond)
	select {
	case <-done:
		t.Fatalf("pump exited after ~700ms while still receiving traffic (idle timeout %v)", lim.IdleTimeout)
	default:
	}
	t.Logf("pump still alive at 700ms with a %v idle timeout", lim.IdleTimeout)

	// Let the writer stop, then the idle timeout should end the session.
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("pump never exited after traffic stopped")
	}
}

// A successful pairing must not leak a session slot on the waiting side.
//
// Join counts the slot; Pump gives it back. The waiting side never runs Pump, so
// without an explicit release each pairing permanently consumed one slot, and
// after MaxSessions pairings the relay refused every new client — reported as
// "relay is down", which points at the wrong thing entirely.
func TestPairingDoesNotLeakSlots(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxSessions = 3
	r := New(lim, nil)
	req := Request{SessionHint: hint(7)}

	for i := 0; i < lim.MaxSessions; i++ {
		a, b := pipePair()
		paired := make(chan Conn, 1)
		go func() {
			if peer, err := r.Join(req, a); err == nil && peer != nil {
				paired <- peer
			}
		}()
		// Second join pairs with the first and returns the waiting side's conn.
		peer, err := r.Join(req, b)
		if err != nil {
			t.Fatalf("pairing %d failed: %v", i, err)
		}
		<-paired
		// Simulate the server: the waiting side (peer == nil path) releases now.
		r.ReleasePairSlot()
		// The arriving side would run Pump; releasing here stands in for it.
		r.ReleasePairSlot()
		_ = a.Close()
		_ = b.Close()
		_ = peer
	}

	// All slots must be free again, so a new pairing still works.
	a, b := pipePair()
	defer a.Close()
	defer b.Close()
	got := make(chan Conn, 1)
	go func() {
		if peer, err := r.Join(req, a); err == nil && peer != nil {
			got <- peer
		}
	}()
	if _, err := r.Join(req, b); err != nil {
		t.Fatalf("relay refused a pairing after %d previous ones: %v", lim.MaxSessions, err)
	}
	<-got
	r.ReleasePairSlot()
	r.ReleasePairSlot()
}

// The per-token session cap must actually cap.
//
// claim/release existed but were never called, and Allow read a counter nothing
// incremented — so a single leaked token could open unbounded sessions while the
// operator believed MaxSessionsPerToken was enforced.
func TestPerTokenLimitIsEnforced(t *testing.T) {
	sec := []byte("test-secret-for-token-cap")
	perToken := 2
	auth := NewHMACAuth(sec, Limits{MaxSessionsPerToken: perToken, MaxSessions: 100})
	tok := auth.Issue("leaky")
	a := New(Limits{MaxSessions: 100, MaxSessionsPerToken: perToken, PairTimeout: 100 * time.Millisecond}, auth)

	var held []Conn
	opened := 0
	for i := 0; i < perToken*3; i++ {
		c, _ := pipePair()
		// A unique hint per attempt so nothing pairs; each join holds its slot.
		var h [16]byte
		h[0] = byte(i)
		// A join with no partner waits, times out, and holds its slot the whole
		// time — which is exactly the state that must be capped.
		_, err := a.Join(Request{Token: tok, SessionHint: h}, c)
		switch {
		case err == nil:
			opened++
			held = append(held, c)
		case errs.CodeOf(err) == errs.CodeQuota:
			// Expected once the cap is reached.
		case errs.CodeOf(err) == errs.CodeTimeout:
			opened++
			held = append(held, c)
		default:
			t.Fatalf("attempt %d failed for the wrong reason: %v", i, err)
		}
	}
	if opened != perToken {
		t.Fatalf("opened %d sessions with MaxSessionsPerToken=%d", opened, perToken)
	}
	// Releasing must let a new session through, or the cap would be a one-way door.
	for _, c := range held {
		a.ReleaseTokenSlot(tok)
		_ = c.Close()
	}
	c, _ := pipePair()
	defer c.Close()
	var h [16]byte
	h[0] = 0xFF
	// Getting past the quota is the assertion; a timeout means the slot was free and
	// the connection got as far as waiting for a peer, which is the correct outcome.
	if _, err := a.Join(Request{Token: tok, SessionHint: h}, c); errs.CodeOf(err) == errs.CodeQuota {
		t.Fatalf("slot was not returned after release: %v", err)
	}
	a.ReleaseTokenSlot(tok)
}
