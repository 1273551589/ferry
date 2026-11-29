//go:build windows

package testskip

import "testing"

// UnixPermissionSemantics explains why a permission assertion is skipped on
// Windows, in one place so the reason is not retyped (and eventually mis-stated)
// in six test files.
//
// Windows has one file attribute that chmod can influence — read-only — and Go's
// os.Chmod maps anything without write bits to it. Reading a file back with
// os.Stat therefore reports 0666 or 0444, never 0600, and a directory's mode
// never stops a write. Every test that asserts "this file is 0600, nobody else
// can read it" is describing a guarantee Windows does not offer. Skipping is the
// honest answer; asserting a weaker property would look like coverage and be a
// lie.
const UnixPermissionSemantics = "Windows has no Unix file modes; chmod only toggles read-only"

// SkipIfNotUnixPermissionModel skips the current test on Windows.
func SkipIfNotUnixPermissionModel(t *testing.T) {
	t.Skip(UnixPermissionSemantics)
}

// SkipFileLocking skips a test that depends on renaming or deleting a file that
// is currently open. Windows refuses both, which is the operating system, not a
// bug in the code under test.
func SkipFileLocking(t *testing.T) {
	t.Skip("Windows refuses to rename or delete a file that is open")
}
