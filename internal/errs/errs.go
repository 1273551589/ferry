// Package errs defines Ferry's typed error system.
//
// Every error that crosses a package boundary, appears in a wire frame, or
// reaches the CLI is one of these. The numeric codes are part of the protocol
// (docs/02-协议规范.md §10) and must never be renumbered.
package errs

import (
	"errors"
	"fmt"
	"strings"
)

// Code is a protocol-level error code. Values are wire-visible.
type Code uint16

// Wire error codes. These MUST match docs/02-协议规范.md §10 exactly.
const (
	// Protocol layer.
	CodeProto       Code = 0x0100 // E_PROTO       — protocol version mismatch
	CodeFrame       Code = 0x0101 // E_FRAME       — malformed frame / oversized
	CodeUnknownType Code = 0x0102 // E_UNKNOWN_TYPE — unrecognised frame type

	// Identity layer.
	CodeIdentity     Code = 0x0200 // E_IDENTITY       — pubkey does not match claim
	CodeUnauthorized Code = 0x0201 // E_UNAUTHORIZED   — not paired / revoked
	CodePairCode     Code = 0x0202 // E_PAIR_CODE      — pairing code mismatch

	// Filesystem / policy layer.
	CodeNoSpace    Code = 0x0300 // E_NO_SPACE     — target disk full
	CodePathEscape Code = 0x0301 // E_PATH_ESCAPE  — path traversal rejected
	CodePerm       Code = 0x0302 // E_PERM         — permission denied
	CodeNotFound   Code = 0x0303 // E_NOT_FOUND    — source/target missing
	CodeIsDir      Code = 0x0304 // E_IS_DIR       — expected file, got directory

	// Data layer.
	CodeChunkCorrupt Code = 0x0400 // E_CHUNK_CORRUPT — chunk hash mismatch
	CodeFileHash     Code = 0x0401 // E_FILE_HASH     — whole-file hash mismatch
	CodeTimeout      Code = 0x0402 // E_TIMEOUT       — operation timed out
	CodeDiskIO       Code = 0x0403 // E_DISK_IO       — local read/write failure

	// Service layer.
	CodeBusy      Code = 0x0500 // E_BUSY       — too many sessions / queue full
	CodeQuota     Code = 0x0501 // E_QUOTA      — relay quota exceeded
	CodeRelayDown Code = 0x0502 // E_RELAY_DOWN — relay unavailable

	// Catch-all.
	CodeInternal Code = 0x0900 // E_INTERNAL — should never happen
)

// String returns the symbolic name used in logs and CLI output.
func (c Code) String() string {
	switch c {
	case CodeProto:
		return "E_PROTO"
	case CodeFrame:
		return "E_FRAME"
	case CodeUnknownType:
		return "E_UNKNOWN_TYPE"
	case CodeIdentity:
		return "E_IDENTITY"
	case CodeUnauthorized:
		return "E_UNAUTHORIZED"
	case CodePairCode:
		return "E_PAIR_CODE"
	case CodeNoSpace:
		return "E_NO_SPACE"
	case CodePathEscape:
		return "E_PATH_ESCAPE"
	case CodePerm:
		return "E_PERM"
	case CodeNotFound:
		return "E_NOT_FOUND"
	case CodeIsDir:
		return "E_IS_DIR"
	case CodeChunkCorrupt:
		return "E_CHUNK_CORRUPT"
	case CodeFileHash:
		return "E_FILE_HASH"
	case CodeTimeout:
		return "E_TIMEOUT"
	case CodeDiskIO:
		return "E_DISK_IO"
	case CodeBusy:
		return "E_BUSY"
	case CodeQuota:
		return "E_QUOTA"
	case CodeRelayDown:
		return "E_RELAY_DOWN"
	case CodeInternal:
		return "E_INTERNAL"
	default:
		return fmt.Sprintf("E_UNKNOWN(0x%04X)", uint16(c))
	}
}

// Valid reports whether c is one of the defined wire codes.
func (c Code) Valid() bool {
	_, ok := codeRetryable[c]
	return ok
}

// retryable records which codes may succeed on a later attempt. The table is
// the authority; Retryable() reads it rather than switching on the code, so
// adding a code means updating exactly one place.
var codeRetryable = map[Code]bool{
	CodeProto:        false,
	CodeFrame:        false,
	CodeUnknownType:  false,
	CodeIdentity:     false,
	CodeUnauthorized: false,
	CodePairCode:     false,
	CodeNoSpace:      false,
	CodePathEscape:   false,
	CodePerm:         false,
	CodeNotFound:     false,
	CodeIsDir:        false,
	CodeChunkCorrupt: true,
	CodeFileHash:     true,
	CodeTimeout:      true,
	CodeDiskIO:       true,
	CodeBusy:         true,
	CodeQuota:        false,
	CodeRelayDown:    true,
	CodeInternal:     true,
}

