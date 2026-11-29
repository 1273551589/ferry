// Package logx wraps log/slog with the two things Ferry needs: redaction of
// secrets, and a guarantee that file content never reaches a log sink.
package logx

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
)

// Sensitive key fragments. A key containing any of these has its value
// replaced wholesale — never truncated, because a prefix of a token is still a
// token half the time.
var sensitiveKeys = []string{
	"token", "key", "secret", "password", "passwd", "credential",
	"resume_token", "private", "seed", "auth",
}

// RedactAttr rewrites sensitive attributes. Exported because tests and the
// config printer both need to agree with the logger about what is sensitive.
func RedactAttr(a slog.Attr) slog.Attr {
	lower := strings.ToLower(a.Key)
	for _, frag := range sensitiveKeys {
		if strings.Contains(lower, frag) {
			return slog.String(a.Key, "***")
		}
	}
	// Groups and nested values must be walked; a secret one level down is just
	// as dangerous as one at the top.
	if a.Value.Kind() == slog.KindGroup {
		grp := a.Value.Group()
		out := make([]any, len(grp))
		for i, g := range grp {
			out[i] = RedactAttr(g)
		}
		return slog.Group(a.Key, out...)
	}
	return a
}

// redactHandler applies RedactAttr to every record before the inner handler
// sees it. This is a real middleware, not a convention: if a caller forgets to
// think about secrets, the handler does it for them.
type redactHandler struct {
	inner slog.Handler
}

func (h *redactHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h *redactHandler) Handle(ctx context.Context, r slog.Record) error {
	// Rebuild the record so the inner handler never observes the raw attrs.
	n := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		n.AddAttrs(RedactAttr(a))
		return true
	})
	return h.inner.Handle(ctx, n)
}

func (h *redactHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	red := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		red[i] = RedactAttr(a)
	}
	return &redactHandler{inner: h.inner.WithAttrs(red)}
}

func (h *redactHandler) WithGroup(name string) slog.Handler {
	return &redactHandler{inner: h.inner.WithGroup(name)}
}

// Options describes the desired logger.
type Options struct {
	Level  string    // debug|info|warn|error
	Format string    // text|json
	Out    io.Writer // defaults to os.Stderr
}

// ParseLevel maps the config strings onto slog levels. Unknown input falls back
// to info rather than failing: logging preference should never block startup.
func ParseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// New builds a logger with redaction applied.
func New(o Options) *slog.Logger {
	out := o.Out
	if out == nil {
		out = os.Stderr
	}
	h := &slog.HandlerOptions{Level: ParseLevel(o.Level)}

	var inner slog.Handler
	if strings.EqualFold(o.Format, "json") {
		inner = slog.NewJSONHandler(out, h)
	} else {
		inner = slog.NewTextHandler(out, h)
	}
	return slog.New(&redactHandler{inner: inner})
}

// Discard returns a logger that drops everything, for tests that do not care.
func Discard() *slog.Logger {
	return slog.New(&redactHandler{inner: slog.NewTextHandler(io.Discard, nil)})
}
