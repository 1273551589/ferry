package logx

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestParseLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"debug":   slog.LevelDebug,
		"DEBUG":   slog.LevelDebug,
		"info":    slog.LevelInfo,
		"":        slog.LevelInfo,
		"warn":    slog.LevelWarn,
		"warning": slog.LevelWarn,
		"error":   slog.LevelError,
		"verbose": slog.LevelInfo,
		" debug ": slog.LevelDebug,
	}
	for in, want := range cases {
		if got := ParseLevel(in); got != want {
			t.Errorf("ParseLevel(%q) = %v, want %v", in, got, want)
		}
	}
}

func capture(format, level string) (*bytes.Buffer, *slog.Logger) {
	var buf bytes.Buffer
	return &buf, New(Options{Level: level, Format: format, Out: &buf})
}

// The whole point of the middleware: a caller who logs a token by accident must
// not leak it.
func TestRedactsSensitiveKeys(t *testing.T) {
	buf, log := capture("text", "debug")
	log.Info("pairing",
		"token", "tk_live_abcdef123456",
		"resume_token", "resume_secret_value",
		"api_key", "sk-live-999",
		"password", "hunter2",
		"secret", "s3cr3t",
		"device", "mac",
	)
	out := buf.String()
	for _, leaked := range []string{"tk_live_abcdef123456", "resume_secret_value", "sk-live-999", "hunter2", "s3cr3t"} {
		if strings.Contains(out, leaked) {
			t.Errorf("secret %q leaked into log output:\n%s", leaked, out)
		}
	}
	if !strings.Contains(out, "device=mac") {
		t.Errorf("non-sensitive attr was dropped:\n%s", out)
	}
	if strings.Count(out, "***") < 5 {
		t.Errorf("expected 5 redactions, got %d:\n%s", strings.Count(out, "***"), out)
	}
}

func TestRedactsNestedGroup(t *testing.T) {
	buf, log := capture("text", "debug")
	log.Info("relay",
		slog.Group("conn",
			slog.String("url", "nas:4435"),
			slog.String("token", "nested_secret_value"),
		))
	out := buf.String()
	if strings.Contains(out, "nested_secret_value") {
		t.Fatalf("nested secret leaked:\n%s", out)
	}
	if !strings.Contains(out, "nas:4435") {
		t.Fatalf("non-sensitive nested attr dropped:\n%s", out)
	}
}

func TestRedactsWithAttrs(t *testing.T) {
	buf, log := capture("text", "debug")
	log.With("token", "bound_at_creation").Info("hello")
	if strings.Contains(buf.String(), "bound_at_creation") {
		t.Fatalf("With-attrs secret leaked:\n%s", buf.String())
	}
}

func TestRedactsWithGroup(t *testing.T) {
	buf, log := capture("text", "debug")
	log.WithGroup("req").With("secret", "grouped_secret").Info("x")
	if strings.Contains(buf.String(), "grouped_secret") {
		t.Fatalf("grouped secret leaked:\n%s", buf.String())
	}
}

func TestJSONFormat(t *testing.T) {
	buf, log := capture("json", "info")
	log.Info("send", "file", "a.bin", "bytes", 1024, "token", "leakme")
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, buf.String())
	}
	if rec["file"] != "a.bin" {
		t.Errorf("file field = %v", rec["file"])
	}
	if rec["bytes"] != float64(1024) {
		t.Errorf("bytes field = %v", rec["bytes"])
	}
	if rec["token"] != "***" {
		t.Errorf("token not redacted: %v", rec["token"])
	}
}

func TestJSONCaseInsensitive(t *testing.T) {
	buf, log := capture("JSON", "info")
	log.Info("x", "a", 1)
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("JSON format must be case-insensitive: %v", err)
	}
}

func TestLevelFiltering(t *testing.T) {
	buf, log := capture("text", "warn")
	log.Debug("should not appear")
	log.Info("also not")
	log.Warn("visible")
	out := buf.String()
	if strings.Contains(out, "should not appear") || strings.Contains(out, "also not") {
		t.Fatalf("level filter broken:\n%s", out)
	}
	if !strings.Contains(out, "visible") {
		t.Fatalf("warn was filtered out:\n%s", out)
	}
}

func TestEnabled(t *testing.T) {
	_, log := capture("text", "error")
	if log.Enabled(context.Background(), slog.LevelInfo) {
		t.Fatal("info must be disabled at error level")
	}
	if !log.Enabled(context.Background(), slog.LevelError) {
		t.Fatal("error must be enabled at error level")
	}
}

func TestDebugEnabled(t *testing.T) {
	buf, log := capture("text", "debug")
	log.Debug("deep")
	if !strings.Contains(buf.String(), "deep") {
		t.Fatal("debug must be emitted at debug level")
	}
}

func TestDefaultOutIsStderr(t *testing.T) {
	// Constructing with no writer must not panic or write to stdout.
	l := New(Options{Level: "error", Format: "text"})
	if l == nil {
		t.Fatal("nil logger")
	}
}

func TestDiscard(t *testing.T) {
	l := Discard()
	l.Info("nothing", "token", "x")
	if l == nil {
		t.Fatal("nil")
	}
}

func TestRedactAttrDirect(t *testing.T) {
	a := RedactAttr(slog.String("resume_token", "abc"))
	if a.Value.String() != "***" {
		t.Fatalf("got %v", a.Value)
	}
	b := RedactAttr(slog.String("filename", "a.bin"))
	if b.Value.String() != "a.bin" {
		t.Fatalf("innocent key redacted: %v", b.Value)
	}
	// Ints and other kinds must be passed through untouched.
	c := RedactAttr(slog.Int("bytes", 42))
	if c.Value.Int64() != 42 {
		t.Fatal("int attr mangled")
	}
}

// Field names that merely contain a sensitive substring are redacted too. This
// is deliberately over-broad: a false positive costs readability, a false
// negative leaks a credential.
func TestRedactionIsConservative(t *testing.T) {
	for _, k := range []string{"token", "Token", "AUTH_HEADER", "monkey", "private_key", "credentials"} {
		if got := RedactAttr(slog.String(k, "x")); got.Value.String() != "***" {
			t.Errorf("key %q should be redacted, got %v", k, got.Value)
		}
	}
}
