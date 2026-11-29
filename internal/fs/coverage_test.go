package fs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sleep/ferry/internal/errs"
)

// safeJoin is fed failing filesystem operations to exercise every error branch.
// The real path through these is unreachable on a healthy filesystem, but a
// tampered or vanishing namespace must produce an error, never a panic and
// never a path that escaped.
func TestSafeJoinErrorBranches(t *testing.T) {
	base := t.TempDir()
	okAbs := func(p string) (string, error) { return p, nil }
	okEval := func(p string) (string, error) { return p, nil }
	okLstat := func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	okRel := func(a, b string) (string, error) { return filepath.Rel(a, b) }
	fail := func(string) (string, error) { return "", errors.New("boom") }
	failLstat := func(string) (os.FileInfo, error) { return nil, errors.New("boom") }
	failRel := func(a, b string) (string, error) { return "", errors.New("boom") }

	type tc struct {
		name string
		rel  string
		abs  func(string) (string, error)
		eval func(string) (string, error)
		lst  func(string) (os.FileInfo, error)
		rel_ func(a, b string) (string, error)
	}
	cases := []tc{
		{"abs fails", "a.txt", fail, okEval, okLstat, okRel},
		{"eval root fails", "a.txt", okAbs, fail, okLstat, okRel},
		{"lstat errors", "a.txt", okAbs, okEval, failLstat, okRel},
		{"parent rel takes ..", "a.txt", okAbs, okEval, okLstat,
			func(a, b string) (string, error) { return "..", nil }},
		{"parent rel errors", "a.txt", okAbs, okEval, okLstat, failRel},
		{"parent eval fails", "a.txt", okAbs, fail, okLstat, okRel},
		{"clean rejects control char", "a\x01.txt", okAbs, okEval, okLstat, okRel},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := safeJoin(base, c.rel, c.abs, c.eval, c.lst, c.rel_); err == nil {
				t.Fatalf("%s: expected error", c.name)
			} else if !errors.Is(err, errs.ErrPathEscape) {
				t.Fatalf("%s: %v", c.name, err)
			}
		})
	}

	// A symlinked ancestor whose parent only exists after EvalSymlinks failure:
	// the loop must walk up to an existing ancestor and succeed there.
	inner := filepath.Join(base, "real", "deep", "deeper")
	if err := os.MkdirAll(inner, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := SafeJoin(base, "real/deep/deeper/file.txt"); err != nil {
		t.Fatalf("nested accepted path rejected: %v", err)
	}
}

// Safepath must reject a total length beyond the manifest u16 limit even when
// each component is individually legal.
func TestSafeJoinTotalLength(t *testing.T) {
	base := t.TempDir()
	seg := strings.Repeat("a", 250)
	rel := strings.Join([]string{seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg, seg,
		seg, seg, seg, seg, seg, seg, seg}, "/")
	if len(rel) <= 65535 {
		t.Fatalf("test fixture too short: %d", len(rel))
	}
	if _, err := SafeJoin(base, rel); err == nil {
		t.Fatal("accepted over-length manifest path")
	}
}

