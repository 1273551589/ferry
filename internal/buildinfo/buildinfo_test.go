package buildinfo

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
)

func TestGet(t *testing.T) {
	i := Get()
	if i.GoVersion != runtime.Version() {
		t.Errorf("goVersion = %q", i.GoVersion)
	}
	if i.OS != runtime.GOOS || i.Arch != runtime.GOARCH {
		t.Errorf("platform = %s/%s", i.OS, i.Arch)
	}
	if i.Proto != ProtoVersion {
		t.Errorf("proto = %d", i.Proto)
	}
	if i.Version == "" || i.Commit == "" || i.BuildTime == "" {
		t.Errorf("build metadata must never be empty strings: %+v", i)
	}
}

func TestShort(t *testing.T) {
	i := Info{Version: "1.2.3", Commit: "abc123", OS: "linux", Arch: "arm64"}
	got := i.Short()
	want := "1.2.3 (abc123) linux/arm64"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestJSONFieldNames(t *testing.T) {
	b, err := json.Marshal(Get())
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, k := range []string{"version", "commit", "buildTime", "goVersion", "os", "arch", "protoVersion"} {
		if !strings.Contains(s, `"`+k+`"`) {
			t.Errorf("JSON missing key %q: %s", k, s)
		}
	}
}

// ProtoVersion is a wire constant; bumping it is a breaking change that must be
// a deliberate edit, never an accident.
func TestProtoVersionPinned(t *testing.T) {
	if ProtoVersion != 1 {
		t.Fatalf("ProtoVersion = %d; docs/02-协议规范.md specifies 1. "+
			"Changing this breaks compatibility with every shipped client.", ProtoVersion)
	}
}
