// Package store is the persistence layer: a pure-Go SQLite database for the
// oplog, accounts, tokens and blob metadata, plus a content-addressed
// filesystem blob store. It knows nothing about HTTP.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// The domain package owns the canonical business types and errors. These
// aliases re-export them so the store's own method signatures and bodies keep
// compiling unchanged; callers should prefer the domain.* names directly.
type (
	User           = domain.User
	Username       = domain.Username
	Password       = domain.Password
	APIToken       = domain.APIToken
	VaultInfo      = domain.VaultInfo
	AdminVaultInfo = domain.AdminVaultInfo
	StoredOp       = domain.StoredOp
	AppendInput    = domain.AppendInput
	Assigned       = domain.Assigned
	PullWindow     = domain.PullWindow
	BlobHash       = domain.BlobHash
	Session        = domain.Session
	TokenName      = domain.TokenName
)

var (
	ErrUserExists        = domain.ErrUserExists
	ErrNoUser            = domain.ErrNoUser
	ErrBadPassword       = domain.ErrBadPassword
	ErrInvalidToken      = domain.ErrInvalidToken
	ErrMissingBlob       = domain.ErrMissingBlob
	ErrVaultForbidden    = domain.ErrVaultForbidden
	ErrBlobNotFound      = domain.ErrBlobNotFound
	ErrInvalidHash       = domain.ErrInvalidHash
	ErrBlobBatchTooLarge = domain.ErrBlobBatchTooLarge
)

// Store owns the database handle and the blob directory.
type Store struct {
	db      *sql.DB
	blobDir string
	// writeMu serialises write transactions so a single-node deployment never
	// hits SQLITE_BUSY; WAL still lets reads run concurrently.
	writeMu sync.Mutex

	// lastUsedMu guards lastUsedAt, an in-memory throttle for the token
	// "last used" stamp. Without it every authenticated request — including
	// each blob PUT in an 8k-blob first sync — would take writeMu to UPDATE the
	// row, serialising the hot path against the blob writes themselves. We stamp
	// at most once per tokenLastUsedInterval per token instead (see AuthenticateToken).
	lastUsedMu sync.Mutex
	lastUsedAt map[int64]int64 // tokenID → last-stamped epoch ms
}

// tokenLastUsedInterval bounds how often a token's last_used_at is written: at
// most once per interval per token, collapsing a burst of requests to a single
// UPDATE. The stamp is a coarse "recently active" indicator, so minute-level
// granularity is ample.
const tokenLastUsedInterval = 60_000 // ms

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
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create blob dir: %w", err)
	}
	return &Store{db: db, blobDir: blobDir, lastUsedAt: make(map[int64]int64)}, nil
}

// Compile-time proof that Store implements every domain port. The shells depend
// only on these narrow interfaces (contract §5); this block fails to build if a
// method signature ever drifts from its port.
var (
	_ domain.TokenAuthenticator    = (*Store)(nil)
	_ domain.VaultOwnerReader      = (*Store)(nil)
	_ domain.VaultClaimer          = (*Store)(nil)
	_ domain.OpLogReader           = (*Store)(nil)
	_ domain.OpLogAppender         = (*Store)(nil)
	_ domain.BlobStore             = (*Store)(nil)
	_ domain.AccountRegistrar      = (*Store)(nil)
	_ domain.PasswordAuthenticator = (*Store)(nil)
	_ domain.SessionStore          = (*Store)(nil)
	_ domain.TokenAdmin            = (*Store)(nil)
	_ domain.VaultLister           = (*Store)(nil)
	_ domain.AdminVaultLister      = (*Store)(nil)
	_ domain.AdminVaultDeleter     = (*Store)(nil)
)

// migrate applies additive column changes to databases created before the
// column existed. schema.sql already declares them for fresh databases; SQLite
// has no ADD COLUMN IF NOT EXISTS, so each ALTER tolerates the duplicate-column
// error and is otherwise a no-op on an up-to-date schema.
func migrate(db *sql.DB) error {
	stmts := []string{
		`ALTER TABLE users ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0`,
	}
	for _, stmt := range stmts {
		if _, err := db.ExecContext(context.Background(), stmt); err != nil &&
			!strings.Contains(err.Error(), "duplicate column name") {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	return nil
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

// Ping is a cheap liveness probe for the database, backing GET /healthz.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func nowMS() int64 { return time.Now().UnixMilli() }
