package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/errs"
)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaults(t *testing.T) {
	c := Defaults()
	if c.Network.ListenPort != DefaultListenPort {
		t.Fatalf("listen port = %d", c.Network.ListenPort)
	}
	if c.Network.WebPort != DefaultWebPort || c.Network.BroadcastPort != DefaultBroadcast {
		t.Fatal("web/broadcast ports wrong")
	}
	if c.Recv.Conflict != ConflictRename {
		t.Fatalf("conflict = %q", c.Recv.Conflict)
	}
	if c.Recv.AutoAccept {
		t.Fatal("auto-accept must default to off: the receiver decides")
	}
	if c.Log.Level != "info" || c.Log.Format != "text" {
		t.Fatal("log defaults wrong")
	}
	if c.Device.Name == "" {
		t.Fatal("device name must default to the hostname")
	}
	if !c.Relay.AutoUse || c.Relay.Timeout.Duration() != 60*time.Second {
		t.Fatal("relay defaults wrong")
	}
	if !c.Network.PreferQUIC {
		t.Fatal("prefer_quic must default to true")
	}
}

// The default ports must not collide with the services already on the NAS.
func TestDefaultPortsDoNotCollideWithKnownServices(t *testing.T) {
	busy := map[int]string{
		23001: "alma", 2586: "ntfy", 8080: "obsidian-remote",
		1027: "mslx", 6185: "astrbot", 7890: "clash", 22: "ssh", 6099: "napcat",
	}
	c := Defaults()
	for _, p := range []int{c.Network.ListenPort, c.Network.WebPort, c.Network.BroadcastPort, DefaultRelayPort, DefaultMetricsPort} {
		if name, clash := busy[p]; clash {
			t.Errorf("default port %d collides with %s", p, name)
		}
	}
}

func TestLoadMissingDefaultIsOK(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "nope.toml"), false, nil, nil)
	if err != nil {
		t.Fatalf("missing default config must not be an error: %v", err)
	}
	if c.Network.ListenPort != DefaultListenPort {
		t.Fatal("defaults not applied")
	}
}

// An explicit --config path that does not exist is a user error worth failing on.
func TestLoadMissingExplicitFails(t *testing.T) {
	_, err := Load("/nonexistent/ferry.toml", true, nil, nil)
	if err == nil {
		t.Fatal("explicit missing config must fail")
	}
	if code := errs.CodeOf(err); code != errs.CodeNotFound {
		t.Fatalf("code = %s", code)
	}
	if errs.HintOf(err) == "" {
		t.Fatal("error must carry an actionable hint")
	}
}

func TestLoadFromFile(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "c.toml", `
[device]
name = "my-mac"

[network]
listen_port = 5000
max_parallel_files = 8

[recv]
dir = "/tmp/inbox"
conflict = "overwrite"
auto_accept_trusted = true

[relay]
url = "nas.local:4435"
token = "sekrit"
timeout = "30s"

[log]
level = "debug"
format = "json"
`)
	c, err := Load(p, true, map[string]string{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Device.Name != "my-mac" {
		t.Fatalf("name = %q", c.Device.Name)
	}
	if c.Network.ListenPort != 5000 || c.Network.MaxParallel != 8 {
		t.Fatal("network not applied")
	}
	if c.Network.WebPort != DefaultWebPort {
		t.Fatal("unspecified field must keep its default")
	}
	if c.Recv.Conflict != ConflictOverwrite || !c.Recv.AutoAccept || c.Recv.Dir != "/tmp/inbox" {
		t.Fatal("recv not applied")
	}
	if c.Relay.URL != "nas.local:4435" || c.Relay.Token != "sekrit" || c.Relay.Timeout.Duration() != 30*time.Second {
		t.Fatal("relay not applied")
	}
	if c.Log.Level != "debug" || c.Log.Format != "json" {
		t.Fatal("log not applied")
	}
}

// A typo in a key must fail loudly; silently ignoring it means the user's edit
// does nothing and they will never know why.
func TestLoadRejectsUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "c.toml", `
[network]
listen_prot = 5000
`)
	_, err := Load(p, true, map[string]string{}, nil)
	if err == nil {
		t.Fatal("unknown key must be rejected")
	}
	if !strings.Contains(err.Error(), "listen_prot") {
		t.Fatalf("error must name the offending key: %v", err)
	}
}

func TestLoadRejectsBadTOML(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "c.toml", "[network\nport =")
	if _, err := Load(p, true, map[string]string{}, nil); err == nil {
		t.Fatal("malformed TOML must fail")
	}
}

