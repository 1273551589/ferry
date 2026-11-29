package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Sessions.Create(session()); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Sessions.Get([]byte("s"))
	if err != nil || got.State != "active" {
		t.Fatalf("%+v %v", got, err)
	}
	var n int
	if err = s.db.QueryRow("SELECT count(*) FROM schema_version").Scan(&n); err != nil || n != 1 {
		t.Fatalf("versions=%d %v", n, err)
	}
}

func session() Session {
	return Session{SessionID: []byte("s"), ResumeToken: []byte("secret"), Role: "send", PeerID: []byte("peer"), Direction: "out", ChunkSize: 1048576, State: "active"}
}

func TestRollback(t *testing.T) {
	s := openTest(t)
	sentinel := errors.New("rollback")
	if err := s.WithTx(func(tx *Tx) error {
		if err := tx.Sessions.Create(session()); err != nil {
			return err
		}
		return sentinel
	}); !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	if _, err := s.Sessions.Get([]byte("s")); err == nil {
		t.Fatal("rollback leaked")
	}
}
func openTest(t testing.TB) *Store {
	t.Helper()
	s, e := Open(filepath.Join(t.TempDir(), "state.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestBitmap(t *testing.T) {
	s := openTest(t)
	for i := 0; i < 2; i++ {
		if e := s.Chunks.Merge([]byte("s"), 1, 31, []uint64{3}); e != nil {
			t.Fatal(e)
		}
	}
	got, e := s.Chunks.Read([]byte("s"), 1)
	if e != nil || len(got) != 1 || got[0] != uint64(3)<<31 {
		t.Fatalf("%v %v", got, e)
	}
}

func BenchmarkChunkBitmapUpdate(b *testing.B) {
	s := openTest(b)
	words := []uint64{0xffffffff}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if e := s.Chunks.Merge([]byte("s"), 1, 0, words); e != nil {
			b.Fatal(e)
		}
	}
}
