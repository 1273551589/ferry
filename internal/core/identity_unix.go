//go:build darwin || linux || freebsd || netbsd || openbsd

package core

import (
	"os"
	"syscall"
)

// fileIdentity returns the device and inode that identify a directory on this
// filesystem. A symlink loop revisits the same pair, which is how the walk
// detects it without a depth limit that would also reject legitimate deep trees.
func fileIdentity(info os.FileInfo) (uint64, uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}
