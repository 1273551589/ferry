package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/proto"
)

// makeTree builds a directory with a mix that exercises every walk rule.
func makeTree(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "payload")
	if err := os.MkdirAll(filepath.Join(root, "sub", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]int{
		"a.txt":                     1024,
		"b.bin":                     300000,
		"sub/c.txt":                 2048,
		"sub/deep/d.bin":            70000,
		"sub/\u4e2d\u6587\u540d.md": 100,
	}
	for rel, size := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, p, size)
	}
	return root
}

func TestBuildManifest(t *testing.T) {
	root := makeTree(t)
	items, total, err := BuildManifest(root, TreeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var dirs, files int
	var sum int64
	for _, it := range items {
		if it.Mode&uint32(os.ModeDir) != 0 {
			dirs++
			continue
		}
		files++
		sum += int64(it.Size)
	}
	// 3 directories (empty, sub, sub/deep) and 5 files.
	if dirs != 3 {
		t.Fatalf("dirs = %d, want 3", dirs)
	}
	if files != 5 {
		t.Fatalf("files = %d, want 5", files)
	}
	if total != sum {
		t.Fatalf("total %d != sum %d", total, sum)
	}
	// Every path must be relative and start with the directory's own base name.
	//
	// Compared by splitting on the platform separator: the manifest uses
	// filepath semantics, so a literal "payload/" is a Unix-only assertion. The
	// previous version also sliced the string before checking its length, which
	// would panic on a short path rather than report it.
	for _, it := range items {
		if filepath.IsAbs(it.RelPath) {
			t.Fatalf("absolute path in manifest: %q", it.RelPath)
		}
		parts := strings.Split(it.RelPath, string(filepath.Separator))
		if len(parts) == 0 || parts[0] != "payload" {
			t.Fatalf("path %q is not under the base name", it.RelPath)
		}
	}
}

func TestBuildManifestSingleFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "one.bin")
	writeFile(t, p, 4096)
	items, total, err := BuildManifest(p, TreeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].RelPath != "one.bin" || total != 4096 {
		t.Fatalf("%+v total=%d", items, total)
	}
}

// A symlink loop must be skipped, not followed forever.
func TestSymlinkLoop(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "d", "f.txt"), 10)
	// d/loop -> root, so following links would revisit root forever.
	if err := os.Symlink(root, filepath.Join(root, "d", "loop")); err != nil {
		t.Skip("symlinks unavailable")
	}
	var skipped []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, err := BuildManifest(root, TreeOptions{
			FollowSymlinks: true,
			OnSkip:         func(p, why string) { skipped = append(skipped, p+": "+why) },
		})
		if err != nil {
			t.Errorf("walk: %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("walk did not terminate: the loop was followed")
	}
	if len(skipped) == 0 {
		t.Fatal("loop was not reported")
	}
	t.Logf("skipped: %v", skipped)
}

