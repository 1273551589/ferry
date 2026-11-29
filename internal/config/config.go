// Package config loads Ferry's configuration with three-level precedence:
// command-line flags > environment variables > config file > built-in defaults.
//
// It deliberately has no dependency on cobra: the CLI binds flags into an
// Overrides struct, keeping this package testable without a command tree.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/sleep/ferry/internal/errs"
)

// Default ports. Chosen to avoid every service already running on the user's
// NAS: Alma 23001, ntfy 2586, obsidian-remote 8080, MSLX 1027, AstrBot 6185,
// clash 7890.
const (
	DefaultListenPort   = 4434
	DefaultWebPort      = 8443
	DefaultBroadcast    = 4436
	DefaultRelayPort    = 4435
	DefaultMetricsPort  = 4437
	DefaultChunkSize    = 1 << 20 // 1 MiB
	DefaultParallelFile = 4
	DefaultStreamsFile  = 4
	DefaultMaxInflight  = 32
)

// Config is the fully resolved configuration.
//
// Every field carries both a toml and a json tag: the TOML name is the file
// format, the JSON name is the `--json` contract. They are kept identical in
// spelling so users do not have to learn two vocabularies.
type Config struct {
	Device  Device  `toml:"device" json:"device"`
	Network Network `toml:"network" json:"network"`
	Recv    Recv    `toml:"recv" json:"recv"`
	Relay   Relay   `toml:"relay" json:"relay"`
	Log     Log     `toml:"log" json:"log"`
}

// Device identifies this machine.
type Device struct {
	Name string `toml:"name" json:"name"`
}

// Network controls transport behaviour.
type Network struct {
	ListenPort     int  `toml:"listen_port" json:"listen_port"`
	WebPort        int  `toml:"web_port" json:"web_port"`
	BroadcastPort  int  `toml:"broadcast_port" json:"broadcast_port"`
	PreferQUIC     bool `toml:"prefer_quic" json:"prefer_quic"`
	MaxParallel    int  `toml:"max_parallel_files" json:"max_parallel_files"`
	MaxStreamsFile int  `toml:"max_streams_per_file" json:"max_streams_per_file"`
}

// Recv controls the receiving side.
type Recv struct {
	Dir                string `toml:"dir" json:"dir"`
	AutoAccept         bool   `toml:"auto_accept_trusted" json:"auto_accept_trusted"`
	Conflict           string `toml:"conflict" json:"conflict"`
	RequireConfirmOver int64  `toml:"require_confirm_over" json:"require_confirm_over"`
}

// Relay configures the optional relay path.
type Relay struct {
	URL     string `toml:"url" json:"url"`
	Token   string `toml:"token" json:"token"`
	AutoUse bool   `toml:"auto_use" json:"auto_use"`
	// Timeout is a duration. TOML gets "30s"; JSON gets "30s" too, via the
	// custom marshaler below — a bare nanosecond count is useless to a consumer.
	Timeout Duration `toml:"timeout" json:"timeout"`
}

// Log controls output formatting.
type Log struct {
	Level  string `toml:"level" json:"level"`
	Format string `toml:"format" json:"format"`
}

// Duration wraps time.Duration so that both TOML and JSON see a human string
// like "60s" rather than an opaque integer.
type Duration time.Duration

// UnmarshalText lets TOML (and anything else text-based) parse "30s".
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// MarshalText makes TOML and JSON emit "30s".
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

// MarshalJSON emits a quoted duration string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return []byte(strconv.Quote(time.Duration(d).String())), nil
}

// Duration returns the standard library value.
func (d Duration) Duration() time.Duration { return time.Duration(d) }

// Overrides holds values supplied on the command line. Zero values mean "not
// set", so they never shadow the environment or the file.
type Overrides struct {
	DeviceName *string
	ListenPort *int
	WebPort    *int
	RecvDir    *string
	LogLevel   *string
	LogFormat  *string
	RelayURL   *string
	RelayToken *string
}

// maxNameBytes is the DNS label limit. Device names travel in mDNS TXT records
// and as a hostname label, so 63 bytes is a protocol constraint, not a style one.
const maxNameBytes = 63

// truncateName shortens a hostname to the DNS label limit without splitting a
// multi-byte rune, which would leave an invalid UTF-8 name.
func truncateName(name string) string {
	if len(name) <= maxNameBytes {
		return name
	}
	cut := maxNameBytes
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	// Trim a trailing separator so the result does not end in "-" or ".".
	out := strings.TrimRight(name[:cut], "-.")
	if out == "" {
		return "ferry"
	}
	return out
}

