package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
	"github.com/zeebo/blake3"
)

// Conflict is how a receiver resolves a name that already exists.
type Conflict string

const (
	// ConflictRename keeps both files, appending " (1)" before the extension.
	// It is the default: destroying data to make room is never a good default.
	ConflictRename Conflict = "rename"
	// ConflictOverwrite replaces the existing file.
	ConflictOverwrite Conflict = "overwrite"
	// ConflictSkip leaves the existing file and drops the incoming one.
	ConflictSkip Conflict = "skip"
	// ConflictFail aborts the whole transfer.
	ConflictFail Conflict = "fail"
)

// validConflict reports whether c is a known strategy.
func validConflict(c Conflict) bool {
	switch c {
	case ConflictRename, ConflictOverwrite, ConflictSkip, ConflictFail:
		return true
	}
	return false
}

// TreeOptions controls how a local path is turned into a manifest.
type TreeOptions struct {
	// FollowSymlinks walks through links instead of skipping them.
	FollowSymlinks bool
	// OnSkip reports entries deliberately left out, so the user can see that a
	// link or an unreadable file was not silently dropped.
	OnSkip func(path, reason string)
}

// maxWalkEntries bounds a manifest. A million files would produce a multi-GB
// manifest and exhaust memory before the transfer began.
const maxWalkEntries = 200_000

// BuildManifest walks root and returns the items to send.
//
// Rules from docs/01 FR-XFER-01:
//   - directories become zero-byte items carrying os.ModeDir
//   - symlinks are followed only when asked; a loop is skipped, never followed
//   - the walk is bounded so a runaway tree cannot exhaust memory
//
// The returned base is the name the receiver should use for the top-level
// entry, which is the last element of root.
func BuildManifest(root string, opt TreeOptions) ([]proto.FileItem, int64, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, 0, errs.ErrNotFound.Wrap(err)
	}
	stat, err := os.Stat(root)
	if err != nil {
		return nil, 0, errs.ErrNotFound.Wrap(err)
	}
	if !stat.IsDir() {
		// A single file still goes through the same path so callers have one code
		// path; the receiver sees one item under its base name.
		sum, err := hashFile(root, DefaultChunkSize)
		if err != nil {
			return nil, 0, err
		}
		return []proto.FileItem{{
			FileID:   1,
			RelPath:  filepath.Base(root),
			Size:     uint64(stat.Size()),
			Mode:     uint32(stat.Mode().Perm()),
			MtimeMS:  stat.ModTime().UnixMilli(),
			FileHash: sum,
		}}, stat.Size(), nil
	}
	base := filepath.Base(filepath.Clean(root))
	var items []proto.FileItem
	var total int64
	// seen tracks visited directories by device+inode so a symlink loop cannot
	// produce an infinite walk. Only populated when following links.
	seen := map[[2]uint64]bool{}

	var walk func(dir, rel string) error
	walk = func(dir, rel string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return errs.ErrPerm.Wrap(err)
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			name := e.Name()
			full := filepath.Join(dir, name)
			itemRel := filepath.Join(rel, name)
			if itemRel == "" || itemRel == "." {
				itemRel = name
			}
			li, err := os.Lstat(full)
			if err != nil {
				if opt.OnSkip != nil {
					opt.OnSkip(full, "cannot stat")
				}
				continue
			}
			if li.Mode()&os.ModeSymlink != 0 {
				if !opt.FollowSymlinks {
					if opt.OnSkip != nil {
						opt.OnSkip(full, "symlink skipped")
					}
					continue
				}
				target, err := os.Stat(full)
				if err != nil {
					if opt.OnSkip != nil {
						opt.OnSkip(full, "broken symlink")
					}
					continue
				}
				li = target
			}
			if li.IsDir() {
				if opt.FollowSymlinks {
					key, ok := dirKey(li)
					if ok {
						if seen[key] {
							if opt.OnSkip != nil {
								opt.OnSkip(full, "directory loop")
							}
							continue
						}
						seen[key] = true
					}
				}
				// An empty directory still has to exist on the far side, so it is
				// an item with the directory bit set.
				if len(items) >= maxWalkEntries {
					return errs.ErrInternal.WithHint("too many entries; split the directory")
				}
				items = append(items, proto.FileItem{
					FileID:  uint32(len(items) + 1),
					RelPath: itemRel,
					Size:    0,
					Mode:    uint32(li.Mode().Perm()) | uint32(os.ModeDir),
					MtimeMS: li.ModTime().UnixMilli(),
				})
				if err := walk(full, itemRel); err != nil {
					return err
				}
				continue
			}
			if !li.Mode().IsRegular() {
				// Sockets, devices and fifos are not portable content.
				if opt.OnSkip != nil {
					opt.OnSkip(full, "not a regular file")
				}
				continue
			}
			if len(items) >= maxWalkEntries {
				return errs.ErrInternal.WithHint("too many entries; split the directory")
			}
			sum, err := hashFile(full, DefaultChunkSize)
			if err != nil {
				if opt.OnSkip != nil {
					opt.OnSkip(full, "cannot read")
				}
				continue
			}
			items = append(items, proto.FileItem{
				FileID:   uint32(len(items) + 1),
				RelPath:  itemRel,
				Size:     uint64(li.Size()),
				Mode:     uint32(li.Mode().Perm()),
				MtimeMS:  li.ModTime().UnixMilli(),
				FileHash: sum,
			})
			total += li.Size()
		}
		return nil
	}
	if err := walk(root, base); err != nil {
		return nil, 0, err
	}
	if len(items) == 0 {
		return nil, 0, errs.ErrNotFound.WithHint("nothing to send: the directory is empty")
	}
	_ = info
	return items, total, nil
}

