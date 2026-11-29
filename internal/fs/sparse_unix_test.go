//go:build darwin || linux

package fs

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// swapSeek installs a fake SEEK primitive for the duration of one test.
func swapSeek(t *testing.T, fn func(fd int, offset int64, whence int) (int64, error)) {
	t.Helper()
	old := seekFn
	seekFn = fn
	t.Cleanup(func() { seekFn = old })
}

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
