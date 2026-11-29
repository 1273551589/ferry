// Command ferry moves files between your own devices.
package main

import (
	"fmt"
	"os"

	"github.com/sleep/ferry/internal/errs"
)

func main() {
	if err := newRootCmd().Execute(); err != nil {
		// The command tree runs with SilenceErrors, so printing is our job.
		// err.Error() already carries the code and the hint.
		fmt.Fprintln(os.Stderr, err)
		os.Exit(exitCodeFor(err))
	}
}

// exitCodeFor maps an error onto the documented exit codes (FR-CLI-03):
//
//	0 success, 1 generic, 2 cancelled by user, 3 network,
//	4 verification/validation, 5 permission.
//
// The mapping is a function of the wire code, so the CLI and the protocol
// cannot drift apart.
func exitCodeFor(err error) int {
	if err == nil {
		return 0
	}
	switch errs.CodeOf(err) {
	case errs.CodeTimeout, errs.CodeRelayDown:
		return 3
	case errs.CodeChunkCorrupt, errs.CodeFileHash, errs.CodeFrame,
		errs.CodeProto, errs.CodeUnknownType, errs.CodeNotFound,
		errs.CodePathEscape, errs.CodeIdentity, errs.CodePairCode:
		return 4
	case errs.CodePerm, errs.CodeUnauthorized, errs.CodeQuota:
		return 5
	default:
		return 1
	}
}