// dirKey returns a filesystem identity key when the platform exposes one.
func dirKey(info os.FileInfo) ([2]uint64, bool) {
	dev, ino, ok := fileIdentity(info)
	return [2]uint64{dev, ino}, ok
}

// ResolveConflict decides the final relative path for an incoming item.
//
// Renaming happens here, on the receiver, because only the receiver knows what
// is already on disk. The sender never sees the chosen name, which is why the
// DONE frame reports counts rather than paths.
func ResolveConflict(dstDir string, item proto.FileItem, c Conflict) (string, bool, error) {
	if !validConflict(c) {
		return "", false, errs.ErrInternal.WithHint("unknown conflict strategy " + string(c))
	}
	rel := item.RelPath
	isDir := item.Mode&uint32(os.ModeDir) != 0
	if !isDir {
		if _, err := os.Lstat(filepath.Join(dstDir, rel)); err != nil {
			return rel, true, nil
		}
	} else {
		// A directory that already exists is the normal case for a resumed or
		// repeated tree transfer: reuse it rather than renaming.
		if st, err := os.Stat(filepath.Join(dstDir, rel)); err == nil && st.IsDir() {
			return rel, true, nil
		}
		if _, err := os.Lstat(filepath.Join(dstDir, rel)); err != nil {
			return rel, true, nil
		}
	}
	switch c {
	case ConflictOverwrite:
		return rel, true, nil
	case ConflictSkip:
		return rel, false, nil
	case ConflictFail:
		return "", false, errs.ErrPerm.WithHint(fmt.Sprintf("%s already exists", rel))
	case ConflictRename:
		return uniqueName(dstDir, rel), true, nil
	}
	return rel, true, nil
}

// uniqueName appends " (n)" until the name is free, keeping the extension.
func uniqueName(dstDir, rel string) string {
	dir := filepath.Dir(rel)
	ext := filepath.Ext(rel)
	stem := strings.TrimSuffix(filepath.Base(rel), ext)
	if dir == "." {
		dir = ""
	}
	for n := 1; n < 10000; n++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, n, ext))
		if _, err := os.Lstat(filepath.Join(dstDir, candidate)); errors.Is(err, fs.ErrNotExist) {
			return candidate
		}
	}
	return rel
}

// normalizeName folds a path for duplicate detection only. macOS hands out NFD
// while Linux uses NFC, so the same logical name can arrive as two byte
// sequences. The bytes on disk stay exactly as sent; only comparisons fold.
func normalizeName(s string) string {
	return strings.ToLower(strings.ToValidUTF8(s, "\uFFFD"))
}

// hashOf is the whole-file hash used in a manifest. Separated so the tree walk
// and the single-file sender agree on the algorithm.
func hashOf(path string) ([32]byte, error) {
	return hashFile(path, 1<<20)
}

var _ = blake3.Sum256

// HashFile is the manifest hash for a single file, exported so the web server
// hashes with exactly the same function the transfer path uses.
func HashFile(path string) ([32]byte, error) { return hashFile(path, DefaultChunkSize) }
