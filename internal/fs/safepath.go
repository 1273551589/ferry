package fs

import (
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/sleep/ferry/internal/errs"
)

// SafeJoin validates an untrusted manifest path. The returned string is NOT a
// capability: use AtomicWriter for writes, never OpenFile on this string after
// validation. Concurrent namespace changes otherwise invalidate any check.
func SafeJoin(base, rel string) (string, error) {
	return safeJoin(base, rel, filepath.Abs, filepath.EvalSymlinks, os.Lstat, filepath.Rel)
}

// Filesystem operations are arguments to allow deterministic race/error tests.
func safeJoin(base, rel string, absPath func(string) (string, error), eval func(string) (string, error), lstat func(string) (os.FileInfo, error), relative func(string, string) (string, error)) (string, error) {
	rel, err := cleanRelative(rel)
	if err != nil {
		return "", err
	}
	// Rule 8: canonical absolute base and containment of existing parents.
	abs, err := absPath(base)
	if err != nil {
		return "", errs.ErrPathEscape.Wrap(err)
	}
	root, err := eval(abs)
	if err != nil {
		return "", errs.ErrPathEscape.Wrap(err)
	}
	current := root
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		current = filepath.Join(current, part)
		// Rule 9: lstat each component, including the final file. Reject ALL links
		// (a conservative subset of the spec), including dangling and internal links.
		st, e := lstat(current)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return "", errs.ErrPathEscape.Wrap(e)
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return "", errs.ErrPathEscape
		}
		// Rule 9b: every component but the last must be a directory.
		//
		// Without this, joining onto a regular file returned a usable-looking path
		// and relied on the eventual open() to report ENOTDIR — which puts the
		// containment guarantee at the mercy of whoever opens the file, and on
		// Windows surfaces as a confusing "Access is denied" much later. The
		// original test caught it only on Windows because that is where an open()
		// under a file path fails differently.
		if i < len(parts)-1 && !st.IsDir() {
			return "", errs.ErrPathEscape.WithHint("a parent component is not a directory")
		}
	}
	parent := filepath.Dir(current)
	for {
		resolved, e := eval(parent)
		if e == nil {
			r, e := relative(root, resolved)
			if e != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
				return "", errs.ErrPathEscape
			}
			break
		}
		if !os.IsNotExist(e) {
			return "", errs.ErrPathEscape.Wrap(e)
		}
		parent = filepath.Dir(parent)
	}
	return current, nil
}

func cleanRelative(rel string) (string, error) {
	// Rule 1: empty, NUL, ASCII control characters, invalid UTF-8.
	if rel == "" || !utf8.ValidString(rel) {
		return "", errs.ErrPathEscape
	}
	for _, c := range rel {
		if c < 0x20 || c == 0x7f {
			return "", errs.ErrPathEscape
		}
	}
	// Rule 2: normalize Windows separators on every platform.
	rel = strings.ReplaceAll(rel, "\\", "/")
	// Rule 3: reject absolute names, including cleaned absolute names.
	if strings.HasPrefix(path.Clean(rel), "/") {
		return "", errs.ErrPathEscape
	}
	for _, part := range strings.Split(rel, "/") {
		// Rule 4: inspect ORIGINAL segments before Clean, which would erase evidence.
		if part == "" || part == "." || part == ".." {
			return "", errs.ErrPathEscape
		}
		// Rule 5: bytes, not runes. Bound the total too (manifest String is u16).
		if len(part) > 255 || len(rel) > 65535 {
			return "", errs.ErrPathEscape
		}
		// Rule 6: Windows reserved stems with arbitrary extensions, case insensitive.
		stem := strings.ToUpper(strings.SplitN(part, ".", 2)[0])
		if reserved(stem) || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return "", errs.ErrPathEscape
		}
		// Rule 7: ADS/drive prefixes rejected everywhere for portable manifests.
		// Encoded separators/dots are rejected literally, never URL-decoded.
		lower := strings.ToLower(part)
		if strings.Contains(part, ":") || strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
			return "", errs.ErrPathEscape
		}
	}
	return rel, nil
}
func reserved(s string) bool {
	if s == "CON" || s == "PRN" || s == "AUX" || s == "NUL" {
		return true
	}
	return len(s) == 4 && (s[:3] == "COM" || s[:3] == "LPT") && s[3] >= '1' && s[3] <= '9'
}
