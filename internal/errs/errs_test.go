package errs

import (
	"errors"
	"fmt"
	"io"
	"testing"
)

func TestCodeString(t *testing.T) {
	cases := []struct {
		code Code
		want string
	}{
		{CodeProto, "E_PROTO"},
		{CodeFrame, "E_FRAME"},
		{CodeUnknownType, "E_UNKNOWN_TYPE"},
		{CodeIdentity, "E_IDENTITY"},
		{CodeUnauthorized, "E_UNAUTHORIZED"},
		{CodePairCode, "E_PAIR_CODE"},
		{CodeNoSpace, "E_NO_SPACE"},
		{CodePathEscape, "E_PATH_ESCAPE"},
		{CodePerm, "E_PERM"},
		{CodeNotFound, "E_NOT_FOUND"},
		{CodeIsDir, "E_IS_DIR"},
		{CodeChunkCorrupt, "E_CHUNK_CORRUPT"},
		{CodeFileHash, "E_FILE_HASH"},
		{CodeTimeout, "E_TIMEOUT"},
		{CodeDiskIO, "E_DISK_IO"},
		{CodeBusy, "E_BUSY"},
		{CodeQuota, "E_QUOTA"},
		{CodeRelayDown, "E_RELAY_DOWN"},
		{CodeInternal, "E_INTERNAL"},
		{Code(0xFFFF), "E_UNKNOWN(0xFFFF)"},
	}
	for _, c := range cases {
		if got := c.code.String(); got != c.want {
			t.Errorf("Code(0x%04X).String() = %q, want %q", uint16(c.code), got, c.want)
		}
	}
}

func TestCodeValid(t *testing.T) {
	if !CodeProto.Valid() || !CodeInternal.Valid() {
		t.Fatal("defined codes must be valid")
	}
	if Code(0xDEAD).Valid() {
		t.Fatal("undefined code must be invalid")
	}
}

// Every code in the retryable table must have a String() name, and every named
// code must be in the table. A code added to one place but not the other is a
// silent bug: Retryable() would return false for a valid wire code.
func TestCodeTableComplete(t *testing.T) {
	all := []Code{
		CodeProto, CodeFrame, CodeUnknownType,
		CodeIdentity, CodeUnauthorized, CodePairCode,
		CodeNoSpace, CodePathEscape, CodePerm, CodeNotFound, CodeIsDir,
		CodeChunkCorrupt, CodeFileHash, CodeTimeout, CodeDiskIO,
		CodeBusy, CodeQuota, CodeRelayDown,
		CodeInternal,
	}
	if len(all) != len(codeRetryable) {
		t.Fatalf("code list has %d entries, table has %d", len(all), len(codeRetryable))
	}
	for _, c := range all {
		if _, ok := codeRetryable[c]; !ok {
			t.Errorf("code %s missing from retryable table", c)
		}
		if name := c.String(); name[len(name)-1] == ')' {
			t.Errorf("code 0x%04X has no symbolic name", uint16(c))
		}
	}
}

func TestRetryableTable(t *testing.T) {
	// Non-retryable: retrying cannot help — bad data, bad credentials, full disk.
	permanent := []Code{
		CodeProto, CodeFrame, CodeUnknownType,
		CodeIdentity, CodeUnauthorized, CodePairCode,
		CodeNoSpace, CodePathEscape, CodePerm, CodeNotFound, CodeIsDir,
		CodeQuota,
	}
	for _, c := range permanent {
		if codeRetryable[c] {
			t.Errorf("%s must not be retryable", c)
		}
	}
	// Retryable: transient conditions that may clear.
	transient := []Code{
		CodeChunkCorrupt, CodeFileHash, CodeTimeout, CodeDiskIO,
		CodeBusy, CodeRelayDown, CodeInternal,
	}
	for _, c := range transient {
		if !codeRetryable[c] {
			t.Errorf("%s must be retryable", c)
		}
	}
}

func TestErrorWithHint(t *testing.T) {
	e := ErrNoSpace.WithHint("free space on the target or pick another directory")
	if e.Code != CodeNoSpace {
		t.Fatalf("hint changed the code: %s", e.Code)
	}
	want := "E_NO_SPACE: not enough disk space (free space on the target or pick another directory)"
	if e.Error() != want {
		t.Fatalf("Error() = %q, want %q", e.Error(), want)
	}
	if HintOf(e) != "free space on the target or pick another directory" {
		t.Fatal("HintOf did not return the hint")
	}
}

func TestErrorWithoutHint(t *testing.T) {
	if got := ErrTimeout.Error(); got != "E_TIMEOUT: operation timed out" {
		t.Fatalf("Error() = %q", got)
	}
	if HintOf(ErrTimeout) != "" {
		t.Fatal("expected empty hint")
	}
}