func TestEnvOverridesFile(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "c.toml", "[network]\nlisten_port = 5000\n")
	env := map[string]string{
		"FERRY_LISTEN_PORT": "6000",
		"FERRY_NAME":        "from-env",
		"FERRY_RECV_DIR":    "/env/inbox",
		"FERRY_LOG_LEVEL":   "warn",
	}
	c, err := Load(p, true, env, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Network.ListenPort != 6000 {
		t.Fatalf("env did not override file: %d", c.Network.ListenPort)
	}
	if c.Device.Name != "from-env" || c.Recv.Dir != "/env/inbox" || c.Log.Level != "warn" {
		t.Fatal("env not applied")
	}
}

func TestFlagsOverrideEnv(t *testing.T) {
	env := map[string]string{"FERRY_LISTEN_PORT": "6000"}
	port := 7000
	name := "from-flag"
	c, err := Load(filepath.Join(t.TempDir(), "none.toml"), false, env, &Overrides{
		ListenPort: &port,
		DeviceName: &name,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.Network.ListenPort != 7000 {
		t.Fatalf("flag did not win: %d", c.Network.ListenPort)
	}
	if c.Device.Name != "from-flag" {
		t.Fatal("name flag not applied")
	}
}

// A malformed env value is ignored rather than fatal: the config file is the
// authoritative source and a stray shell variable should not brick the tool.
func TestEnvMalformedIgnored(t *testing.T) {
	env := map[string]string{
		"FERRY_LISTEN_PORT":   "not-a-number",
		"FERRY_RELAY_TIMEOUT": "not-a-duration",
	}
	c, err := Load(filepath.Join(t.TempDir(), "none.toml"), false, env, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Network.ListenPort != DefaultListenPort {
		t.Fatalf("bad env value leaked in: %d", c.Network.ListenPort)
	}
	if c.Relay.Timeout.Duration() != 60*time.Second {
		t.Fatalf("bad duration leaked in: %s", c.Relay.Timeout.Duration())
	}
}

func TestEmptyEnvIgnored(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "none.toml"), false,
		map[string]string{"FERRY_NAME": ""}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Device.Name == "" {
		t.Fatal("empty env value must not blank the field")
	}
}

func TestValidate(t *testing.T) {
	bad := []struct {
		name    string
		mutate  func(*Config)
		wantSub string
	}{
		{"empty name", func(c *Config) { c.Device.Name = "  " }, "device.name"},
		{"long name", func(c *Config) { c.Device.Name = strings.Repeat("x", 64) }, "max 63"},
		{"port zero", func(c *Config) { c.Network.ListenPort = 0 }, "out of range"},
		{"port high", func(c *Config) { c.Network.ListenPort = 70000 }, "out of range"},
		{"duplicate port", func(c *Config) { c.Network.WebPort = c.Network.ListenPort }, "both use port"},
		{"bad conflict", func(c *Config) { c.Recv.Conflict = "clobber" }, "recv.conflict"},
		{"empty dir", func(c *Config) { c.Recv.Dir = "" }, "recv.dir"},
		{"bad level", func(c *Config) { c.Log.Level = "trace" }, "log.level"},
		{"bad format", func(c *Config) { c.Log.Format = "xml" }, "log.format"},
		{"parallel zero", func(c *Config) { c.Network.MaxParallel = 0 }, "max_parallel_files"},
		{"parallel high", func(c *Config) { c.Network.MaxParallel = 65 }, "max_parallel_files"},
		{"streams zero", func(c *Config) { c.Network.MaxStreamsFile = 0 }, "max_streams_per_file"},
		{"streams high", func(c *Config) { c.Network.MaxStreamsFile = 17 }, "max_streams_per_file"},
		{"relay timeout", func(c *Config) { c.Relay.URL = "x"; c.Relay.Timeout = 0 }, "relay.timeout"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			c := Defaults()
			tc.mutate(&c)
			err := c.Validate()
			if err == nil {
				t.Fatalf("%s must be rejected", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not mention %q", err, tc.wantSub)
			}
		})
	}
}

func TestValidateAcceptsAllConflictStrategies(t *testing.T) {
	for _, s := range []string{ConflictRename, ConflictOverwrite, ConflictSkip, ConflictFail} {
		c := Defaults()
		c.Recv.Conflict = s
		if err := c.Validate(); err != nil {
			t.Errorf("%s rejected: %v", s, err)
		}
	}
}

func TestExpandedRecvDir(t *testing.T) {
	home, _ := os.UserHomeDir()
	c := Defaults()
	c.Recv.Dir = "~/inbox"
	if got := c.ExpandedRecvDir(); got != filepath.Join(home, "inbox") {
		t.Fatalf("got %q", got)
	}
	c.Recv.Dir = "~"
	if got := c.ExpandedRecvDir(); got != home {
		t.Fatalf("got %q", got)
	}
	c.Recv.Dir = "/abs/path"
	if got := c.ExpandedRecvDir(); got != "/abs/path" {
		t.Fatalf("absolute path must pass through, got %q", got)
	}
}

func TestRedactedHidesToken(t *testing.T) {
	c := Defaults()
	c.Relay.Token = "tk_super_secret_value"
	out := c.Redacted()
	if out.Relay.Token != "***" {
		t.Fatalf("token not redacted: %q", out.Relay.Token)
	}
	if c.Relay.Token != "tk_super_secret_value" {
		t.Fatal("Redacted must not mutate the receiver")
	}
	if strings.Contains(strings.Join([]string{out.Relay.Token}, ""), "secret") {
		t.Fatal("any part of the token leaked")
	}
}

func TestRedactedLeavesEmptyToken(t *testing.T) {
	c := Defaults()
	if c.Redacted().Relay.Token != "" {
		t.Fatal("empty token must stay empty, not become ***")
	}
}

func TestStateDir(t *testing.T) {
	// The expectation is built with filepath.Join rather than written as a
	// literal: the function under test joins segments with the platform's
	// separator, and asserting "/custom/data/ferry" made this test a Unix-only
	// test that happened to live in a cross-platform file.
	root := t.TempDir()
	t.Setenv("XDG_DATA_HOME", root)
	want := filepath.Join(root, "ferry")
	if got := StateDir(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestDefaultPath(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	want := filepath.Join(root, "ferry", "config.toml")
	if got := DefaultPath(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestEnvMap(t *testing.T) {
	t.Setenv("FERRY_UNIT_TEST_MARKER", "yes")
	if EnvMap()["FERRY_UNIT_TEST_MARKER"] != "yes" {
		t.Fatal("EnvMap did not pick up the variable")
	}
}

// Every remaining override field must reach the config, otherwise a flag
// silently does nothing.
func TestOverridesAllFields(t *testing.T) {
	dir := "/flag/inbox"
	lvl, format := "error", "json"
	url, token := "relay.example:4435", "tk"
	web := 9999
	c, err := Load(filepath.Join(t.TempDir(), "none.toml"), false, map[string]string{}, &Overrides{
		RecvDir:    &dir,
		LogLevel:   &lvl,
		LogFormat:  &format,
		RelayURL:   &url,
		RelayToken: &token,
		WebPort:    &web,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.Recv.Dir != dir || c.Log.Level != lvl || c.Log.Format != format {
		t.Fatal("recv/log overrides not applied")
	}
	if c.Relay.URL != url || c.Relay.Token != token {
		t.Fatal("relay overrides not applied")
	}
	if c.Network.WebPort != web {
		t.Fatal("web port override not applied")
	}
}

func TestOverridesNilIsSafe(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "none.toml"), false, map[string]string{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Network.ListenPort != DefaultListenPort {
		t.Fatal("nil overrides must leave defaults alone")
	}
}

// Every FERRY_* variable the code reads must actually take effect; a typo in
// the key name would otherwise be invisible.
func TestAllEnvVars(t *testing.T) {
	env := map[string]string{
		"FERRY_NAME":                 "env-name",
		"FERRY_LISTEN_PORT":          "5100",
		"FERRY_WEB_PORT":             "5101",
		"FERRY_BROADCAST_PORT":       "5102",
		"FERRY_PREFER_QUIC":          "false",
		"FERRY_MAX_PARALLEL_FILES":   "7",
		"FERRY_MAX_STREAMS_PER_FILE": "5",
		"FERRY_RECV_DIR":             "/env/in",
		"FERRY_AUTO_ACCEPT":          "true",
		"FERRY_CONFLICT":             "skip",
		"FERRY_RELAY":                "r:4435",
		"FERRY_RELAY_TOKEN":          "tk_env",
		"FERRY_RELAY_AUTO":           "false",
		"FERRY_RELAY_TIMEOUT":        "15s",
		"FERRY_LOG_LEVEL":            "debug",
		"FERRY_LOG_FORMAT":           "json",
	}
	c, err := Load(filepath.Join(t.TempDir(), "none.toml"), false, env, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Device.Name != "env-name" {
		t.Error("FERRY_NAME")
	}
	if c.Network.ListenPort != 5100 || c.Network.WebPort != 5101 || c.Network.BroadcastPort != 5102 {
		t.Error("ports")
	}
	if c.Network.PreferQUIC {
		t.Error("FERRY_PREFER_QUIC")
	}
	if c.Network.MaxParallel != 7 || c.Network.MaxStreamsFile != 5 {
		t.Error("parallelism")
	}
	if c.Recv.Dir != "/env/in" || !c.Recv.AutoAccept || c.Recv.Conflict != "skip" {
		t.Error("recv")
	}
	if c.Relay.URL != "r:4435" || c.Relay.Token != "tk_env" || c.Relay.AutoUse || c.Relay.Timeout.Duration() != 15*time.Second {
		t.Error("relay")
	}
	if c.Log.Level != "debug" || c.Log.Format != "json" {
		t.Error("log")
	}
}

// The default config path resolves under $HOME when XDG_CONFIG_HOME is unset.
func TestDefaultPathFallsBackToHome(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	home, _ := os.UserHomeDir()
	want := filepath.Join(home, ".config", "ferry", "config.toml")
	if got := DefaultPath(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestStateDirFallsBackToHome(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "")
	home, _ := os.UserHomeDir()
	want := filepath.Join(home, ".local", "share", "ferry")
	if got := StateDir(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Defaults must survive an unset HOME without panicking.
func TestDefaultsWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	c := Defaults()
	if c.Recv.Dir == "" {
		t.Fatal("recv dir must still be usable")
	}
	if c.Device.Name == "" {
		t.Fatal("device name must still be usable")
	}
}

// Durations must round-trip through both text formats as human strings; a raw
// nanosecond integer in JSON is unusable by any consumer.
func TestDurationFormats(t *testing.T) {
	d := Duration(90 * time.Second)

	b, err := d.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "1m30s" {
		t.Errorf("MarshalText = %q", b)
	}

	var back Duration
	if err := back.UnmarshalText([]byte("1m30s")); err != nil {
		t.Fatal(err)
	}
	if back.Duration() != 90*time.Second {
		t.Errorf("round trip = %s", back.Duration())
	}

	jb, err := d.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var s string
	if err := json.Unmarshal(jb, &s); err != nil {
		t.Fatalf("JSON must be a quoted string, got %s", jb)
	}
	if s != "1m30s" {
		t.Errorf("MarshalJSON = %q", s)
	}

	if d.Duration() != 90*time.Second {
		t.Errorf("Duration() = %s", d.Duration())
	}
}

func TestDurationBadText(t *testing.T) {
	var d Duration
	if err := d.UnmarshalText([]byte("not-a-duration")); err == nil {
		t.Fatal("malformed duration must be rejected")
	}
}

// JSON output must use snake_case keys matching the TOML names, so users only
// learn one vocabulary.
func TestJSONKeysMatchTOML(t *testing.T) {
	b, err := json.Marshal(Defaults())
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for section, keys := range map[string][]string{
		"network": {"listen_port", "web_port", "broadcast_port", "prefer_quic", "max_parallel_files", "max_streams_per_file"},
		"recv":    {"dir", "auto_accept_trusted", "conflict", "require_confirm_over"},
		"relay":   {"url", "token", "auto_use", "timeout"},
		"log":     {"level", "format"},
	} {
		if _, ok := m[section]; !ok {
			t.Fatalf("section %q missing from JSON", section)
		}
		for _, k := range keys {
			if _, ok := m[section][k]; !ok {
				t.Errorf("%s.%s missing from JSON; got %v", section, k, m[section])
			}
		}
	}
}

// A config file that exists but cannot be read is a permission error, not a
// silent fallback to defaults.
func TestLoadUnreadableFile(t *testing.T) {
	// Unix file modes are advisory on Windows: chmod 000 leaves the file
	// readable, and Go's own os.Chmod there only toggles the read-only bit.
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not enforced on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can read anything")
	}
	dir := t.TempDir()
	p := writeFile(t, dir, "c.toml", "[device]\nname = \"x\"\n")
	if err := os.Chmod(p, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
	_, err := Load(p, true, map[string]string{}, nil)
	if err == nil {
		t.Fatal("unreadable config must fail")
	}
	if code := errs.CodeOf(err); code != errs.CodePerm {
		t.Fatalf("code = %s, want E_PERM", code)
	}
}
