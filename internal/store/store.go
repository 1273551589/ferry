// Package store provides Ferry's durable SQLite state repositories.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"time"

	"github.com/sleep/ferry/internal/errs"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Store struct {
	db       *sql.DB
	Sessions *SessionRepo
	Files    *FileRepo
	Chunks   *ChunkRepo
	Trust    *TrustRepo
}
type Tx struct {
	tx       *sql.Tx
	Sessions *SessionRepo
	Files    *FileRepo
	Chunks   *ChunkRepo
	Trust    *TrustRepo
}

func Open(path string) (*Store, error) {
	db, e := sql.Open("sqlite", path)
	if e != nil {
		return nil, storeErr("open database", e)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, Sessions: &SessionRepo{q: db}, Files: &FileRepo{q: db}, Chunks: &ChunkRepo{q: db}, Trust: &TrustRepo{q: db}}
	s.Sessions.store = s
	s.Files.store = s
	for _, q := range []string{"PRAGMA busy_timeout=5000", "PRAGMA journal_mode=WAL", "PRAGMA foreign_keys=ON"} {
		if _, e = db.Exec(q); e != nil {
			db.Close()
			return nil, storeErr("configure database", e)
		}
	}
	if e = s.migrate(); e != nil {
		db.Close()
		return nil, e
	}
	return s, nil
}
func (s *Store) Close() error { return s.db.Close() }
func (s *Store) DB() *sql.DB  { return s.db }
func (s *Store) migrate() error {
	if _, e := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_version (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); e != nil {
		return storeErr("create schema version", e)
	}
	tx, e := s.db.Begin()
	if e != nil {
		return storeErr("begin migration", e)
	}
	defer tx.Rollback()
	var v int
	e = tx.QueryRow("SELECT COALESCE(MAX(version),0) FROM schema_version").Scan(&v)
	if e != nil {
		return storeErr("read schema version", e)
	}
	if v < 1 {
		b, e := migrations.ReadFile("migrations/001_init.sql")
		if e != nil {
			return storeErr("read migration", e)
		}
		if _, e = tx.Exec(string(b)); e != nil {
			return storeErr("apply migration", e)
		}
		if _, e = tx.Exec("INSERT INTO schema_version(version,applied_at) VALUES(1,?)", time.Now().Unix()); e != nil {
			return storeErr("record migration", e)
		}
	}
	return storeErr("commit migration", tx.Commit())
}
func (s *Store) WithTx(fn func(*Tx) error) (err error) {
	if fn == nil {
		return fmt.Errorf("nil transaction callback")
	}
	sqltx, e := s.db.BeginTx(context.Background(), nil)
	if e != nil {
		return storeErr("begin transaction", e)
	}
	tx := newTx(sqltx)
	defer func() {
		if p := recover(); p != nil {
			_ = sqltx.Rollback()
			panic(p)
		}
		if err != nil {
			_ = sqltx.Rollback()
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	if err = sqltx.Commit(); err != nil {
		return storeErr("commit transaction", err)
	}
	return nil
}
func newTx(t *sql.Tx) *Tx {
	return &Tx{tx: t, Sessions: &SessionRepo{q: t}, Files: &FileRepo{q: t}, Chunks: &ChunkRepo{q: t}, Trust: &TrustRepo{q: t}}
}
func storeErr(op string, e error) error {
	if e == nil {
		return nil
	}
	if errors.Is(e, sql.ErrNoRows) {
		return errs.ErrNotFound.Wrap(fmt.Errorf("%s: %w", op, e))
	}
	return errs.ErrDiskIO.Wrap(fmt.Errorf("%s: %w", op, e))
}
