package relay

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/sleep/ferry/internal/errs"
)

// StatusReply is the fixed-width line the relay writes once a pair exists: "OK"
// padded to a constant width so a client can read it with one ReadFull. The
// width must be identical on both sides or the client blocks forever.
var StatusReply = []byte("OK" + strings.Repeat(" ", 30))

// joinMagic prefixes the small binary header a client sends before the pump
// starts. It carries no identity: only the token, the pairing hint, and a hash
// the relay cannot reverse.
var joinMagic = []byte("FRLY1")

// joinHeader is token_len(2) + hint(16) + target_hash(32) + token.
// joinHeaderFixed is magic(5) + token_len(2) + hint(16) + target_hash(32).
// It is spelled out rather than computed so a mismatch with WriteJoinHeader is
// visible in one place instead of silently shifting every field.
const joinHeaderFixed = 5 + 2 + 16 + 32

// Server is the relay process.
type Server struct {
	Relay *Relay
	// UDPAddr is where clients connect (default :4435).
	_       struct{}
	UDPAddr string
	// MetricsAddr serves /healthz and /metrics (default :4437).
	MetricsAddr string
	// OnSession logs one line per completed session, aggregate only.
	OnSession func(tokenID string, bytesIn, bytesOut int64, d time.Duration)
	// DebugLog, when set, receives join diagnostics. It exists for tests and for an
	// operator debugging a pairing problem; production leaves it nil.
	DebugLog func(string)
	Stats    Stats
}

// Serve runs both listeners until ctx is cancelled.
func (s *Server) Serve(ctx context.Context) error {
	if s.Relay == nil {
		s.Relay = New(DefaultLimits(), nil)
	}
	ln, err := quic.ListenAddr(s.UDPAddr, relayTLS(), quicConfig())
	if err != nil {
		return errs.ErrDiskIO.Wrap(err)
	}
	defer ln.Close()

	httpSrv := &http.Server{Addr: s.MetricsAddr, Handler: s.metricsHandler(),
		ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = httpSrv.Close()
	}()
	go func() { _ = httpSrv.ListenAndServe() }()

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept(ctx)
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
				continue
			}
		}
		go s.serveConn(ctx, conn)
	}
}

// serveConn reads the join header, pairs, and pumps. It never parses a Ferry
// frame: everything past the header is opaque bytes.
func (s *Server) serveConn(ctx context.Context, conn *quic.Conn) {
	stream, err := conn.AcceptStream(ctx)
	if err != nil {
		_ = conn.CloseWithError(0x10, "no stream")
		return
	}
	req, err := readJoinHeader(stream)
	if err != nil {
		_, _ = stream.Write([]byte("ERR " + errs.CodeOf(err).String()))
		_ = conn.CloseWithError(0x11, "bad join")
		return
	}
	if s.DebugLog != nil {
		// The hint is the only pairing key. Printing it is how an operator (and a
		// test) can see that two clients are not looking for each other.
		s.DebugLog(fmt.Sprintf("join hint=%x token=%s", req.SessionHint, req.Token[:min(4, len(req.Token))]))
	}
	pc := &quicConn{stream: stream, conn: conn, addr: conn.RemoteAddr().String()}
	peer, err := s.Relay.Join(req, pc)
	// Whatever happens next, this connection's per-token slot is returned when it
	// ends. Join took it before any pairing was attempted.
	token := req.Token
	defer s.Relay.ReleaseTokenSlot(token)
	if err != nil {
		// Tell the client why in one short line, then close. It is not a frame:
		// the relay has no framing of its own.
		msg := "ERR " + errs.CodeOf(err).String()
		_, _ = pc.Write([]byte(fmt.Sprintf("%-32s", msg)))
		_ = conn.CloseWithError(0x12, "join failed")
		return
	}
	if peer == nil {
		// This side was the waiter: the partner that arrived owns the pump, so this
		// goroutine has nothing to copy. Its slot was counted in Join and will never
		// be released by a Pump that does not run here, so hand it back now.
		s.Relay.ReleasePairSlot()
		// Tell the client the pairing succeeded and then stay alive on the
		// connection.
		//
		// Returning immediately would drop the last reference to the QUIC
		// connection in this goroutine; the pump runs in another goroutine and
		// closes both ends when it finishes. Blocking here keeps this side's
		// resources owned for exactly as long as the session lasts, which is what
		// the pump expects.
		// The partner that triggered the pairing owns the pump and will close both
		// streams when it finishes. This side only has to report success and then
		// stay out of the way.
		//
		// Ordering matters: the pump may already be copying, and our status write
		// must not race with its reads. Writing before waiting is fine because the
		// two directions are independent QUIC streams logically, but the write can
		// fail if the pump already closed the connection, which is not an error.
		_, _ = pc.Write(StatusReply)
		<-conn.Context().Done()
		return
	}
	_, _ = pc.Write(StatusReply)
	start := time.Now()
	bytesOut, bytesIn := s.Relay.Pump(pc, peer)
	if s.OnSession != nil {
		s.OnSession(s.Relay.TokenID(req.Token), bytesIn, bytesOut, time.Since(start))
	}
}

// quicConn adapts a QUIC stream to the relay's Conn interface.
type quicConn struct {
	stream *quic.Stream
	conn   *quic.Conn
	addr   string
	wmu    sync.Mutex
}

func (c *quicConn) Read(p []byte) (int, error) { return c.stream.Read(p) }

