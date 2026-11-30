// Package web serves files to a browser that cannot speak QUIC.
//
// The browser gets HTTPS, a token from a QR code, and chunked PUTs. It is a
// deliberately narrow projection of the wire protocol: enough to move bytes with
// resume, and nothing that would let a browser reach outside the offered files.
package web

import (
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/fs"
	"github.com/sleep/ferry/internal/proto"
	"github.com/zeebo/blake3"
)

// maxChunkBody caps a single PUT. A browser sending more is either confused or
// hostile; either way there is no reason to buffer it.
const maxChunkBody = 8 << 20

// Server serves one Device to browsers.
type Server struct {
	Registry *Registry
	Device   *Device
	// Token is the value the QR code carries.
	Token UploadToken
	// OnComplete is called when a browser finishes a file.
	OnComplete func(entry FileEntry, verified bool)
	// OnChunk is called as data lands, for a CLI progress line.
	OnChunk func(fileID uint32, got, total int64)
	// Binder receives the live host/port once the listener knows them.
	Addr string
}

// Handler builds the mux.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/session", s.handleSession)
	mux.HandleFunc("/api/v1/session/", s.handleSessionScoped)
	mux.HandleFunc("/", s.handleIndex)
	return securityHeaders(mux)
}

// securityHeaders adds a CSP that forbids anything the page does not need.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// The page is one file with inline styles and scripts; no external origins
		// are allowed, so a compromised dependency cannot phone home.
		h.Set("Content-Security-Policy",
			"default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// handleIndex serves the single page.
//
// The page is also served at /j/<token>, which is what the QR code encodes: a
// phone that scans the code must land on a working page, not a 404. The token is
// carried in the path so the client can read it from location.pathname when the
// query string is absent.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p != "/" && !strings.HasPrefix(p, "/index") && !strings.HasPrefix(p, "/j/") {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(indexHTML))
}

type sessionRequest struct {
	Token  string `json:"token"`
	Device string `json:"device"`
}

// handleSession redeems a token.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, errs.ErrFrame.WithHint("use POST"))
		return
	}
	var req sessionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errs.ErrFrame.WithHint("malformed JSON body"))
		return
	}
	// Constant-time compare so a token cannot be guessed byte by byte.
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(s.Token.Value)) != 1 {
		writeErr(w, http.StatusForbidden, errs.ErrUnauthorized.WithHint("invalid token"))
		return
	}
	sess, err := s.Registry.Redeem(req.Token, s.Device)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": hex.EncodeToString(sess.ID[:]),
		"chunk_size": s.Device.ChunkSize,
		"expires_at": sess.ExpiresAt.Unix(),
		"files":      s.fileList(),
	})
}

func (s *Server) fileList() []map[string]any {
	out := make([]map[string]any, 0, len(s.Device.Files))
	for _, f := range s.Device.Files {
		out = append(out, map[string]any{
			"id": f.ID, "name": f.Name, "size": f.Size,
			"hash": hex.EncodeToString(f.Hash[:]),
		})
	}
	return out
}

