package web

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/zeebo/blake3"
)

// fixture builds a device with one file of the given size and returns the server.
func fixture(t *testing.T, size int) (*Server, *httptest.Server, string) {
	t.Helper()
	root := t.TempDir()
	// The writer root must exist; AtomicWriter refuses to create it.
	content := make([]byte, size)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	// The file is written through the API, so the source is only the hash.
	reg := NewRegistry()
	tok, err := reg.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	dev := &Device{
		Name: "test", Root: root, ChunkSize: 64 << 10,
		Files: []FileEntry{{
			ID: 1, Name: "payload.bin", Size: int64(size),
			Hash: blake3.Sum256(content), Rel: "payload.bin",
		}},
	}
	s := &Server{Registry: reg, Device: dev, Token: tok}
	ts := httptest.NewServer(s.Handler())
	// Close the server first, then release every session: t.TempDir's cleanup runs
	// in LIFO order, so registering the release after ts.Close would run it first
	// while a handler could still be writing.
	t.Cleanup(ts.Close)
	t.Cleanup(func() {
		// A session left open keeps an AtomicWriter holding a .ferry-part handle,
		// and Windows refuses to delete a directory containing an open file. The
		// symptom is a TempDir RemoveAll error in whichever test happened to leave
		// one behind, which points at the wrong file entirely.
		reg.ReleaseAll()
	})
	return s, ts, tok.Value
}

func postJSON(t *testing.T, url string, body any) (*http.Response, map[string]any) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(raw, &out)
	return resp, out
}

