//go:build windows

package core

import "os"

// fileIdentity is unavailable on Windows in portable Go. The walk falls back to
// skipping a directory it has already visited by path, which catches the loops
// that actually occur (a link pointing at an ancestor) at the cost of not
// detecting two hard-linked directories.
func fileIdentity(os.FileInfo) (uint64, uint64, bool) { return 0, 0, false }