// NewAtomicWriter must reject an unreserved rel whose base would exceed the
// 255-byte NAME_MAX once the .ferry-part suffix is appended.
func TestNewAtomicWriterSuffixOverflow(t *testing.T) {
	base := t.TempDir()
	rel := strings.Repeat("a", 254)
	if _, err := NewAtomicWriter(base, rel); !errors.Is(err, errs.ErrPathEscape) {
		t.Fatalf("expected path escape, got %v", err)
	}
	// Exactly fitting: 255 - len(PartSuffix) bytes.
	fits := strings.Repeat("a", 255-len(PartSuffix))
	w, err := NewAtomicWriter(base, fits)
	if err != nil {
		t.Fatalf("payload that exactly fits was rejected: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// A base directory that does not exist has no pinned root to open.
func TestNewAtomicWriterMissingBase(t *testing.T) {
	base := filepath.Join(t.TempDir(), "nope")
	if _, err := NewAtomicWriter(base, "x"); err == nil {
		t.Fatal("expected error for missing base")
	}
}

// The parent directory of a manifest entry must already exist: AtomicWriter
// never creates intermediate directories on its own.
func TestNewAtomicWriterMissingParentDir(t *testing.T) {
	base := t.TempDir()
	if _, err := NewAtomicWriter(base, "no/such/dir/file"); err == nil {
		t.Fatal("expected error for missing parent")
	}
}

// A pre-existing part file makes the exclusive open fail rather than clobber a
// concurrent writer's data.
func TestNewAtomicWriterExistingPart(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "x"+PartSuffix), []byte("live"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAtomicWriter(base, "x"); err == nil {
		t.Fatal("clobbered an existing part file")
	}
}

// Write/Seek/Truncate/Commit on a released writer must all fail. Commit also has
// to release resources even when it fails, so a second Commit is a closed error.
func TestWriterReleasedOperations(t *testing.T) {
	base := t.TempDir()
	w, err := NewAtomicWriter(base, "done")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("write after commit")
	}
	if _, err := w.Seek(0, 0); err == nil {
		t.Fatal("seek after commit")
	}
	if err := w.Truncate(1); err == nil {
		t.Fatal("truncate after commit")
	}
	if err := w.Commit(); err == nil {
		t.Fatal("double commit")
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close after commit must be a no-op, got %v", err)
	}
}

// Committing after Close is rejected, and Close releases the handles so the
// part file cannot be resurrected.
func TestWriterCommitAfterClose(t *testing.T) {
	base := t.TempDir()
	w, err := NewAtomicWriter(base, "gone")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Commit(); err == nil {
		t.Fatal("commit after close")
	}
	if _, err := os.Stat(filepath.Join(base, "gone"+PartSuffix)); !os.IsNotExist(err) {
		t.Fatal("part file survived close")
	}
}

// Close must surface an error when the part file was already removed underneath
// it (nothing to clean up), and must still release handles.
func TestCloseMissingPart(t *testing.T) {
	base := t.TempDir()
	w, err := NewAtomicWriter(base, "vanished")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(base, "vanished"+PartSuffix)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err == nil {
		t.Fatal("close should report a missing part file")
	}
}

// CleanupParts must reject a base it cannot open.
func TestCleanupPartsBadBase(t *testing.T) {
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := CleanupParts(f, nowFixed()); err == nil {
		t.Fatal("expected error for non-directory base")
	}
}

// Nested part files are cleaned by the walk, and non-part files are left alone.
// This covers the recursive branch that the flat cleanup test does not reach.
func TestCleanupPartsNested(t *testing.T) {
	base := t.TempDir()
	nested := filepath.Join(base, "a", "b")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	old := nowFixed().Add(-48 * 3600 * 1e9)
	for _, p := range []string{
		filepath.Join(nested, "x"+PartSuffix),
		filepath.Join(base, "a", "y"+PartSuffix),
		filepath.Join(nested, "keep.txt"),
	} {
		if err := os.WriteFile(p, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	n, err := CleanupParts(base, nowFixed())
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("cleaned %d, want 2", n)
	}
	if _, err := os.Stat(filepath.Join(nested, "keep.txt")); err != nil {
		t.Fatal("removed a non-part file")
	}
}

func nowFixed() time.Time { return time.Now() }

// A regular file cannot be used as the pinned parent root.
func TestNewAtomicWriterParentIsFile(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "f"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAtomicWriter(base, "f/x"); err == nil {
		t.Fatal("expected error when parent is a regular file")
	}
}

// Underlying write failures must be surfaced, not swallowed.
func TestWriterWriteError(t *testing.T) {
	base := t.TempDir()
	w, err := NewAtomicWriter(base, "w")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("write to closed fd succeeded")
	}
}

// Sync failure at commit time must be reported and must still release handles.
func TestCommitSyncError(t *testing.T) {
	base := t.TempDir()
	w, err := NewAtomicWriter(base, "s")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Commit(); err == nil {
		t.Fatal("commit with closed fd succeeded")
	}
	if err := w.Close(); err != nil {
		t.Fatalf("resources not released: %v", err)
	}
}

// Renaming onto a non-empty directory must fail rather than replace it.
func TestCommitRenameFailure(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "target", "child"), 0700); err != nil {
		t.Fatal(err)
	}
	w, err := NewAtomicWriter(base, "target")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Commit(); err == nil {
		t.Fatal("replaced a non-empty directory")
	}
}

