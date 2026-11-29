//go:build windows

package fs

import (
	"github.com/sleep/ferry/internal/errs"
	"golang.org/x/sys/windows"
	"os"
	"path/filepath"
)

func renamePart(w *AtomicWriter) error {
	if _, e := SafeJoin(w.root.Name(), w.rel); e != nil {
		return e
	}
	// Windows fallback: close before MoveFileEx (handles do not share delete).
	if e := w.file.Close(); e != nil {
		return e
	}
	a, e := windows.UTF16PtrFromString(filepath.Join(w.parent.Name(), w.name+PartSuffix))
	if e != nil {
		return e
	}
	b, e := windows.UTF16PtrFromString(filepath.Join(w.parent.Name(), w.name))
	if e != nil {
		return e
	}
	return windows.MoveFileEx(a, b, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}
func StatFS(base string) (uint64, error) {
	p, e := windows.UTF16PtrFromString(base)
	if e != nil {
		return 0, errs.ErrPathEscape.Wrap(e)
	}
	var free, total, all uint64
	e = windows.GetDiskFreeSpaceEx(p, &free, &total, &all)
	if e != nil {
		return 0, errs.ErrDiskIO.Wrap(e)
	}
	return free, nil
}

type DataExtent struct{ Offset, Length int64 }

func SparseExtents(f *os.File) ([]DataExtent, bool, error) {
	st, e := f.Stat()
	if e != nil {
		return nil, false, errs.ErrDiskIO.Wrap(e)
	}
	return []DataExtent{{0, st.Size()}}, false, nil
}
