//go:build darwin || linux

package fs

import (
	"errors"
	"github.com/sleep/ferry/internal/errs"
	"golang.org/x/sys/unix"
	"os"
)

func renamePart(w *AtomicWriter) error {
	if e := unix.Renameat(int(w.dir.Fd()), w.name+PartSuffix, int(w.dir.Fd()), w.name); e != nil {
		return e
	}
	return w.dir.Sync()
}
func StatFS(base string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(base, &st); err != nil {
		return 0, errs.ErrDiskIO.Wrap(err)
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// DataExtent is a half-open data range; gaps are holes.
type DataExtent struct{ Offset, Length int64 }

// seekFn is the platform seek primitive. It is a variable only so that the
// failure branches (which no healthy filesystem reaches) can be exercised.
var seekFn = unix.Seek

// SparseExtents preserves the file offset. Unsupported filesystems return a
// single dense extent and supported=false, not fabricated sparse metadata.
func SparseExtents(f *os.File) (extents []DataExtent, supported bool, err error) {
	st, e := f.Stat()
	if e != nil {
		return nil, false, errs.ErrDiskIO.Wrap(e)
	}
	pos, e := f.Seek(0, 1)
	if e != nil {
		return nil, false, errs.ErrDiskIO.Wrap(e)
	}
	defer func() {
		_, e := f.Seek(pos, 0)
		if err == nil && e != nil {
			err = errs.ErrDiskIO.Wrap(e)
		}
	}()
	for off := int64(0); off < st.Size(); {
		data, e := seekFn(int(f.Fd()), off, unix.SEEK_DATA)
		if errors.Is(e, unix.ENXIO) {
			break
		}
		if errors.Is(e, unix.EINVAL) || errors.Is(e, unix.ENOTSUP) {
			return []DataExtent{{0, st.Size()}}, false, nil
		}
		if e != nil {
			return nil, false, errs.ErrDiskIO.Wrap(e)
		}
		hole, e := seekFn(int(f.Fd()), data, unix.SEEK_HOLE)
		if e != nil {
			return nil, false, errs.ErrDiskIO.Wrap(e)
		}
		if hole > st.Size() {
			hole = st.Size()
		}
		if hole <= data {
			return nil, false, errs.ErrDiskIO
		}
		extents = append(extents, DataExtent{data, hole - data})
		off = hole
	}
	return extents, true, nil
}