// handleSessionScoped routes /session/{sid}/...
func (s *Server) handleSessionScoped(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/session/"), "/")
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	sid, err := parseSID(parts[0])
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	sess, err := s.Registry.Get(sid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	switch {
	case parts[1] == "status" && r.Method == http.MethodGet:
		s.handleStatus(w, sess)
	case parts[1] == "complete" && r.Method == http.MethodPost:
		s.handleComplete(w, sess)
	case parts[1] == "file" && len(parts) >= 3 && r.Method == http.MethodGet:
		s.handleDownload(w, r, sess, parts[2])
	case parts[1] == "file" && len(parts) >= 5 && parts[3] == "chunk" && r.Method == http.MethodPut:
		s.handleUpload(w, r, sess, parts[2], parts[4])
	default:
		http.NotFound(w, r)
	}
}

// handleStatus reports per-file progress so the browser can skip what it has.
func (s *Server) handleStatus(w http.ResponseWriter, sess *Session) {
	files := make([]map[string]any, 0, len(sess.Device.Files))
	for _, f := range sess.Device.Files {
		files = append(files, map[string]any{
			"id": f.ID, "next": sess.NextExpected(f.ID),
			"bitmap": sess.Bitmap(f.ID), "done": sess.done,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files})
}

// handleUpload stores one chunk, verifying its hash before it touches disk.
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request, sess *Session, fileIDStr, idxStr string) {
	fileID, err := strconv.ParseUint(fileIDStr, 10, 32)
	if err != nil {
		writeErr(w, http.StatusBadRequest, errs.ErrFrame.WithHint("bad file id"))
		return
	}
	idx, err := strconv.Atoi(idxStr)
	if err != nil || idx < 0 {
		writeErr(w, http.StatusBadRequest, errs.ErrFrame.WithHint("bad chunk index"))
		return
	}
	entry, ok := s.fileByID(uint32(fileID))
	if !ok {
		writeErr(w, http.StatusNotFound, errs.ErrNotFound.WithHint("no such file in this session"))
		return
	}
	// Order is enforced so the part file is always a clean prefix: an out of order
	// chunk would leave a hole that no hash covers.
	if want := sess.NextExpected(uint32(fileID)); idx != want {
		writeJSON(w, http.StatusConflict, map[string]any{"expected": want})
		return
	}
	// And there must be no chunk past the end of the declared file.
	//
	// Order alone is not a bound: a client with a valid token could keep sending
	// index after index and write until the disk fills up, because the size was
	// only checked at complete — after the bytes were already on disk. The token
	// is meant to be shareable, so "holds a valid token" is not the same as
	// "is trusted with the receiver's disk".
	chunkSize := int64(s.Device.ChunkSize)
	if chunkSize <= 0 {
		chunkSize = 1 << 20
	}
	totalChunks := (entry.Size + chunkSize - 1) / chunkSize
	if int64(idx) >= totalChunks {
		writeErr(w, http.StatusRequestEntityTooLarge,
			errs.ErrFrame.WithHint("chunk index is past the end of the file"))
		return
	}
	// Also cap this chunk's length to what is left, so a single request cannot
	// overshoot the file even if the index is legal.
	remaining := entry.Size - int64(idx)*chunkSize
	if remaining > chunkSize {
		remaining = chunkSize
	}
	limit := maxChunkBody
	if remaining < int64(limit) {
		limit = int(remaining) + 1
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)))
	if err != nil {
		writeErr(w, http.StatusBadRequest, errs.ErrDiskIO.Wrap(err))
		return
	}
	if int64(len(body)) > remaining {
		writeErr(w, http.StatusRequestEntityTooLarge,
			errs.ErrFrame.WithHint("chunk is longer than the space left in the file"))
		return
	}
	if len(body) > maxChunkBody {
		writeErr(w, http.StatusRequestEntityTooLarge, errs.ErrFrame.WithHint("chunk too large"))
		return
	}
	// If the browser sent a hash, it must match. A missing header is tolerated
	// because plain fetch cannot compute BLAKE3 cheaply; the whole-file check at
	// complete is the real gate.
	if want := r.Header.Get("X-Ferry-Hash"); want != "" {
		got := blake3.Sum256(body)
		if !strings.EqualFold(want, hex.EncodeToString(got[:])) {
			writeErr(w, http.StatusUnprocessableEntity, errs.ErrChunkCorrupt)
			return
		}
	}
	sess.mu.Lock()
	w0 := sess.writers[uint32(fileID)]
	if w0 == nil {
		nw, err := fs.NewAtomicWriter(s.Device.Root, entry.Rel)
		if err != nil {
			sess.mu.Unlock()
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if sess.writers == nil {
			sess.writers = map[uint32]*fs.AtomicWriter{}
		}
		sess.writers[uint32(fileID)] = nw
		w0 = nw
	}
	sess.mu.Unlock()
	if _, err := w0.Write(body); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	sess.mark(uint32(fileID), idx)
	if s.OnChunk != nil {
		s.OnChunk(uint32(fileID), int64(sess.NextExpected(uint32(fileID)))*int64(s.Device.ChunkSize), entry.Size)
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleDownload serves a file with Range support, which is what makes a browser
// download resumable for free.
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request, sess *Session, fileIDStr string) {
	fileID, err := strconv.ParseUint(fileIDStr, 10, 32)
	if err != nil {
		writeErr(w, http.StatusBadRequest, errs.ErrFrame.WithHint("bad file id"))
		return
	}
	entry, ok := s.fileByID(uint32(fileID))
	if !ok {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.Device.Root, entry.Rel)
	// SafeJoin already ran when the entry was created; re-checking the joined path
	// keeps this handler honest if that ever changes.
	if _, err := fs.SafeJoin(s.Device.Root, entry.Rel); err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, http.StatusNotFound, errs.ErrNotFound.Wrap(err))
		return
	}
	defer f.Close()
	w.Header().Set("Content-Disposition", "attachment; filename="+
		strconv.Quote(entry.Name))
	http.ServeContent(w, r, entry.Name, time.Time{}, f)
}

