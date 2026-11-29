package fs

import "github.com/sleep/ferry/internal/errs"

// CheckSpace checks available-to-unprivileged-user bytes before creating files.
func CheckSpace(base string, required uint64) error {
	available, err := StatFS(base)
	if err != nil {
		return err
	}
	if required > available {
		return errs.Newf(errs.CodeNoSpace, "need %d additional bytes", required-available)
	}
	return nil
}