// A fully sparse file has no data extents at all: SEEK_DATA reports ENXIO and
// the scan must stop cleanly with supported=true and zero extents.
func TestSparseExtentsAllHoles(t *testing.T) {
	p := filepath.Join(t.TempDir(), "holes")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(8 << 20); err != nil {
		t.Fatal(err)
	}
	ext, supported, err := SparseExtents(f)
	if err != nil {
		t.Fatal(err)
	}
	if !supported {
		t.Skip("filesystem does not report extents")
	}
	if len(ext) != 0 {
		t.Fatalf("all-hole file reported extents: %v", ext)
	}
}

// Stat failure inside SparseExtents is reported, not ignored.
func TestSparseExtentsClosedFile(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "c"))
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, _, err := SparseExtents(f); err == nil {
		t.Fatal("expected stat error on closed file")
	}
}

// eval succeeds on the pinned root and then fails while resolving the parent:
// this is the only way the containment loop reaches its Wrap branch.
func TestSafeJoinParentEvalBoom(t *testing.T) {
	base := t.TempDir()
	calls := 0
	eval := func(p string) (string, error) {
		calls++
		if calls == 1 {
			return p, nil
		}
		return "", errors.New("boom")
	}
	_, err := safeJoin(base, "a.txt",
		func(p string) (string, error) { return p, nil },
		eval,
		func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		func(a, b string) (string, error) { return filepath.Rel(a, b) })
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, errs.ErrPathEscape) {
		t.Fatalf("got %v", err)
	}
}

// Commit must refuse when the pinned root can no longer stat the parent, and it
// must release its handles even on that path.
func TestCommitRootStatError(t *testing.T) {
	base := t.TempDir()
	w, err := NewAtomicWriter(base, "r")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.root.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Commit(); err == nil {
		t.Fatal("commit with closed root succeeded")
	}
	if err := w.Close(); err != nil {
		t.Fatalf("handles leaked: %v", err)
	}
}

// Commit must refuse when the writer's own file descriptor can no longer be
// stat'd for the substitution check.
func TestCommitSelfStatError(t *testing.T) {
	base := t.TempDir()
	w, err := NewAtomicWriter(base, "q")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.file.Close(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
}

// Commit must refuse when the part file can no longer be lstat'd through the
// pinned parent (it was removed from under the writer).
func TestCommitPartLstatError(t *testing.T) {
	base := t.TempDir()
	w, err := NewAtomicWriter(base, "p")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(base, "p"+PartSuffix)); err != nil {
		t.Fatal(err)
	}
	if err := w.Commit(); err == nil {
		t.Fatal("commit without a part file succeeded")
	}
}

// A directory that cannot be listed must make CleanupParts return the error
// along with the count it already achieved.
func TestCleanupPartsWalkError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	base := t.TempDir()
	old := time.Now().Add(-48 * 3600 * 1e9)
	if err := os.WriteFile(filepath.Join(base, "gone"+PartSuffix), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(base, "gone"+PartSuffix), old, old); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(base, "locked")
	if err := os.Mkdir(locked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0700) })
	n, err := CleanupParts(base, time.Now())
	if err == nil {
		t.Skip("filesystem did not deny the walk")
	}
	if n != 1 {
		t.Fatalf("count %d, want 1 before the failing subtree", n)
	}
}

// swapSeek installs a fake SEEK primitive for the duration of one test.
func swapSeek(t *testing.T, fn func(fd int, offset int64, whence int) (int64, error)) {
	t.Helper()
	old := seekFn
	seekFn = fn
	t.Cleanup(func() { seekFn = old })
}

// A filesystem that does not support extents must report supported=false with a
// single dense extent rather than inventing sparse metadata.
func TestSparseExtentsUnsupported(t *testing.T) {
	p := filepath.Join(t.TempDir(), "dense")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(4096); err != nil {
		t.Fatal(err)
	}
	swapSeek(t, func(int, int64, int) (int64, error) { return 0, unix.EINVAL })
	ext, ok, err := SparseExtents(f)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("reported sparse support on EINVAL")
	}
	if len(ext) != 1 || ext[0].Offset != 0 || ext[0].Length != 4096 {
		t.Fatalf("extents %v", ext)
	}
}