// WithHint must copy: the package-level sentinel has to stay unmodified or
// every later caller inherits a hint meant for one specific situation.
func TestWithHintDoesNotMutateSentinel(t *testing.T) {
	_ = ErrNoSpace.WithHint("one-off hint")
	if ErrNoSpace.Hint != "" {
		t.Fatalf("sentinel was mutated: hint = %q", ErrNoSpace.Hint)
	}
}

func TestErrorWrap(t *testing.T) {
	cause := fmt.Errorf("read /dev/sda: input/output error")
	e := ErrDiskIO.Wrap(cause)
	if !errors.Is(e, cause) {
		t.Fatal("Unwrap chain broken")
	}
	if e.Code != CodeDiskIO {
		t.Fatal("wrap changed the code")
	}
	if ErrDiskIO.Wrapped != nil {
		t.Fatal("sentinel was mutated by Wrap")
	}
}

// errors.Is must match on code, so a copy with a hint still matches the sentinel.
func TestErrorsIsMatchesCode(t *testing.T) {
	withHint := ErrUnauthorized.WithHint("run `ferry pair` again")
	if !errors.Is(withHint, ErrUnauthorized) {
		t.Fatal("errors.Is failed to match on code")
	}
	if errors.Is(ErrNoSpace, ErrUnauthorized) {
		t.Fatal("different codes must not match")
	}
}

func TestErrorsIsThroughWrap(t *testing.T) {
	inner := ErrChunkCorrupt.Wrap(io.ErrUnexpectedEOF)
	outer := fmt.Errorf("file 3 chunk 17: %w", inner)
	if !errors.Is(outer, ErrChunkCorrupt) {
		t.Fatal("errors.Is failed through fmt.Errorf wrap")
	}
	if CodeOf(outer) != CodeChunkCorrupt {
		t.Fatalf("CodeOf = %s", CodeOf(outer))
	}
	if !IsRetryable(outer) {
		t.Fatal("retryability lost through the chain")
	}
}

func TestHintOfUntyped(t *testing.T) {
	if HintOf(fmt.Errorf("plain")) != "" {
		t.Fatal("untyped error must have no hint")
	}
	if HintOf(nil) != "" {
		t.Fatal("nil must have no hint")
	}
}

func TestCodeOfUntyped(t *testing.T) {
	if got := CodeOf(nil); got != 0 {
		t.Fatalf("CodeOf(nil) = 0x%04X, want 0", uint16(got))
	}
	if got := CodeOf(fmt.Errorf("plain")); got != CodeInternal {
		t.Fatalf("CodeOf(plain) = %s, want E_INTERNAL", got)
	}
}

// An untyped error must not be retried: we do not know what it is, so looping
// could spin forever on a permanent failure.
func TestIsRetryableUntyped(t *testing.T) {
	if IsRetryable(fmt.Errorf("plain")) {
		t.Fatal("untyped errors must not be retryable")
	}
	if IsRetryable(nil) {
		t.Fatal("nil must not be retryable")
	}
}

func TestNewf(t *testing.T) {
	e := Newf(CodeNotFound, "file %q not found in %s", "a.txt", "/tmp")
	if e.Code != CodeNotFound || e.Msg != `file "a.txt" not found in /tmp` {
		t.Fatalf("Newf produced %+v", e)
	}
	if e.CanRetry {
		t.Fatal("CodeNotFound must not be retryable")
	}
}

func TestNewUsesTable(t *testing.T) {
	if New(CodeTimeout, "x").CanRetry != true {
		t.Fatal("New did not consult the retryable table (timeout)")
	}
	if New(CodePerm, "x").CanRetry != false {
		t.Fatal("New did not consult the retryable table (perm)")
	}
}

// Every sentinel must be reachable by errors.Is on its own code.
func TestSentinels(t *testing.T) {
	sentinels := []*Error{
		ErrProto, ErrFrame, ErrUnknownType,
		ErrIdentity, ErrUnauthorized, ErrPairCode,
		ErrNoSpace, ErrPathEscape, ErrPerm, ErrNotFound, ErrIsDir,
		ErrChunkCorrupt, ErrFileHash, ErrTimeout, ErrDiskIO,
		ErrBusy, ErrQuota, ErrRelayDown,
		ErrInternal,
	}
	seen := map[Code]bool{}
	for _, s := range sentinels {
		if s == nil {
			t.Fatal("nil sentinel")
		}
		if seen[s.Code] {
			t.Errorf("duplicate sentinel for %s", s.Code)
		}
		seen[s.Code] = true
		if !errors.Is(s, s) {
			t.Errorf("%s does not match itself", s.Code)
		}
		if s.Msg == "" {
			t.Errorf("%s has empty message", s.Code)
		}
	}
}