// Defaults returns the built-in configuration.
//
// The default name comes from the hostname, which CI runners and some corporate
// laptops exceed. Truncating here rather than failing in Validate means a long
// hostname produces a working configuration instead of an unusable one; a name the
// user typed is still checked strictly.
func Defaults() Config {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "ferry"
	}
	host = truncateName(host)
	return Config{
		Device: Device{Name: host},
		Network: Network{
			ListenPort:     DefaultListenPort,
			WebPort:        DefaultWebPort,
			BroadcastPort:  DefaultBroadcast,
			PreferQUIC:     true,
			MaxParallel:    DefaultParallelFile,
			MaxStreamsFile: DefaultStreamsFile,
		},
		Recv: Recv{
			Dir:                filepath.Join(homeDir(), "Downloads", "Ferry"),
			AutoAccept:         false,
			Conflict:           ConflictRename,
			RequireConfirmOver: 0,
		},
		Relay: Relay{
			AutoUse: true,
			Timeout: Duration(60 * time.Second),
		},
		Log: Log{Level: "info", Format: "text"},
	}
}

// Conflict strategies accepted by Recv.Conflict.
const (
	ConflictRename    = "rename"
	ConflictOverwrite = "overwrite"
	ConflictSkip      = "skip"
	ConflictFail      = "fail"
)

// DefaultPath returns the platform-appropriate config file location.
func DefaultPath() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(homeDir(), ".config")
	}
	return filepath.Join(base, "ferry", "config.toml")
}

// StateDir returns where identity keys and the session database live.
func StateDir() string {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		base = filepath.Join(homeDir(), ".local", "share")
	}
	return filepath.Join(base, "ferry")
}

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

// Load resolves the configuration.
//
// A missing file at the explicit path is an error; a missing file at the
// default path is not (first run). This distinction matters: a typo in
// --config must not silently fall back to defaults.
func Load(path string, explicit bool, env map[string]string, ov *Overrides) (Config, error) {
	cfg := Defaults()

	if path == "" {
		path = DefaultPath()
	}

	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if md, derr := toml.Decode(string(data), &cfg); derr != nil {
			return Config{}, errs.ErrInternal.Wrap(
				fmt.Errorf("parse %s: %w", path, derr))
		} else if undecoded := md.Undecoded(); len(undecoded) > 0 {
			// Unknown keys are almost always typos. Failing loudly beats
			// silently ignoring the line the user just added.
			keys := make([]string, len(undecoded))
			for i, k := range undecoded {
				keys[i] = k.String()
			}
			return Config{}, errs.ErrInternal.Wrap(
				fmt.Errorf("unknown config keys in %s: %s", path, strings.Join(keys, ", ")))
		}
	case os.IsNotExist(err):
		if explicit {
			return Config{}, errs.ErrNotFound.Wrap(
				fmt.Errorf("config file %s does not exist", path)).
				WithHint("check the --config path, or run `ferry config path` to see the default")
		}
	default:
		return Config{}, errs.ErrPerm.Wrap(err)
	}

	applyEnv(&cfg, env)
	applyOverrides(&cfg, ov)

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// applyEnv overlays FERRY_* environment variables.
//
// Malformed values are ignored rather than fatal: the config file is the
// authoritative source, and a stray shell variable should not brick the tool.
// Validate() is still the gate for values that did land.
func applyEnv(cfg *Config, env map[string]string) {
	if env == nil {
		env = EnvMap()
	}
	setStr := func(key string, dst *string) {
		if v, ok := env[key]; ok && v != "" {
			*dst = v
		}
	}
	setInt := func(key string, dst *int) {
		if v, ok := env[key]; ok && v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				*dst = n
			}
		}
	}
	setBool := func(key string, dst *bool) {
		if v, ok := env[key]; ok && v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				*dst = b
			}
		}
	}

	setStr("FERRY_NAME", &cfg.Device.Name)
	setInt("FERRY_LISTEN_PORT", &cfg.Network.ListenPort)
	setInt("FERRY_WEB_PORT", &cfg.Network.WebPort)
	setInt("FERRY_BROADCAST_PORT", &cfg.Network.BroadcastPort)
	setBool("FERRY_PREFER_QUIC", &cfg.Network.PreferQUIC)
	setInt("FERRY_MAX_PARALLEL_FILES", &cfg.Network.MaxParallel)
	setInt("FERRY_MAX_STREAMS_PER_FILE", &cfg.Network.MaxStreamsFile)

	setStr("FERRY_RECV_DIR", &cfg.Recv.Dir)
	setBool("FERRY_AUTO_ACCEPT", &cfg.Recv.AutoAccept)
	setStr("FERRY_CONFLICT", &cfg.Recv.Conflict)
	setStr("FERRY_RELAY", &cfg.Relay.URL)
	setStr("FERRY_RELAY_TOKEN", &cfg.Relay.Token)
	setBool("FERRY_RELAY_AUTO", &cfg.Relay.AutoUse)
	if v, ok := env["FERRY_RELAY_TIMEOUT"]; ok && v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.Relay.Timeout = Duration(d)
		}
	}

	setStr("FERRY_LOG_LEVEL", &cfg.Log.Level)
	setStr("FERRY_LOG_FORMAT", &cfg.Log.Format)
}

