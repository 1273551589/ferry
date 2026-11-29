package fs

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/sleep/ferry/internal/errs"
)

const PartSuffix = ".ferry-part"

// Filesystem entry points are arguments so that failure branches, which a
// healthy filesystem never reaches, can be exercised deterministically.
// Production callers use the defaults installed here.
var (
	openRootFn = os.OpenRoot
	openSelfFn = func(r *os.Root) (*os.File, error) { return r.Open(".") }
	statFn     = func(f *os.File) (os.FileInfo, error) { return f.Stat() }
)

// AtomicWriter is single-owner. Close aborts; Commit publishes a synced file.
// Parent directories must already exist. A pinned root and parent handle are
// retained for the entire transfer; no write follows a path checked earlier.
type AtomicWriter struct {
	file       *os.File
	root       *os.Root
	parent     *os.Root
	dir        *os.File
	rel, name  string
	parentInfo os.FileInfo
	partInfo   os.FileInfo
	closed     bool
}

func NewAtomicWriter(base, rel string) (*AtomicWriter, error) {
	rel, err := cleanRelative(rel)
	if err != nil {
		return nil, err
	}
	if _, err = SafeJoin(base, rel); err != nil {
		return nil, err
	}
	// Reserve suffix room in the final component.
	if len(path.Base(rel))+len(PartSuffix) > 255 {
		return nil, errs.ErrPathEscape
	}
	root, err := openRootFn(base)
	if err != nil {
		return nil, errs.ErrDiskIO.Wrap(err)
	}
	// Anything opened below is released unless construction completes.
	ok := false
	var parent *os.Root
	var dir, f *os.File
	defer func() {
		if ok {
			return
		}
		if f != nil {
			_ = f.Close()
		}
		if dir != nil {
			_ = dir.Close()
		}
		if parent != nil {
			_ = parent.Close()
		}
		_ = root.Close()
	}()
	if parent, err = root.OpenRoot(path.Dir(rel)); err != nil {
		return nil, errs.ErrPathEscape.Wrap(err)
	}
	if dir, err = openSelfFn(parent); err != nil {
		return nil, errs.ErrDiskIO.Wrap(err)
	}
	info, err := statFn(dir)
	if err != nil {
		return nil, errs.ErrDiskIO.Wrap(err)
	}
	name := path.Base(rel)
	// O_EXCL prevents symlink/hardlink attacks and concurrent writers sharing
	// the same part file. Resume must explicitly validate/open its own part file.
	if f, err = parent.OpenFile(name+PartSuffix, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600); err != nil {
		return nil, errs.ErrDiskIO.Wrap(err)
	}
	// The identity of the part file is captured once, at creation. Commit
	// compares it against what is on disk, which detects replacement without a
	// second stat of the descriptor that could fail independently.
	part, err := f.Stat()
	if err != nil {
		return nil, errs.ErrDiskIO.Wrap(err)
	}
	ok = true
	return &AtomicWriter{file: f, root: root, parent: parent, dir: dir, rel: rel, name: name, parentInfo: info, partInfo: part}, nil
}
func (w *AtomicWriter) Write(p []byte) (int, error) {
	if w.closed {
		return 0, errs.ErrDiskIO.Wrap(os.ErrClosed)
	}
	n, e := w.file.Write(p)
	if e != nil {
		return n, errs.ErrDiskIO.Wrap(e)
	}
	return n, nil
}
func (w *AtomicWriter) Seek(offset int64, whence int) (int64, error) {
	if w.closed {
		return 0, os.ErrClosed
	}
	return w.file.Seek(offset, whence)
}
func (w *AtomicWriter) Truncate(size int64) error {
	if w.closed {
		return os.ErrClosed
	}
	return w.file.Truncate(size)
}
func (w *AtomicWriter) Commit() error {
	if w.closed {
		return errs.ErrDiskIO.Wrap(os.ErrClosed)
	}
	defer w.release()
	if err := w.file.Sync(); err != nil {
		return errs.ErrDiskIO.Wrap(err)
	}
	// Detect a deterministic swap before rename; rename itself uses only the
	// pinned parent and SINGLE component names, never a multi-component relpath.
	st, err := w.root.Stat(path.Dir(w.rel))
	if err != nil || !os.SameFile(st, w.parentInfo) {
		return errs.ErrPathEscape
	}
	// The part name must still refer to the file created for this writer, not an
	// attacker replacement. Local users able to mutate this directory remain
	// privileged.
	b, err := w.parent.Lstat(w.name + PartSuffix)
	if err != nil || !os.SameFile(w.partInfo, b) {
		return errs.ErrPathEscape
	}
	if err := renamePart(w); err != nil {
		return errs.ErrDiskIO.Wrap(err)
	}
	return nil
}
func (w *AtomicWriter) release() {
	w.closed = true
	_ = w.file.Close()
	_ = w.dir.Close()
	_ = w.parent.Close()
	_ = w.root.Close()
}
func (w *AtomicWriter) Close() error {
	if w.closed {
		return nil
	}
	err := w.parent.Remove(w.name + PartSuffix)
	w.release()
	if err != nil {
		return errs.ErrDiskIO.Wrap(err)
	}
	return nil
}

// CleanupParts is intended for daemon startup, before any active transfers.
// WalkDir does not follow symlinks and Root.Remove confines raced deletions.
func CleanupParts(base string, now time.Time) (int, error) {
	r, err := os.OpenRoot(base)
	if err != nil {
		return 0, errs.ErrDiskIO.Wrap(err)
	}
	defer r.Close()
	count := 0
	err = fs.WalkDir(r.FS(), ".", func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), PartSuffix) {
			return nil
		}
		st, e := d.Info()
		if e != nil {
			return e
		}
		if now.Sub(st.ModTime()) <= 24*time.Hour {
			return nil
		}
		if e = r.Remove(p); e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		count++
		return nil
	})
	if err != nil {
		return count, errs.ErrDiskIO.Wrap(err)
	}
	return count, nil
}
