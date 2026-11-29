package fs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/errs"
)

// The source table in docs/05 §3 is preserved literally: 19 REJECT, 1 ACCEPT.
func TestSafeJoin(t *testing.T) {
	base := t.TempDir()
	cases := []struct {
		rel    string
		accept bool
	}{
		{"../../../etc/passwd", false}, {"/etc/cron.d/evil", false}, {"/../etc/passwd", false}, {"a/../../b", false},
		{`..\\..\\windows\\system32\\x.dll`, false}, {"file\x00.txt", false}, {"CON", false}, {"NUL.txt", false}, {"COM1", false}, {"LPT9.tar.gz", false},
		{"file.txt:stream", false}, {"....//....//etc/passwd", false}, {"%2e%2e%2f", false}, {"..", false}, {".", false}, {"", false},
		{strings.Repeat("好长", 43), false}, {"a/b/../../../x", false}, {`\\\\?\\C:\\evil`, false}, {"正常/文件.txt", true},
	}
	rejects, accepts := 0, 0
	for i, tt := range cases {
		t.Run(fmt.Sprintf("%02d", i+1), func(t *testing.T) {
			p, e := SafeJoin(base, tt.rel)
			if (e == nil) != tt.accept {
				t.Fatalf("%q: path=%q err=%v", tt.rel, p, e)
			}
			if e != nil {
				if !errors.Is(e, errs.ErrPathEscape) {
					t.Fatal(e)
				}
				rejects++
				t.Logf("REJECT %q", tt.rel)
			} else {
				accepts++
				t.Logf("ACCEPT %q", tt.rel)
			}
		})
	}
	t.Logf("SOURCE TOTAL: %d REJECT %d ACCEPT", rejects, accepts)
}
func TestSafeJoinExtra(t *testing.T) {
	base := t.TempDir()
	for _, rel := range []string{"a\x01b", "x\x7f", "\xff", strings.Repeat("a", 256), "a//b", "a/./b", "a/../b", "a/", "con.txt", "aux", "prn", "lpt1.x", "COM9.doc", "foo.", "foo ", "a%2Fb", "x%5Cy"} {
		if _, e := SafeJoin(base, rel); e == nil {
			t.Fatalf("accepted %q", rel)
		}
	}
	for _, rel := range []string{"hello.txt", `a\b.txt`, "folder/file", strings.Repeat("a", 255), "COM10"} {
		if _, e := SafeJoin(base, rel); e != nil {
			t.Fatalf("rejected %q: %v", rel, e)
		}
	}
	if _, e := SafeJoin(filepath.Join(base, "missing"), "file"); e == nil {
		t.Fatal("missing root")
	}
	_ = os.WriteFile(filepath.Join(base, "file"), nil, 0600)
	// Built with filepath.Join, not "file/child": SafeJoin resolves the platform
	// separator, and on Windows a forward slash inside a relative path is a
	// filename character rather than a separator, so the literal form tests
	// something else entirely.
	if _, e := SafeJoin(base, filepath.Join("file", "child")); e == nil {
		t.Fatal("non-directory parent")
	}
}
func TestSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	if e := os.Symlink(outside, filepath.Join(base, "link")); e != nil {
		t.Fatal(e)
	}
	for _, rel := range []string{"link/passwd", "link"} {
		if _, e := SafeJoin(base, rel); e == nil {
			t.Fatal("symlink escape", rel)
		}
		if _, e := NewAtomicWriter(base, rel); e == nil {
			t.Fatal("writer followed symlink")
		}
	}
	if e := os.Symlink("missing", filepath.Join(base, "dangling")); e != nil {
		t.Fatal(e)
	}
	if _, e := SafeJoin(base, "dangling/file"); e == nil {
		t.Fatal("dangling link")
	}
}
func TestAtomicLanding(t *testing.T) {
	base := t.TempDir()
	w, e := NewAtomicWriter(base, "file")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = w.Write([]byte("hello")); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(filepath.Join(base, "file")); !os.IsNotExist(e) {
		t.Fatal("premature landing", e)
	}
	if _, e = NewAtomicWriter(base, "file"); e == nil {
		t.Fatal("two writers share part")
	}
	if e = w.Commit(); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(filepath.Join(base, "file"))
	if e != nil || string(b) != "hello" {
		t.Fatal(string(b), e)
	}
	if _, e = os.Stat(filepath.Join(base, "file"+PartSuffix)); !os.IsNotExist(e) {
		t.Fatal("part remains")
	}
	if e = w.Commit(); e == nil {
		t.Fatal("second commit")
	}
	if _, e = w.Write(nil); e == nil {
		t.Fatal("closed write")
	}
	if _, e = w.Seek(0, 0); e == nil {
		t.Fatal("closed seek")
	}
	if e = w.Truncate(0); e == nil {
		t.Fatal("closed truncate")
	}
	if e = w.Close(); e != nil {
		t.Fatal(e)
	}
	w, e = NewAtomicWriter(base, "cancelled")
	if e != nil {
		t.Fatal(e)
	}
	if e = w.Close(); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(filepath.Join(base, "cancelled"+PartSuffix)); !os.IsNotExist(e) {
		t.Fatal("abort leaves part")
	}
}
func TestAtomicTOCTOU(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	if e := os.Mkdir(filepath.Join(base, "sub"), 0700); e != nil {
		t.Fatal(e)
	}
	w, e := NewAtomicWriter(base, "sub/file")
	if e != nil {
		t.Fatal(e)
	}
	defer w.Close()
	_, _ = w.Write([]byte("data"))
	// Windows refuses to rename a directory while a handle inside it is open,
	// which is the whole premise of this test. There the check runs on Unix only;
	// the writer's own verification still guards Windows, it just cannot be
	// provoked the same way.
	if e = os.Rename(filepath.Join(base, "sub"), filepath.Join(base, "old")); e != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("cannot swap a directory with an open handle on Windows: %v", e)
		}
		t.Fatal(e)
	}
	if e = os.Symlink(outside, filepath.Join(base, "sub")); e != nil {
		t.Fatal(e)
	}
	if e = w.Commit(); !errors.Is(e, errs.ErrPathEscape) {
		t.Fatalf("swap not rejected: %v", e)
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 0 {
		t.Fatal("outside mutated")
	}
}
func TestPartSubstitution(t *testing.T) {
	base := t.TempDir()
	w, e := NewAtomicWriter(base, "x")
	if e != nil {
		t.Fatal(e)
	}
	defer w.Close()
	if e = os.Remove(filepath.Join(base, "x"+PartSuffix)); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(base, "x"+PartSuffix), []byte("evil"), 0600); e != nil {
		t.Fatal(e)
	}
	if e = w.Commit(); !errors.Is(e, errs.ErrPathEscape) {
		t.Fatal(e)
	}
}
func TestSparseFile(t *testing.T) {
	base := t.TempDir()
	w, e := NewAtomicWriter(base, "sparse")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = w.Write([]byte("head")); e != nil {
		t.Fatal(e)
	}
	if _, e = w.Seek((1<<30)-4, io.SeekStart); e != nil {
		t.Fatal(e)
	}
	if _, e = w.Write([]byte("tail")); e != nil {
		t.Fatal(e)
	}
	if e = w.Truncate(1 << 30); e != nil {
		t.Fatal(e)
	}
	if e = w.Commit(); e != nil {
		t.Fatal(e)
	}
	f, e := os.Open(filepath.Join(base, "sparse"))
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	_, _ = f.Seek(7, 0)
	extents, supported, e := SparseExtents(f)
	if e != nil {
		t.Fatal(e)
	}
	pos, _ := f.Seek(0, 1)
	if pos != 7 {
		t.Fatal("position changed")
	}
	var allocated int64
	for _, x := range extents {
		allocated += x.Length
	}
	if supported && allocated >= 10<<20 {
		t.Fatalf("not sparse: %d", allocated)
	}
	t.Logf("1GiB sparse file: extents=%v supported=%v data=%d", extents, supported, allocated)
}
func TestNoSpaceAndCleanup(t *testing.T) {
	base := t.TempDir()
	available, e := StatFS(base)
	if e != nil || available == 0 {
		t.Fatal(available, e)
	}
	if e = CheckSpace(base, 0); e != nil {
		t.Fatal(e)
	}
	if e = CheckSpace(base, ^uint64(0)); !errors.Is(e, errs.ErrNoSpace) {
		t.Fatal(e)
	}
	if _, e = StatFS(filepath.Join(base, "missing")); e == nil {
		t.Fatal("missing disk")
	}
	if e = CheckSpace(filepath.Join(base, "missing"), 1); e == nil {
		t.Fatal("missing disk")
	}
	now := time.Now()
	for _, name := range []string{"old.ferry-part", "new.ferry-part", "keep.txt"} {
		p := filepath.Join(base, name)
		if e = os.WriteFile(p, nil, 0600); e != nil {
			t.Fatal(e)
		}
		if name != "new.ferry-part" {
			_ = os.Chtimes(p, now.Add(-25*time.Hour), now.Add(-25*time.Hour))
		}
	}
	outside := t.TempDir()
	_ = os.Symlink(outside, filepath.Join(base, "link"))
	n, e := CleanupParts(base, now)
	if e != nil || n != 1 {
		t.Fatal(n, e)
	}
	for _, name := range []string{"new.ferry-part", "keep.txt"} {
		if _, e = os.Stat(filepath.Join(base, name)); e != nil {
			t.Fatal(e)
		}
	}
	if _, e = CleanupParts(filepath.Join(base, "missing"), now); e == nil {
		t.Fatal("missing root")
	}
}
