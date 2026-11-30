package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
)

// run executes the CLI with args and returns stdout, stderr and the error.
func run(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	root := newRootCmd()
	var out, errb bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errb)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), errb.String(), err
}

func TestVersionText(t *testing.T) {
	out, _, err := run(t, "version")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "ferry ") {
		t.Fatalf("unexpected output: %q", out)
	}
	if !strings.Contains(out, "protocol v1") {
		t.Fatalf("protocol version missing: %q", out)
	}
}

func TestVersionJSON(t *testing.T) {
	out, _, err := run(t, "version", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var info map[string]any
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	for _, k := range []string{"version", "commit", "buildTime", "goVersion", "os", "arch", "protoVersion"} {
		if _, ok := info[k]; !ok {
			t.Errorf("missing field %q in %v", k, info)
		}
	}
	if info["protoVersion"] != float64(1) {
		t.Errorf("protoVersion = %v", info["protoVersion"])
	}
}

func TestConfigPath(t *testing.T) {
	out, _, err := run(t, "config", "path")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "config.toml") {
		t.Fatalf("got %q", out)
	}
}

func TestConfigPathExplicit(t *testing.T) {
	out, _, err := run(t, "config", "path", "--config", "/tmp/x.toml")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "/tmp/x.toml" {
		t.Fatalf("got %q", out)
	}
}

func TestConfigValidateOK(t *testing.T) {
	out, _, err := run(t, "config", "validate")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "ok" {
		t.Fatalf("got %q", out)
	}
}

func TestConfigValidateJSON(t *testing.T) {
	out, _, err := run(t, "config", "validate", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if m["ok"] != true {
		t.Fatalf("got %v", m)
	}
}

func TestConfigValidateBadFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(p, []byte("[network]\nlisten_port = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := run(t, "config", "validate", "--config", p)
	if err == nil {
		t.Fatal("invalid config must fail")
	}
	if !strings.Contains(err.Error(), "listen_port") {
		t.Fatalf("error does not name the field: %v", err)
	}
}

func TestConfigShowText(t *testing.T) {
	out, _, err := run(t, "config", "show")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[device]", "[network]", "[recv]", "[relay]", "[log]", "listen_port = 4434"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestConfigShowJSON(t *testing.T) {
	out, _, err := run(t, "config", "show", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if _, ok := cfg["network"]; !ok {
		t.Fatalf("network section missing: %v", cfg)
	}
}

// The token must never appear in `config show`, in either format.
func TestConfigShowRedactsToken(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.toml")
	if err := os.WriteFile(p, []byte("[relay]\ntoken = \"tk_do_not_leak\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"text", "json"} {
		args := []string{"config", "show", "--config", p}
		if format == "json" {
			args = append(args, "--json")
		}
		out, _, err := run(t, args...)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "tk_do_not_leak") {
			t.Fatalf("%s output leaked the token:\n%s", format, out)
		}
		if !strings.Contains(out, "***") {
			t.Fatalf("%s output did not show a redaction marker:\n%s", format, out)
		}
	}
}

func TestConfigMissingExplicitFileFails(t *testing.T) {
	_, _, err := run(t, "config", "validate", "--config", "/nonexistent/nope.toml")
	if err == nil {
		t.Fatal("must fail")
	}
	if errs.CodeOf(err) != errs.CodeNotFound {
		t.Fatalf("code = %s", errs.CodeOf(err))
	}
}

func TestNameFlagOverridesConfig(t *testing.T) {
	out, _, err := run(t, "config", "show", "--name", "flag-name", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Device struct{ Name string } `json:"device"`
	}
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Device.Name != "flag-name" {
		t.Fatalf("name = %q", cfg.Device.Name)
	}
}

func TestLogLevelFlag(t *testing.T) {
	out, _, err := run(t, "config", "show", "--log-level", "debug", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Log struct{ Level, Format string } `json:"log"`
	}
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Log.Level != "debug" {
		t.Fatalf("level = %q", cfg.Log.Level)
	}
}

func TestUnknownCommand(t *testing.T) {
	_, _, err := run(t, "nonsense")
	if err == nil {
		t.Fatal("unknown command must fail")
	}
}

func TestUnsetFlagsDoNotOverride(t *testing.T) {
	// With no flags set, the config file must win; this catches the bug where
	// an empty flag string is treated as "set to empty".
	dir := t.TempDir()
	p := filepath.Join(dir, "c.toml")
	if err := os.WriteFile(p, []byte("[device]\nname = \"from-file\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, err := run(t, "config", "show", "--config", p, "--json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Device struct{ Name string } `json:"device"`
	}
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Device.Name != "from-file" {
		t.Fatalf("unset --name clobbered the file value: %q", cfg.Device.Name)
	}
}

// The exit-code table is part of the CLI contract (FR-CLI-03). A mistake here
// breaks scripts that branch on the code.
func TestExitCodeMapping(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{nil, 0},
		{errs.ErrTimeout, 3},
		{errs.ErrRelayDown, 3},
		{errs.ErrChunkCorrupt, 4},
		{errs.ErrFileHash, 4},
		{errs.ErrFrame, 4},
		{errs.ErrProto, 4},
		{errs.ErrUnknownType, 4},
		{errs.ErrNotFound, 4},
		{errs.ErrPathEscape, 4},
		{errs.ErrIdentity, 4},
		{errs.ErrPairCode, 4},
		{errs.ErrPerm, 5},
		{errs.ErrUnauthorized, 5},
		{errs.ErrQuota, 5},
		{errs.ErrNoSpace, 1},
		{errs.ErrBusy, 1},
		{errs.ErrInternal, 1},
		{errs.ErrDiskIO, 1},
		{fmt.Errorf("untyped"), 1},
	}
	for _, c := range cases {
		if got := exitCodeFor(c.err); got != c.want {
			t.Errorf("exitCodeFor(%v) = %d, want %d", c.err, got, c.want)
		}
	}
}

func TestExitCodeThroughWrap(t *testing.T) {
	wrapped := fmt.Errorf("during send: %w", errs.ErrPerm.Wrap(errs.ErrDiskIO))
	if got := exitCodeFor(wrapped); got != 5 {
		t.Fatalf("got %d, want 5", got)
	}
}

// A device that collides on the 64-bit device ID must still be refused: trust is
// the full 32-byte public key, and the ID is only an index into it.
//
// The ID is BLAKE3(pub)[:8], so a collision costs about 2^32 work — reachable for
// a motivated attacker. If verification only looked up the ID and answered yes,
// such a collision would be complete impersonation.
func TestTrustedStoreRejectsIDCollision(t *testing.T) {
	realKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var id proto.DeviceID
	dg := blake3.Sum256(realKey)
	copy(id[:], dg[:8])
	store := &trustedStore{devices: map[string]trustedEntry{
		hex.EncodeToString(id[:]): {pk: [32]byte(realKey), name: "real"},
	}}

	if ok, _ := store.VerifyPeer(id, realKey); !ok {
		t.Fatal("the real key was refused")
	}
	// Same ID, different key: the ID lookup succeeds, so only the full-key
	// comparison can stop this.
	if ok, _ := store.VerifyPeer(id, otherKey); ok {
		t.Fatal("a different key was accepted for the same device id")
	}
}
