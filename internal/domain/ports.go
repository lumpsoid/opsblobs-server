package domain

import (
	"context"
	"time"
)

// Ports are the narrow, single-purpose abstractions the shells depend on
// (contract §5). Each names one capability; a shell lists exactly the ports it
// uses. The store is one implementation — an in-memory or fake implementation
// of any single port is cheap because none of them bundle unrelated calls.

// ── Sync API ports (internal/httpapi) ──────────────────────────────────────────

// TokenAuthenticator resolves a Bearer token to its owning user.
type TokenAuthenticator interface {
	AuthenticateToken(ctx context.Context, plaintext string) (*User, error)
}

// VaultAccess claims a vault for a user on first use, or verifies the existing
// owner (returns ErrVaultForbidden on mismatch).
type VaultAccess interface {
	EnsureVaultAccess(ctx context.Context, vaultID string, userID int64) error
}

// OpLogReader pulls server-sequenced ops from a vault's log. The window is
// already resolved (defaulted and clamped) by ResolvePullWindow at the seam, so
// the reader never re-applies the bounds.
type OpLogReader interface {
	PullOps(ctx context.Context, vaultID string, w PullWindow) (ops []StoredOp, nextCursor int64, hasMore bool, err error)
}

// OpLogAppender appends ops to a vault's log, assigning monotonic seqs. Returns
// ErrMissingBlob if any op references an un-uploaded blob.
type OpLogAppender interface {
	AppendOps(ctx context.Context, vaultID string, ops []AppendInput) (assigned []Assigned, head int64, err error)
}

// BlobStore stores and retrieves content-addressed blob bytes. The hash is an
// already-parsed BlobHash (validity guaranteed by ParseBlobHash at the seam),
// so the implementation never re-checks the key syntax.
type BlobStore interface {
	WriteBlob(ctx context.Context, vaultID string, hash BlobHash, data []byte) (created bool, err error)
	ReadBlob(ctx context.Context, vaultID string, hash BlobHash) ([]byte, error)
	CheckBlobs(ctx context.Context, vaultID string, hashes []BlobHash) (missing []BlobHash, err error)
}

// ── Account UI ports (internal/web) ─────────────────────────────────────────────

// AccountRegistrar creates new user accounts. The username and password are
// already-valid value objects (validity is guaranteed by their constructors),
// so the implementation only hashes and persists — it never re-validates.
type AccountRegistrar interface {
	CreateUser(ctx context.Context, username Username, password Password) (*User, error)
}

// PasswordAuthenticator verifies a username/password pair.
type PasswordAuthenticator interface {
	Authenticate(ctx context.Context, username, password string) (*User, error)
}

// SessionStore issues, resolves, and revokes web-UI session cookies.
// FindSession only fetches the row (nil if unknown); it does not judge expiry —
// that decision (Session.IsExpired) and any resulting DeleteSession are the
// caller's, so a read never fires a hidden delete.
type SessionStore interface {
	CreateSession(ctx context.Context, userID int64, ttl time.Duration) (string, error)
	FindSession(ctx context.Context, raw string) (*Session, error)
	DeleteSession(ctx context.Context, raw string) error
}

// TokenAdmin mints, lists, and revokes a user's API tokens.
type TokenAdmin interface {
	CreateAPIToken(ctx context.Context, userID int64, name string) (plaintext string, err error)
	ListAPITokens(ctx context.Context, userID int64) ([]APIToken, error)
	DeleteAPIToken(ctx context.Context, userID, tokenID int64) error
}

// VaultLister lists the vaults a user owns with usage stats.
type VaultLister interface {
	ListVaults(ctx context.Context, userID int64) ([]VaultInfo, error)
}