// redeem exchanges the fixture token for a session id.
func redeem(t *testing.T, base, token string) (string, map[string]any) {
	t.Helper()
	resp, out := postJSON(t, base+"/api/v1/session", map[string]string{"token": token, "device": "test"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("session: %d %v", resp.StatusCode, out)
	}
	sid, _ := out["session_id"].(string)
	if sid == "" {
		t.Fatal("no session id")
	}
	return sid, out
}

// putChunk uploads one chunk and returns the status.
func putChunk(t *testing.T, base, sid string, fid uint32, idx int, body []byte, hash string) int {
	t.Helper()
	url := base + "/api/v1/session/" + sid + "/file/1/chunk/" + itoa(idx)
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if hash != "" {
		req.Header.Set("X-Ferry-Hash", hash)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// The happy path: token, chunks, complete, file on disk identical to the source.
func TestUploadHappyPath(t *testing.T) {
	const size = 200 << 10
	s, ts, token := fixture(t, size)
	sid, meta := redeem(t, ts.URL, token)
	chunkSize := int(meta["chunk_size"].(float64))

	// Recover the content from the hash by writing the same bytes twice: the
	// fixture hashed random bytes it did not keep, so rebuild from a fresh source.
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i * 7 % 251)
	}
	s.Device.Files[0].Hash = blake3.Sum256(content)

	for idx, off := 0, 0; off < size; idx, off = idx+1, off+chunkSize {
		end := off + chunkSize
		if end > size {
			end = size
		}
		if code := putChunk(t, ts.URL, sid, 1, idx, content[off:end], ""); code != http.StatusNoContent {
			t.Fatalf("chunk %d: %d", idx, code)
		}
	}
	resp, out := postJSON(t, ts.URL+"/api/v1/session/"+sid+"/complete", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("complete: %d %v", resp.StatusCode, out)
	}
	if v, _ := out["verified"].(bool); !v {
		t.Fatalf("not verified: %v", out)
	}
	got, err := os.ReadFile(filepath.Join(s.Device.Root, "payload.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatal("bytes on disk differ from what was uploaded")
	}
	// No part file may survive.
	if _, err := os.Stat(filepath.Join(s.Device.Root, "payload.bin.ferry-part")); !os.IsNotExist(err) {
		t.Fatal("part file survived")
	}
}

// A token is single use: the second redemption fails, which is what limits the
// damage from a photographed QR code.
func TestTokenSingleUse(t *testing.T) {
	_, ts, token := fixture(t, 1024)
	redeem(t, ts.URL, token)
	resp, out := postJSON(t, ts.URL+"/api/v1/session", map[string]string{"token": token})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("second redemption returned %d", resp.StatusCode)
	}
	if errs.CodeOf(nil) == 0 && out["error"] == nil {
		t.Fatal("no error reported")
	}
	if !strings.Contains(out["error"].(string), "already been used") {
		t.Fatalf("unhelpful message: %v", out["error"])
	}
}

// An expired token must be refused even if it was never used.
func TestTokenExpiry(t *testing.T) {
	reg := NewRegistry()
	base := time.Now()
	reg.now = func() time.Time { return base }
	tok, err := reg.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	reg.now = func() time.Time { return base.Add(TokenTTL + time.Second) }
	if _, err := reg.Redeem(tok.Value, &Device{}); err == nil {
		t.Fatal("expired token was accepted")
	}
}

// A wrong token must be rejected with 403, not 500 or 404.
func TestWrongTokenRejected(t *testing.T) {
	_, ts, _ := fixture(t, 1024)
	resp, _ := postJSON(t, ts.URL+"/api/v1/session", map[string]string{"token": "nope"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("got %d", resp.StatusCode)
	}
}

// Chunks must arrive in order; an out of order chunk gets 409 with the expected
// index so the client can resync.
func TestChunkOrderEnforced(t *testing.T) {
	_, ts, token := fixture(t, 200<<10)
	sid, _ := redeem(t, ts.URL, token)
	body := make([]byte, 64<<10)
	code := putChunk(t, ts.URL, sid, 1, 3, body, "")
	if code != http.StatusConflict {
		t.Fatalf("out of order chunk returned %d", code)
	}
	// The correct one is accepted.
	if code := putChunk(t, ts.URL, sid, 1, 0, body, ""); code != http.StatusNoContent {
		t.Fatalf("first chunk returned %d", code)
	}
}

// A chunk whose declared hash does not match must be refused and not stored.
func TestChunkHashMismatch(t *testing.T) {
	_, ts, token := fixture(t, 200<<10)
	sid, _ := redeem(t, ts.URL, token)
	body := make([]byte, 64<<10)
	bad := blake3.Sum256([]byte("other"))
	code := putChunk(t, ts.URL, sid, 1, 0, body, hex.EncodeToString(bad[:]))
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("got %d", code)
	}
	// Nothing landed, so the first chunk is still expected.
	resp, err := http.Get(ts.URL + "/api/v1/session/" + sid + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	files := out["files"].([]any)
	first := files[0].(map[string]any)
	if next, _ := first["next"].(float64); next != 0 {
		t.Fatalf("a rejected chunk advanced the cursor to %v", next)
	}
}

// A truncated upload must not be published: complete reports the shortfall.
func TestIncompleteNotPublished(t *testing.T) {
	_, ts, token := fixture(t, 200<<10)
	sid, _ := redeem(t, ts.URL, token)
	body := make([]byte, 64<<10)
	if code := putChunk(t, ts.URL, sid, 1, 0, body, ""); code != http.StatusNoContent {
		t.Fatalf("chunk: %d", code)
	}
	resp, out := postJSON(t, ts.URL+"/api/v1/session/"+sid+"/complete", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("complete: %d", resp.StatusCode)
	}
	if v, _ := out["verified"].(bool); v {
		t.Fatal("an incomplete file was reported verified")
	}
}

// Security headers must be present on every response including the page.
func TestSecurityHeaders(t *testing.T) {
	_, ts, _ := fixture(t, 1024)
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("CSP is %q", csp)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing nosniff")
	}
	// The page must not require any external origin.
	body, _ := io.ReadAll(resp.Body)
	if bytes.Contains(body, []byte("http://")) || bytes.Contains(body, []byte("https://")) {
		t.Fatal("the page references an external origin")
	}
}

// The page must stay small: it is served from the binary and read by a phone.
func TestIndexSize(t *testing.T) {
	if n := len(indexHTML); n > 60<<10 {
		t.Fatalf("index is %d bytes, budget is 60 KiB", n)
	}
	t.Logf("index is %d bytes", len(indexHTML))
}

// The web server must refuse a session id that was never issued.
func TestUnknownSession(t *testing.T) {
	_, ts, _ := fixture(t, 1024)
	resp, err := http.Get(ts.URL + "/api/v1/session/00000000000000000000000000000000/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("got %d", resp.StatusCode)
	}
}

// Download must honour Range so a browser can resume for free.
func TestDownloadRange(t *testing.T) {
	s, ts, token := fixture(t, 4096)
	// Put a real file in place to serve.
	content := bytes.Repeat([]byte("0123456789"), 410) // 4100 bytes
	if err := os.WriteFile(filepath.Join(s.Device.Root, "payload.bin"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	sid, _ := redeem(t, ts.URL, token)
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/session/"+sid+"/file/1", nil)
	req.Header.Set("Range", "bytes=1000-1999")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("got %d", resp.StatusCode)
	}
	got, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(got, content[1000:2000]) {
		t.Fatalf("range body mismatch: %d bytes", len(got))
	}
}

// The QR encoder must produce a matrix of the right size with the three finder
// patterns in place. Without a decoder this is the strongest available check,

// A chunk index past the declared file size must be refused, not written.
//
// Without the bound, a token holder could send index after index and fill the
// receiver's disk: the size was checked only at complete, by which point the
// bytes were already in the part file. A token is meant to be shareable, so it
// must not also be permission to fill the disk.
func TestChunkPastEOFRejected(t *testing.T) {
	const size = 100 << 10 // two 64 KiB chunks (the second is short)
	_, ts, token := fixture(t, size)
	sid, _ := redeem(t, ts.URL, token)
	body := make([]byte, 64<<10)

	if code := putChunk(t, ts.URL, sid, 1, 0, body, ""); code != http.StatusNoContent {
		t.Fatalf("first chunk returned %d", code)
	}
	// Two chunks fit this file, so index 1 is the last legal one and index 2 is
	// past the end. Order is checked first and reports 409 for index 2 (the next
	// expected is 1); what matters for the disk is that neither index ever
	// contributes bytes. Send the legal last chunk, then probe the boundary.
	if code := putChunk(t, ts.URL, sid, 1, 1, body[:36<<10], ""); code != http.StatusNoContent {
		t.Fatalf("last chunk returned %d", code)
	}
	// Both chunks are in; any further index is past EOF.
	for _, idx := range []int{2, 3, 1_000_000} {
		if code := putChunk(t, ts.URL, sid, 1, idx, body, ""); code == http.StatusNoContent {
			t.Fatalf("chunk index %d was accepted after EOF", idx)
		}
	}
}

// A chunk longer than the space left in the file must be refused even when the
// index itself is legal.
func TestChunkLongerThanRemainingRejected(t *testing.T) {
	const size = 100 << 10 // chunk 0 = 64 KiB, chunk 1 = 36 KiB
	_, ts, token := fixture(t, size)
	sid, _ := redeem(t, ts.URL, token)

	if code := putChunk(t, ts.URL, sid, 1, 0, make([]byte, 64<<10), ""); code != http.StatusNoContent {
		t.Fatalf("first chunk returned %d", code)
	}
	// The last chunk is only 36 KiB; a full 64 KiB must not be accepted.
	if code := putChunk(t, ts.URL, sid, 1, 1, make([]byte, 64<<10), ""); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized last chunk returned %d, want 413", code)
	}
}