func applyOverrides(cfg *Config, ov *Overrides) {
	if ov == nil {
		return
	}
	if ov.DeviceName != nil {
		cfg.Device.Name = *ov.DeviceName
	}
	if ov.ListenPort != nil {
		cfg.Network.ListenPort = *ov.ListenPort
	}
	if ov.WebPort != nil {
		cfg.Network.WebPort = *ov.WebPort
	}
	if ov.RecvDir != nil {
		cfg.Recv.Dir = *ov.RecvDir
	}
	if ov.LogLevel != nil {
		cfg.Log.Level = *ov.LogLevel
	}
	if ov.LogFormat != nil {
		cfg.Log.Format = *ov.LogFormat
	}
	if ov.RelayURL != nil {
		cfg.Relay.URL = *ov.RelayURL
	}
	if ov.RelayToken != nil {
		cfg.Relay.Token = *ov.RelayToken
	}
}

// EnvMap snapshots the process environment into a map for testing.
func EnvMap() map[string]string {
	m := make(map[string]string, 32)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

// Validate checks every field and returns the first problem with a hint.
//
// Ports are validated for range only, not for availability: availability is a
// runtime concern (and a port can be taken a millisecond later anyway).
func (c Config) Validate() error {
	if strings.TrimSpace(c.Device.Name) == "" {
		return errs.ErrInternal.Wrap(fmt.Errorf("device.name is empty")).
			WithHint("set [device] name, or pass --name")
	}
	if len(c.Device.Name) > maxNameBytes {
		return errs.ErrInternal.Wrap(fmt.Errorf("device.name is %d bytes, max %d", len(c.Device.Name), maxNameBytes)).
			WithHint("use a shorter --name")
	}

	ports := []struct {
		name string
		val  int
	}{
		{"network.listen_port", c.Network.ListenPort},
		{"network.web_port", c.Network.WebPort},
		{"network.broadcast_port", c.Network.BroadcastPort},
	}
	// The three ports must be distinct: two listeners on one port is a
	// configuration error we can catch now instead of at bind time.
	seen := map[int]string{}
	for _, p := range ports {
		if p.val < 1 || p.val > 65535 {
			return errs.ErrInternal.Wrap(
				fmt.Errorf("%s = %d is out of range 1-65535", p.name, p.val))
		}
		if prev, dup := seen[p.val]; dup {
			return errs.ErrInternal.Wrap(
				fmt.Errorf("%s and %s both use port %d", prev, p.name, p.val))
		}
		seen[p.val] = p.name
	}
	if c.Relay.URL != "" && c.Relay.Timeout <= 0 {
		return errs.ErrInternal.Wrap(
			fmt.Errorf("relay.timeout must be positive, got %s", c.Relay.Timeout.Duration()))
	}

	switch c.Recv.Conflict {
	case ConflictRename, ConflictOverwrite, ConflictSkip, ConflictFail:
	default:
		return errs.ErrInternal.Wrap(
			fmt.Errorf("recv.conflict = %q", c.Recv.Conflict)).
			WithHint("use one of: rename, overwrite, skip, fail")
	}

	if strings.TrimSpace(c.Recv.Dir) == "" {
		return errs.ErrInternal.Wrap(fmt.Errorf("recv.dir is empty")).
			WithHint("set [recv] dir, or pass --recv-dir")
	}

	if c.Network.MaxParallel < 1 || c.Network.MaxParallel > 64 {
		return errs.ErrInternal.Wrap(
			fmt.Errorf("network.max_parallel_files = %d, want 1-64", c.Network.MaxParallel))
	}
	if c.Network.MaxStreamsFile < 1 || c.Network.MaxStreamsFile > 16 {
		return errs.ErrInternal.Wrap(
			fmt.Errorf("network.max_streams_per_file = %d, want 1-16", c.Network.MaxStreamsFile))
	}

	switch strings.ToLower(c.Log.Level) {
	case "debug", "info", "warn", "error":
	default:
		return errs.ErrInternal.Wrap(fmt.Errorf("log.level = %q", c.Log.Level)).
			WithHint("use one of: debug, info, warn, error")
	}
	switch strings.ToLower(c.Log.Format) {
	case "text", "json":
	default:
		return errs.ErrInternal.Wrap(fmt.Errorf("log.format = %q", c.Log.Format)).
			WithHint("use one of: text, json")
	}
	return nil
}

// ExpandedRecvDir returns Recv.Dir with a leading ~ resolved. Kept separate
// from Recv.Dir so the stored config stays portable across machines.
func (c Config) ExpandedRecvDir() string {
	d := c.Recv.Dir
	if d == "~" {
		return homeDir()
	}
	if strings.HasPrefix(d, "~/") {
		return filepath.Join(homeDir(), d[2:])
	}
	return d
}

// Redacted returns a copy safe to print: secrets are replaced, never truncated,
// because even a prefix of a token is useful to an attacker.
func (c Config) Redacted() Config {
	out := c
	if out.Relay.Token != "" {
		out.Relay.Token = "***"
	}
	return out
}
