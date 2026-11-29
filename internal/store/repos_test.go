package store

import (
	"database/sql"
	"errors"
	"os"
	"reflect"
	"sync"
	"testing"

	"github.com/sleep/ferry/internal/errs"
)

func must(t testing.TB, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func TestRepositories(t *testing.T) {
	s := openTest(t)
	must(t, s.Sessions.Create(session()))
	if !errors.Is(s.Sessions.Create(session()), errs.ErrDiskIO) {
		t.Fatal("duplicate")
	}
	x := session()
	for _, state := range []string{"suspended", "done", "cancelled", "active"} {
		x.State = state
		must(t, s.Sessions.Update(x))
	}
	xs, e := s.Sessions.List()
	must(t, e)
	if len(xs) != 1 {
		t.Fatal(xs)
	}
	tmp := "a.ferry-part"
	f := File{SessionID: x.SessionID, FileID: 3, RelPath: "a", Size: 4, FileHash: []byte("hash"), State: "pending", TmpPath: &tmp}
	must(t, s.Files.UpsertMany([]File{f}))
	f.Size = 8
	f.TmpPath = nil
	must(t, s.Files.UpsertMany([]File{f}))
	for _, state := range []string{"partial", "done", "failed"} {
		must(t, s.Files.UpdateState(x.SessionID, 3, state))
	}
	fs, e := s.Files.ListBySession(x.SessionID)
	must(t, e)
	if len(fs) != 1 || fs[0].Size != 8 || fs[0].TmpPath != nil || fs[0].State != "failed" {
		t.Fatal(fs)
	}
	must(t, s.Chunks.Write(x.SessionID, 3, 64, []uint64{7, 8}))
	must(t, s.Chunks.Merge(x.SessionID, 3, 63, []uint64{3}))
	bits, e := s.Chunks.Read(x.SessionID, 3)
	must(t, e)
	if !reflect.DeepEqual(bits, []uint64{1 << 63, 7, 8}) {
		t.Fatal(bits)
	}
	must(t, s.Chunks.Write(x.SessionID, 3, 64, []uint64{2}))
	bits, e = s.Chunks.Read(x.SessionID, 3)
	must(t, e)
	if bits[1] != 2 {
		t.Fatal(bits)
	}
	must(t, s.WithTx(func(tx *Tx) error {
		return tx.Trust.Trust(TrustedDevice{DeviceID: []byte("d"), PK: []byte("pk"), Name: "device"})
	}))
	now := int64(4)
	dir := "recv"
	must(t, s.Trust.Trust(TrustedDevice{DeviceID: []byte("d"), PK: []byte("pk"), Name: "new", PairedAt: 3, LastSeen: &now, AutoAccept: true, RecvDir: &dir}))
	ds, e := s.Trust.List()
	must(t, e)
	if len(ds) != 1 || ds[0].Name != "new" || !ds[0].AutoAccept || *ds[0].LastSeen != 4 || *ds[0].RecvDir != "recv" {
		t.Fatal(ds)
	}
	yes, e := s.Trust.IsTrusted([]byte("d"))
	must(t, e)
	if !yes {
		t.Fatal("not trusted")
	}
	must(t, s.Trust.Revoke([]byte("d")))
	yes, e = s.Trust.IsTrusted([]byte("d"))
	must(t, e)
	if yes {
		t.Fatal("revocation cached")
	}
	must(t, s.Sessions.Delete(x.SessionID))
	fs, e = s.Files.ListBySession(x.SessionID)
	must(t, e)
	bits, e = s.Chunks.Read(x.SessionID, 3)
	must(t, e)
	if len(fs)+len(bits) != 0 {
		t.Fatal("orphans")
	}
	if !errors.Is(s.Sessions.Delete(x.SessionID), errs.ErrNotFound) {
		t.Fatal("missing delete")
	}
}
func TestValidationAndMissing(t *testing.T) {
	s := openTest(t)
	x := session()
	x.State = "bogus"
	if e := s.Sessions.Create(x); !errors.Is(e, errs.ErrFrame) {
		t.Fatal(e)
	}
	if e := s.Sessions.Update(x); !errors.Is(e, errs.ErrFrame) {
		t.Fatal(e)
	}
	if e := s.Sessions.Update(session()); !errors.Is(e, errs.ErrNotFound) {
		t.Fatal(e)
	}
	if e := s.Files.UpdateState([]byte("s"), 1, "bad"); !errors.Is(e, errs.ErrFrame) {
		t.Fatal(e)
	}
	if e := s.Files.UpdateState([]byte("s"), 1, "done"); !errors.Is(e, errs.ErrNotFound) {
		t.Fatal(e)
	}
	if e := s.Trust.Revoke([]byte("x")); !errors.Is(e, errs.ErrNotFound) {
		t.Fatal(e)
	}
	if e := s.Trust.Trust(TrustedDevice{}); !errors.Is(e, errs.ErrFrame) {
		t.Fatal(e)
	}
	if e := s.Files.UpsertMany([]File{{}}); !errors.Is(e, errs.ErrFrame) {
		t.Fatal(e)
	}
	for _, e := range []error{s.Chunks.Write([]byte("s"), 1, 3, []uint64{1}), s.Chunks.Merge(nil, 0, 0, []uint64{1}), s.Chunks.Merge([]byte("s"), 0, -1, []uint64{1}), s.Chunks.Merge([]byte("s"), 0, 0, nil)} {
		if !errors.Is(e, errs.ErrFrame) {
			t.Fatal(e)
		}
	}
	if s.WithTx(nil) == nil {
		t.Fatal("nil callback")
	}
}
func TestBatchRollbackAndPanic(t *testing.T) {
	s := openTest(t)
	f := File{SessionID: []byte("s"), RelPath: "a", FileHash: []byte{}, State: "pending"}
	if s.Files.UpsertMany([]File{f, {}}) == nil {
		t.Fatal("expected validation error")
	}
	fs, e := s.Files.ListBySession([]byte("s"))
	must(t, e)
	if len(fs) != 0 {
		t.Fatal("partial batch")
	}
	func() {
		defer func() {
			if recover() != "panic" {
				t.Fatal("panic lost")
			}
		}()
		_ = s.WithTx(func(tx *Tx) error { must(t, tx.Sessions.Create(session())); panic("panic") })
	}()
	_, e = s.Sessions.Get([]byte("s"))
	if !errors.Is(e, errs.ErrNotFound) {
		t.Fatal(e)
	}
	must(t, s.Sessions.Create(session()))
}
func TestConcurrentMerge(t *testing.T) {
	s := openTest(t)
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Go(func() {
			for j := 0; j < 3; j++ {
				if e := s.Chunks.Merge([]byte("s"), 1, int64(i), []uint64{1}); e != nil {
					t.Error(e)
				}
			}
		})
	}
	wg.Wait()
	w, e := s.Chunks.Read([]byte("s"), 1)
	must(t, e)
	if len(w) != 1 || w[0] != ^uint64(0) {
		t.Fatal(w)
	}
	var mode string
	must(t, s.DB().QueryRow("PRAGMA journal_mode").Scan(&mode))
	if mode != "wal" {
		t.Fatal(mode)
	}
	var timeout int
	must(t, s.DB().QueryRow("PRAGMA busy_timeout").Scan(&timeout))
	if timeout != 5000 || s.DB().Stats().MaxOpenConnections != 1 {
		t.Fatal(timeout)
	}
}
func TestErrorsClosed(t *testing.T) {
	s := openTest(t)
	must(t, s.Close())
	if _, e := s.Sessions.Get(nil); e == nil {
		t.Fatal("get")
	}
	if _, e := s.Sessions.List(); e == nil {
		t.Fatal("list")
	}
	if e := s.Sessions.Create(session()); e == nil {
		t.Fatal("create")
	}
	if e := s.Sessions.Update(session()); e == nil {
		t.Fatal("update")
	}
	if e := s.Sessions.Delete(nil); e == nil {
		t.Fatal("delete")
	}
	if _, e := s.Files.ListBySession(nil); e == nil {
		t.Fatal("list files")
	}
	if e := s.Files.UpsertMany(nil); e == nil {
		t.Fatal("upsert")
	}
	if e := s.Files.UpdateState(nil, 0, "done"); e == nil {
		t.Fatal("state")
	}
	if _, e := s.Chunks.Read(nil, 0); e == nil {
		t.Fatal("read")
	}
	if e := s.Chunks.Merge([]byte("s"), 0, 0, []uint64{1}); e == nil {
		t.Fatal("merge")
	}
	if _, e := s.Trust.List(); e == nil {
		t.Fatal("trust list")
	}
	if _, e := s.Trust.IsTrusted(nil); e == nil {
		t.Fatal("is trusted")
	}
	if e := s.Trust.Trust(TrustedDevice{DeviceID: []byte("d"), PK: []byte("pk"), Name: "x"}); e == nil {
		t.Fatal("trust")
	}
	if e := s.Trust.Revoke(nil); e == nil {
		t.Fatal("revoke")
	}
	if s.migrate() == nil {
		t.Fatal("migration")
	}
}
func TestMigrationFailure(t *testing.T) {
	path := t.TempDir() + "/bad.db"
	must(t, os.WriteFile(path, []byte("not sqlite"), 0600))
	if s, e := Open(path); e == nil {
		s.Close()
		t.Fatal("bad db")
	}
	path = t.TempDir() + "/future.db"
	db, e := sql.Open("sqlite", path)
	must(t, e)
	_, e = db.Exec("CREATE TABLE sessions(x)")
	must(t, e)
	must(t, db.Close())
	if s, e := Open(path); e == nil {
		s.Close()
		t.Fatal("conflicting schema")
	}
}
func TestCorruptBitmap(t *testing.T) {
	s := openTest(t)
	_, e := s.DB().Exec("INSERT INTO chunks VALUES(?,1,0,2,?)", []byte("s"), []byte{1})
	must(t, e)
	if _, e = s.Chunks.Read([]byte("s"), 1); !errors.Is(e, errs.ErrFrame) {
		t.Fatal(e)
	}
}
