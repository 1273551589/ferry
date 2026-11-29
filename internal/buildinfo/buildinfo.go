// Package buildinfo carries the values that the linker stamps into the binary.
package buildinfo

import "runtime"

// Variables are set via -ldflags at build time. They are variables, not
// constants, precisely so the linker can overwrite them.
var (
	Version   = "dev"
	Commit    = "none"
	BuildTime = "unknown"
)

// Info is the machine-readable description printed by `ferry version --json`.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildTime string `json:"buildTime"`
	GoVersion string `json:"goVersion"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	Proto     int    `json:"protoVersion"`
}

// ProtoVersion is the wire protocol version this build speaks. It lives here
// rather than in the proto package so that `ferry version` can report it
// without linking the whole codec. It MUST match docs/02-协议规范.md.
const ProtoVersion = 1

// Get assembles the current build's info.
func Get() Info {
	return Info{
		Version:   Version,
		Commit:    Commit,
		BuildTime: BuildTime,
		GoVersion: runtime.Version(),
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		Proto:     ProtoVersion,
	}
}

// Short returns a one-line human-readable version string.
func (i Info) Short() string {
	return i.Version + " (" + i.Commit + ") " + i.OS + "/" + i.Arch
}