// handleComplete verifies the whole file and closes the session.
func (s *Server) handleComplete(w http.ResponseWriter, sess *Session) {
	results := make([]map[string]any, 0, len(sess.Device.Files))
	allOK := true
	for _, entry := range sess.Device.Files {
		sess.mu.Lock()
		w0 := sess.writers[entry.ID]
		sess.mu.Unlock()
		if w0 == nil {
			// Nothing arrived for this file: report it rather than pretending.
			results = append(results, map[string]any{"id": entry.ID, "verified": false, "reason": "no data"})
			allOK = false
			continue
		}
		size, err := w0.Size()
		if err != nil || uint64(size) != uint64(entry.Size) {
			results = append(results, map[string]any{"id": entry.ID, "verified": false, "reason": "incomplete"})
			allOK = false
			continue
		}
		sum, err := hashOpenPart(w0)
		if err != nil || sum != entry.Hash {
			results = append(results, map[string]any{"id": entry.ID, "verified": false, "reason": "hash mismatch"})
			allOK = false
			continue
		}
		if err := w0.Commit(); err != nil {
			results = append(results, map[string]any{"id": entry.ID, "verified": false, "reason": err.Error()})
			allOK = false
			continue
		}
		results = append(results, map[string]any{"id": entry.ID, "verified": true})
		if s.OnComplete != nil {
			s.OnComplete(entry, true)
		}
	}
	sess.mu.Lock()
	sess.done = allOK
	// Anything still open failed verification: close it so the part file is
	// removed rather than left as debris from a rejected upload.
	for _, w := range sess.writers {
		_ = w.Close()
	}
	sess.writers = nil
	sess.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"verified": allOK, "files": results})
}

func (s *Server) fileByID(id uint32) (FileEntry, bool) {
	for _, f := range s.Device.Files {
		if f.ID == id {
			return f, true
		}
	}
	return FileEntry{}, false
}

// parseSID reads a 16-byte session id from hex.
func parseSID(s string) (proto.SessionID, error) {
	var id proto.SessionID
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 16 {
		return id, errs.ErrNotFound.WithHint("malformed session id")
	}
	copy(id[:], b)
	return id, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// writeErr renders an error with its wire code, so a browser (and a test) can
// tell a corrupt chunk from a missing session without parsing prose.
func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]any{"code": errs.CodeOf(err).String(), "error": err.Error()})
}

// Listen binds the web port. addr may be ":0" for tests.
func Listen(addr string, s *Server) (net.Listener, string, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, "", errs.ErrDiskIO.Wrap(err)
	}
	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		return nil, "", errs.ErrInternal.Wrap(err)
	}
	// 0.0.0.0 is not an address a phone can reach; advertise the LAN IP instead.
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = lanIPv4()
	}
	return ln, net.JoinHostPort(host, port), nil
}

func lanIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	var fallback string
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipnet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			if v4.IsPrivate() {
				return v4.String()
			}
			if fallback == "" {
				fallback = v4.String()
			}
		}
	}
	if fallback != "" {
		return fallback
	}
	return "127.0.0.1"
}

// hashOpenPart streams the part file through BLAKE3 so the verification covers
// what actually reached disk rather than what the browser claimed to send.
func hashOpenPart(w *fs.AtomicWriter) ([32]byte, error) {
	if _, err := w.Seek(0, io.SeekStart); err != nil {
		return [32]byte{}, errs.ErrDiskIO.Wrap(err)
	}
	h := blake3.New()
	buf := make([]byte, 1<<20)
	if _, err := io.CopyBuffer(h, readerOnly{w}, buf); err != nil {
		return [32]byte{}, errs.ErrDiskIO.Wrap(err)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

// readerOnly hides the writer methods so io.CopyBuffer cannot call Write.
type readerOnly struct{ r io.Reader }

func (r readerOnly) Read(p []byte) (int, error) { return r.r.Read(p) }

var _ = fmt.Sprintf
