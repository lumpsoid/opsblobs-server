// Package store is the persistence layer: a pure-Go SQLite database for the
// oplog, accounts, tokens and blob metadata, plus a content-addressed
// filesystem blob store. It knows nothing about HTTP.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// ErrMissingBlob is returned by AppendOps when an op references a blob that was
// never uploaded (spec §4.2 → HTTP 422). Push blobs before ops.
var ErrMissingBlob = errors.New("referenced blob not present")

// ErrVaultForbidden is returned when a token's owner does not own the vault.
var ErrVaultForbidden = errors.New("vault owned by another account")

// Store owns the database handle and the blob directory.
type Store struct {
	db      *sql.DB
	blobDir string
	// writeMu serialises write transactions so a single-node deployment never
	// hits SQLITE_BUSY; WAL still lets reads run concurrently.
	writeMu sync.Mutex
}

// Open initialises the SQLite database (creating it if needed), runs the
// schema, and prepares the blob directory.
func Open(dbPath, blobDir string) (*Store, error) {
	// Ensure the parent directory exists — SQLite won't create it (error 14).
	if dir := filepath.Dir(dbPath); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create data dir: %w", err)
		}
	}
	dsn := fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)",
		dbPath,
	)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// WAL tolerates many readers, but keep a small pool; writes are mutex-guarded.
	db.SetMaxOpenConns(8)

	if _, err := db.ExecContext(context.Background(), schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create blob dir: %w", err)
	}
	return &Store{db: db, blobDir: blobDir}, nil
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

func nowMS() int64 { return time.Now().UnixMilli() }