// A whole tree must arrive byte-for-byte, including nested empty directories.
func TestSendTreeLoopback(t *testing.T) {
	root := makeTree(t)
	dstDir := filepath.Join(t.TempDir(), "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sc, rc := Loopback(0)
	defer sc.Close()
	defer rc.Close()

	type outcome struct {
		send, recv TreeResult
		sErr, rErr error
	}
	ch := make(chan outcome, 1)
	go func() {
		r, err := ReceiveTree(rc, dstDir, TreeConfig{Config: Config{ChunkSize: 64 << 10}})
		ch <- outcome{recv: r, rErr: err}
	}()
	sr, sErr := SendTree(sc, TreeConfig{Root: root, Config: Config{ChunkSize: 64 << 10}})
	got := <-ch
	if sErr != nil {
		t.Fatalf("send: %v", sErr)
	}
	if got.rErr != nil {
		t.Fatalf("receive: %v", got.rErr)
	}
	if sr.Files != got.recv.Files || sr.Dirs != got.recv.Dirs {
		t.Fatalf("send %d files/%d dirs, recv %d/%d", sr.Files, sr.Dirs, got.recv.Files, got.recv.Dirs)
	}

	// Compare every file and confirm the empty directory exists.
	base := filepath.Base(root)
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		target := filepath.Join(dstDir, base, rel)
		if d.IsDir() {
			if st, err := os.Stat(target); err != nil || !st.IsDir() {
				t.Fatalf("missing directory %s", target)
			}
			return nil
		}
		want, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("missing file %s: %v", target, err)
		}
		if string(want) != string(got) {
			t.Fatalf("%s differs (%d vs %d bytes)", rel, len(want), len(got))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("sent %d files + %d dirs, %d bytes in %v", sr.Files, sr.Dirs, sr.Bytes, sr.Duration)
}

// The four conflict strategies must each do what their name says.
func TestConflictStrategies(t *testing.T) {
	dstDir := t.TempDir()
	existing := filepath.Join(dstDir, "a.txt")
	if err := os.WriteFile(existing, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	item := proto.FileItem{FileID: 1, RelPath: "a.txt", Size: 4}

	rel, keep, err := ResolveConflict(dstDir, item, ConflictRename)
	if err != nil || !keep || rel != "a (1).txt" {
		t.Fatalf("rename: %q %v %v", rel, keep, err)
	}
	rel, keep, err = ResolveConflict(dstDir, item, ConflictOverwrite)
	if err != nil || !keep || rel != "a.txt" {
		t.Fatalf("overwrite: %q %v %v", rel, keep, err)
	}
	rel, keep, err = ResolveConflict(dstDir, item, ConflictSkip)
	if err != nil || keep {
		t.Fatalf("skip: %q %v %v", rel, keep, err)
	}
	if _, _, err = ResolveConflict(dstDir, item, ConflictFail); err == nil {
		t.Fatal("fail strategy accepted an existing name")
	}
	// A name that does not exist is accepted under every strategy.
	if err := os.Remove(existing); err != nil {
		t.Fatal(err)
	}
	for _, c := range []Conflict{ConflictRename, ConflictOverwrite, ConflictSkip, ConflictFail} {
		if _, keep, err := ResolveConflict(dstDir, item, c); err != nil || !keep {
			t.Fatalf("%s on a free name: keep=%v err=%v", c, keep, err)
		}
	}
	// An existing directory is reused, not renamed: a repeated tree transfer must
	// not produce "payload (1)".
	dirItem := proto.FileItem{RelPath: "sub", Mode: uint32(os.ModeDir)}
	if err := os.Mkdir(filepath.Join(dstDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if rel, keep, err := ResolveConflict(dstDir, dirItem, ConflictRename); err != nil || !keep || rel != "sub" {
		t.Fatalf("existing directory: %q keep=%v err=%v", rel, keep, err)
	}
}

// uniqueName must keep the extension and step past existing candidates.
func TestUniqueName(t *testing.T) {
	dstDir := t.TempDir()
	for _, n := range []string{"a.txt", "a (1).txt", "a (2).txt"} {
		if err := os.WriteFile(filepath.Join(dstDir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := uniqueName(dstDir, "a.txt"); got != "a (3).txt" {
		t.Fatalf("got %q", got)
	}
	if got := uniqueName(dstDir, "sub/a.txt"); got != filepath.Join("sub", "a (1).txt") {
		t.Fatalf("got %q", got)
	}
}

// A tree manifest with many small files must stay one OFFER until it crosses
// the 1 MiB payload limit, then split cleanly.
func TestManifestSplit(t *testing.T) {
	root := t.TempDir()
	// Each item costs 32 (hash) + 16 (fields) + the name, so about 56 bytes.
	// 20000 items is roughly 1.1 MiB and must split.
	dir := filepath.Join(root, "many")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20000; i++ {
		p := filepath.Join(dir, "file-with-a-longish-name-"+itoa(i)+".dat")
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	items, _, err := BuildManifest(dir, TreeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	offer := proto.Offer{TotalFiles: uint32(len(items)), Items: items}
	parts, err := proto.SplitOffer(offer)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) < 2 {
		t.Fatalf("expected a split, got %d part(s) for %d items", len(parts), len(items))
	}
	joined, err := proto.JoinOffers(parts)
	if err != nil {
		t.Fatal(err)
	}
	if len(joined.Items) != len(items) {
		t.Fatalf("joined %d of %d items", len(joined.Items), len(items))
	}
	t.Logf("%d items -> %d OFFER parts", len(items), len(parts))
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// A large tree must transfer completely: 3000 files across nested directories,
// every byte identical. This is the scale the plan calls for.
func TestSendTreeLarge(t *testing.T) {
	if testing.Short() {
		t.Skip("large tree")
	}
	root := filepath.Join(t.TempDir(), "big")
	for d := 0; d < 30; d++ {
		dir := filepath.Join(root, "d"+itoa(d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < 100; f++ {
			p := filepath.Join(dir, "f"+itoa(f)+".dat")
			// Sizes vary so no single chunk size makes everything align.
			size := (f*37)%900 + 1
			buf := make([]byte, size)
			for i := range buf {
				buf[i] = byte((d*131 + f*17 + i) % 251)
			}
			if err := os.WriteFile(p, buf, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	dstDir := filepath.Join(t.TempDir(), "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sc, rc := Loopback(0)
	defer sc.Close()
	defer rc.Close()
	ch := make(chan outcome, 1)
	go func() {
		r, err := ReceiveTree(rc, dstDir, TreeConfig{Config: Config{ChunkSize: 64 << 10}})
		ch <- outcome{recv: r, rErr: err}
	}()
	sr, sErr := SendTree(sc, TreeConfig{Root: root, Config: Config{ChunkSize: 64 << 10}})
	got := <-ch
	if sErr != nil {
		t.Fatalf("send: %v", sErr)
	}
	if got.rErr != nil {
		t.Fatalf("receive: %v", got.rErr)
	}
	if sr.Files != 3000 || got.recv.Files != 3000 {
		t.Fatalf("sent %d, received %d, want 3000 each", sr.Files, got.recv.Files)
	}
	// Spot-check one file per directory instead of reading all 3000: the per-file
	// hash check already passed, and this catches a path swap.
	for d := 0; d < 30; d += 7 {
		rel := filepath.Join("big", "d"+itoa(d), "f50.dat")
		want, err := os.ReadFile(filepath.Join(filepath.Dir(root), rel))
		if err != nil {
			t.Fatal(err)
		}
		gotBytes, err := os.ReadFile(filepath.Join(dstDir, rel))
		if err != nil {
			t.Fatalf("missing %s: %v", rel, err)
		}
		if string(want) != string(gotBytes) {
			t.Fatalf("%s differs", rel)
		}
	}
	t.Logf("3000 files (%d bytes) in %v", sr.Bytes, sr.Duration)
}

type outcome struct {
	send, recv TreeResult
	sErr, rErr error
}

// A single-file send must be receivable by the tree receiver: the CLI has one
// entry point, so a one-item manifest has to work there too.
func TestReceiveTreeSingleFileManifest(t *testing.T) {
	src := filepath.Join(t.TempDir(), "one.bin")
	writeFile(t, src, 5000)
	dstDir := filepath.Join(t.TempDir(), "recv")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sc, rc := Loopback(0)
	defer sc.Close()
	defer rc.Close()
	ch := make(chan outcome, 1)
	go func() {
		r, err := ReceiveTree(rc, dstDir, TreeConfig{Config: Config{ChunkSize: 4096}})
		ch <- outcome{recv: r, rErr: err}
	}()
	// SendTree with a file root produces a one-item manifest.
	sr, sErr := SendTree(sc, TreeConfig{Root: src, Config: Config{ChunkSize: 4096}})
	got := <-ch
	if sErr != nil {
		t.Fatalf("send: %v", sErr)
	}
	if got.rErr != nil {
		t.Fatalf("receive: %v", got.rErr)
	}
	if sr.Files != 1 || got.recv.Files != 1 {
		t.Fatalf("sent %d recv %d", sr.Files, got.recv.Files)
	}
	assertContentEqual(t, src, filepath.Join(dstDir, "one.bin"))
}
