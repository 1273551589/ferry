//go:build !windows

package testskip

import "testing"

// On Unix these tests run: the permission model they assert is the one this
// platform actually has.

// UnixPermissionSemantics mirrors the Windows file so callers compile on every
// platform with the same import.
const UnixPermissionSemantics = "Windows has no Unix file modes; chmod only toggles read-only"

// SkipIfNotUnixPermissionModel is a no-op off Windows.
func SkipIfNotUnixPermissionModel(t *testing.T) {}

// SkipFileLocking is a no-op off Windows.
func SkipFileLocking(t *testing.T) {}
