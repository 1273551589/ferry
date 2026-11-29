package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// buildBinary compiles the real ferry binary once per test run.
//
// Unit tests exercise newRootCmd() in-process, which cannot reach main()'s exit
// codes. Only a real subprocess can prove that `ferry ...; echo $?` returns what
// the docs promise — and scripts depend on exactly that.
func buildBinary(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping binary build in -short mode")
	}
	bin := filepath.Join(t.TempDir(), "ferry")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}
	return bin
}

func runBinary(t *testing.T, bin string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	var o, e strings.Builder
	cmd.Stdout = &o
	cmd.Stderr = &e
	err := cmd.Run()
	code = 0
	if err != nil {
		var ee *exec.ExitError
		if ok := asExitError(err, &ee); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("running %s: %v", bin, err)
		}
	}
	return o.String(), e.String(), code
}

func asExitError(err error, target **exec.ExitError) bool {
	if ee, ok := err.(*exec.ExitError); ok {
		*target = ee
		return true
	}
	return false
}

func TestBinaryVersion(t *testing.T) {
	bin := buildBinary(t)
	out, _, code := runBinary(t, bin, "version")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.HasPrefix(out, "ferry ") {
		t.Fatalf("unexpected output %q", out)
	}
}

func TestBinaryExitCodeOK(t *testing.T) {
	bin := buildBinary(t)
	if _, _, code := runBinary(t, bin, "version", "--json"); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
}

// A missing explicit config is E_NOT_FOUND → exit 4. This is the path a script
// with a typo'd --config takes, so the code must be stable.
func TestBinaryExitCodeValidation(t *testing.T) {
	bin := buildBinary(t)
	_, stderr, code := runBinary(t, bin, "config", "validate",
		"--config", filepath.Join(t.TempDir(), "absent.toml"))
	if code != 4 {
		t.Fatalf("exit %d, want 4 (validation); stderr=%s", code, stderr)
	}
	if !strings.Contains(stderr, "E_NOT_FOUND") {
		t.Fatalf("stderr must name the code, got %q", stderr)
	}
	// The hint is rendered in parentheses at the end of the message.
	if !strings.Contains(stderr, "check the --config path") {
		t.Fatalf("stderr must carry an actionable hint, got %q", stderr)
	}
}

// An unreadable config (permission) must exit 5, not 1.
func TestBinaryExitCodePermission(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod semantics differ on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	bin := buildBinary(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "c.toml")
	if err := os.WriteFile(p, []byte("[device]\nname=\"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
	_, stderr, code := runBinary(t, bin, "config", "validate", "--config", p)
	if code != 5 {
		t.Fatalf("exit %d, want 5 (permission); stderr=%s", code, stderr)
	}
}

// An invalid value is a config error, not a permission or network problem.
func TestBinaryInvalidConfigExits1(t *testing.T) {
	bin := buildBinary(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "c.toml")
	if err := os.WriteFile(p, []byte("[log]\nlevel = \"loud\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := runBinary(t, bin, "config", "validate", "--config", p)
	if code != 1 {
		t.Fatalf("exit %d, want 1; stderr=%s", code, stderr)
	}
	if !strings.Contains(stderr, "log.level") {
		t.Fatalf("stderr must name the bad field, got %q", stderr)
	}
}

// --json must stay parseable even when the command fails.
func TestBinaryJSONOnFailureStillHasCode(t *testing.T) {
	bin := buildBinary(t)
	_, stderr, code := runBinary(t, bin, "config", "show", "--json",
		"--config", filepath.Join(t.TempDir(), "absent.toml"))
	if code == 0 {
		t.Fatal("expected failure")
	}
	if !strings.Contains(stderr, "E_NOT_FOUND") {
		t.Fatalf("got %q", stderr)
	}
}