func (c *quicConn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.stream.Write(p)
}

func (c *quicConn) Close() error { return c.stream.Close() }

func (c *quicConn) RemoteAddr() string { return c.addr }

// readJoinHeader parses the fixed prefix plus the token.
func readJoinHeader(r io.Reader) (Request, error) {
	var fixed [joinHeaderFixed]byte
	if _, err := io.ReadFull(r, fixed[:]); err != nil {
		return Request{}, errs.ErrFrame.Wrap(err)
	}
	if string(fixed[:5]) != string(joinMagic) {
		return Request{}, errs.ErrFrame.WithHint("not a relay join")
	}
	n := int(fixed[5])<<8 | int(fixed[6])
	if n <= 0 || n > 512 {
		return Request{}, errs.ErrFrame.WithHint("bad token length")
	}
	var req Request
	copy(req.SessionHint[:], fixed[7:23])
	copy(req.TargetHash[:], fixed[23:joinHeaderFixed])
	tok := make([]byte, n)
	if _, err := io.ReadFull(r, tok); err != nil {
		return Request{}, errs.ErrFrame.Wrap(err)
	}
	req.Token = string(tok)
	return req, nil
}

// WriteJoinHeader is what a client sends. Exported so the client and the tests
// write exactly what the server reads.
func WriteJoinHeader(w io.Writer, req Request) error {
	h := make([]byte, 0, joinHeaderFixed+len(req.Token))
	h = append(h, joinMagic...)
	h = append(h, byte(len(req.Token)>>8), byte(len(req.Token)))
	h = append(h, req.SessionHint[:]...)
	h = append(h, req.TargetHash[:]...)
	h = append(h, req.Token...)
	_, err := w.Write(h)
	return err
}

// relayTLS uses a self-signed certificate: clients do not verify the relay's
// identity, because the relay is authenticated by the token and the payload by
// the peers' own keys.
func relayTLS() *tls.Config {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return &tls.Config{MinVersion: tls.VersionTLS13}
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "ferry-relay"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return &tls.Config{MinVersion: tls.VersionTLS13}
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{"ferry-relay/1"},
	}
}

func quicConfig() *quic.Config {
	return &quic.Config{
		MaxIdleTimeout:        5 * time.Minute,
		HandshakeIdleTimeout:  10 * time.Second,
		MaxIncomingStreams:    4,
		MaxIncomingUniStreams: 0,
		KeepAlivePeriod:       20 * time.Second,
	}
}

// metricsHandler serves the two undocumented-endpoint paths an operator needs:
// a health check and a Prometheus text body.
func (s *Server) metricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		st := s.Relay.Stats()
		for _, m := range []struct {
			name string
			v    int64
		}{
			{"ferry_relay_connections_total", st.Connections.Load()},
			{"ferry_relay_rejected_total", st.Rejected.Load()},
			{"ferry_relay_sessions_total", st.Sessions.Load()},
			{"ferry_relay_pair_timeouts_total", st.PairTimeouts.Load()},
			{"ferry_relay_bytes_relayed_total", st.BytesRelayed.Load()},
			{"ferry_relay_active_sessions", st.ActiveSessions.Load()},
		} {
			fmt.Fprintf(w, "# TYPE %s counter\n%s %d\n", m.name, m.name, m.v)
		}
	})
	return mux
}

// Healthcheck is the relay's own liveness probe, used by the container
// healthcheck so the image needs no curl.
func Healthcheck(addr string) error {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return errs.ErrTimeout.Wrap(err)
	}
	defer c.Close()
	req := "GET /healthz HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"
	if _, err := c.Write([]byte(req)); err != nil {
		return errs.ErrTimeout.Wrap(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 256)
	n, err := c.Read(buf)
	if err != nil {
		return errs.ErrTimeout.Wrap(err)
	}
	if !strings.Contains(string(buf[:n]), "200") {
		return errs.ErrRelayDown.WithHint("relay did not answer ok")
	}
	return nil
}

// EnvTokenSecret reads the operator secret from the environment.
func EnvTokenSecret() []byte {
	if s := os.Getenv("FERRY_RELAY_SECRET"); s != "" {
		return []byte(s)
	}
	return nil
}

// EnvInt reads an int with a default.
func EnvInt(name string, def int) int {
	if s := os.Getenv(name); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			return n
		}
	}
	return def
}

// listenForTest and serveLoop are the two halves of Serve split apart so tests
// can learn the bound port before clients connect.
func listenForTest(addr string) (*quic.Listener, error) {
	return quic.ListenAddr(addr, relayTLS(), quicConfig())
}

// serveLoop accepts connections until ctx ends.
func (s *Server) serveLoop(ctx context.Context, ln *quic.Listener) {
	defer ln.Close()
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept(ctx)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				continue
			}
		}
		go s.serveConn(ctx, conn)
	}
}

// ListenForTest exposes the QUIC listener so a caller (or a test) can learn the
// bound port before anyone dials it. Production uses Serve, which binds and
// accepts in one call.
func ListenForTest(addr string, r *Relay) (*quic.Listener, error) {
	return quic.ListenAddr(addr, relayTLS(), quicConfig())
}

// ServeLoop accepts connections on an already-bound listener until ctx ends.
func (s *Server) ServeLoop(ctx context.Context, ln *quic.Listener) { s.serveLoop(ctx, ln) }