// Error is Ferry's typed error.
//
// It carries the wire code, a human-facing message, whether a retry could
// succeed, a hint telling the user what to do next, and the wrapped cause.
type Error struct {
	Code     Code
	Msg      string
	Hint     string // what the user can do about it; surfaced by the CLI
	CanRetry bool
	Wrapped  error
}

// Error implements the error interface.
//
// The wrapped cause is included in the message: it almost always holds the
// specific detail (which file, which port), while Msg holds the category. A
// user reading "E_INTERNAL: internal error" learns nothing; reading
// "E_INTERNAL: internal error: recv.conflict = \"clobber\"" they can fix it.
func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(e.Code.String())
	b.WriteString(": ")
	b.WriteString(e.Msg)
	if e.Wrapped != nil {
		b.WriteString(": ")
		b.WriteString(e.Wrapped.Error())
	}
	if e.Hint != "" {
		b.WriteString(" (")
		b.WriteString(e.Hint)
		b.WriteString(")")
	}
	return b.String()
}

// Unwrap exposes the wrapped cause.
func (e *Error) Unwrap() error { return e.Wrapped }

// WithHint returns a copy carrying an actionable hint. Copy, not mutation:
// shared package-level errors must stay pristine.
func (e *Error) WithHint(hint string) *Error {
	c := *e
	c.Hint = hint
	return &c
}

// Wrap returns a copy that carries cause. Uses fmt.Errorf's %w semantics so
// errors.Is/errors.As keep working through the chain.
func (e *Error) Wrap(cause error) *Error {
	c := *e
	c.Wrapped = cause
	return &c
}

// Is lets errors.Is(err, errs.ErrX) work across copied values, matching on the
// code rather than the pointer.
func (e *Error) Is(target error) bool {
	var t *Error
	if !errors.As(target, &t) {
		return false
	}
	return e.Code == t.Code
}

// New builds an Error whose retryability comes from the code table.
func New(code Code, msg string) *Error {
	return &Error{Code: code, Msg: msg, CanRetry: codeRetryable[code]}
}

// Newf builds an Error with a formatted message.
func Newf(code Code, format string, args ...any) *Error {
	return New(code, fmt.Sprintf(format, args...))
}

// CodeOf extracts the code from any error in the chain, defaulting to
// CodeInternal for untyped errors and 0 for a nil error.
func CodeOf(err error) Code {
	if err == nil {
		return 0
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return CodeInternal
}

// IsRetryable reports whether err's code permits a retry. Untyped errors are
// treated as not retryable: unknown failure modes should not loop forever.
func IsRetryable(err error) bool {
	var e *Error
	if errors.As(err, &e) {
		return e.CanRetry
	}
	return false
}

// HintOf returns the actionable hint if one exists.
func HintOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Hint
	}
	return ""
}

// Sentinel values for the codes callers test against with errors.Is. They
// carry no hint; use WithHint to add context at the call site.
var (
	ErrProto        = New(CodeProto, "protocol version mismatch")
	ErrFrame        = New(CodeFrame, "malformed frame")
	ErrUnknownType  = New(CodeUnknownType, "unknown frame type")
	ErrIdentity     = New(CodeIdentity, "identity does not match peer claim")
	ErrUnauthorized = New(CodeUnauthorized, "device is not trusted")
	ErrPairCode     = New(CodePairCode, "pairing code mismatch")
	ErrNoSpace      = New(CodeNoSpace, "not enough disk space")
	ErrPathEscape   = New(CodePathEscape, "path escapes target directory")
	ErrPerm         = New(CodePerm, "permission denied")
	ErrNotFound     = New(CodeNotFound, "file not found")
	ErrIsDir        = New(CodeIsDir, "expected a file, found a directory")
	ErrChunkCorrupt = New(CodeChunkCorrupt, "chunk hash mismatch")
	ErrFileHash     = New(CodeFileHash, "file hash mismatch")
	ErrTimeout      = New(CodeTimeout, "operation timed out")
	ErrDiskIO       = New(CodeDiskIO, "disk I/O error")
	ErrBusy         = New(CodeBusy, "receiver is busy")
	ErrQuota        = New(CodeQuota, "quota exceeded")
	ErrRelayDown    = New(CodeRelayDown, "relay is unavailable")
	ErrInternal     = New(CodeInternal, "internal error")
)