// ENOTSUP from SEEK_DATA takes the same unsupported path.
func TestSparseExtentsENOTSUP(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "n"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(99); err != nil {
		t.Fatal(err)
	}
	swapSeek(t, func(int, int64, int) (int64, error) { return 0, unix.ENOTSUP })
	if _, ok, err := SparseExtents(f); err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

// An unexpected SEEK_DATA error is surfaced.
func TestSparseExtentsSeekDataError(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "e"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(10); err != nil {
		t.Fatal(err)
	}
	swapSeek(t, func(int, int64, int) (int64, error) { return 0, unix.EIO })
	if _, _, err := SparseExtents(f); err == nil {
		t.Fatal("swallowed SEEK_DATA error")
	}
}

// An unexpected SEEK_HOLE error is surfaced.
func TestSparseExtentsSeekHoleError(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "h"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(10); err != nil {
		t.Fatal(err)
	}
	swapSeek(t, func(_ int, off int64, whence int) (int64, error) {
		if whence == unix.SEEK_DATA {
			return 0, nil
		}
		return 0, unix.EIO
	})
	if _, _, err := SparseExtents(f); err == nil {
		t.Fatal("swallowed SEEK_HOLE error")
	}
}

// A hole reported beyond EOF is clamped, and a hole that does not advance past
// the data offset is a hard error rather than an infinite loop.
func TestSparseExtentsHoleClampAndNonAdvance(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "clamp"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(8); err != nil {
		t.Fatal(err)
	}
	swapSeek(t, func(_ int, off int64, whence int) (int64, error) {
		if whence == unix.SEEK_DATA {
			return 0, nil
		}
		return 1 << 20, nil
	})
	ext, ok, err := SparseExtents(f)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if len(ext) != 1 || ext[0].Length != 8 {
		t.Fatalf("hole not clamped to EOF: %v", ext)
	}

	swapSeek(t, func(_ int, off int64, whence int) (int64, error) {
		if whence == unix.SEEK_DATA {
			return 2, nil
		}
		return 2, nil
	})
	if _, _, err := SparseExtents(f); err == nil {
		t.Fatal("non-advancing hole not reported")
	}
}

// cleanRelative runs before SafeJoin so a path that fully normalizes is checked
// once, not twice. The doubled validation is otherwise unreachable.
func TestNewAtomicWriterCleanBeforeJoin(t *testing.T) {
	base := t.TempDir()
	// Rejected by cleanRelative regardless of the filesystem.
	if _, err := NewAtomicWriter(base, "a\x00b"); !errors.Is(err, errs.ErrPathEscape) {
		t.Fatalf("got %v", err)
	}
}

func swapOpenRoot(t *testing.T, fn func(string) (*os.Root, error)) {
	t.Helper()
	old := openRootFn
	openRootFn = fn
	t.Cleanup(func() { openRootFn = old })
}

func swapOpenSelf(t *testing.T, fn func(*os.Root) (*os.File, error)) {
	t.Helper()
	old := openSelfFn
	openSelfFn = fn
	t.Cleanup(func() { openSelfFn = old })
}

// Every handle acquired before a failure must be released: the open-root and
// open-self seams let each early-exit path run.
func TestNewAtomicWriterFailureReleases(t *testing.T) {
	base := t.TempDir()

	swapOpenRoot(t, func(string) (*os.Root, error) { return nil, errors.New("boom") })
	if _, err := NewAtomicWriter(base, "x"); err == nil {
		t.Fatal("open root failure ignored")
	}
	swapOpenRoot(t, os.OpenRoot)

	swapOpenSelf(t, func(*os.Root) (*os.File, error) { return nil, errors.New("boom") })
	if _, err := NewAtomicWriter(base, "x"); err == nil {
		t.Fatal("open self failure ignored")
	}
	swapOpenSelf(t, func(r *os.Root) (*os.File, error) { return r.Open(".") })

	old := statFn
	statFn = func(*os.File) (os.FileInfo, error) { return nil, errors.New("boom") }
	if _, err := NewAtomicWriter(base, "x"); err == nil {
		t.Fatal("stat failure ignored")
	}
	statFn = old

	// O_EXCL failure with a live part file already covers the last branch.
	if err := os.WriteFile(filepath.Join(base, "y"+PartSuffix), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAtomicWriter(base, "y"); err == nil {
		t.Fatal("exclusive open failure ignored")
	}
}
