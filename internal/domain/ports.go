package domain

import (
	"context"
	"io"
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
// owner (returns ErrVaultForbidden on mismatch). It is the capability the sync
// shell depends on; the orchestration (fetch owner → DecideVaultAccess → claim
// → confirm) lives in a use case, not in the store.
type VaultAccess interface {
	EnsureVaultAccess(ctx context.Context, vaultID string, userID int64) error
}

// VaultOwnerReader loads a vault's current owner id, or nil if the vault has
// never been claimed. It only fetches — the claim-or-verify verdict lives in
// DecideVaultAccess.
type VaultOwnerReader interface {
	VaultOwner(ctx context.Context, vaultID string) (*int64, error)
}

// VaultClaimer records userID as a vault's owner on first claim. It is a no-op
// if the vault is already owned (ON CONFLICT DO NOTHING), so a racing
// first-touch can never overwrite the winner.
type VaultClaimer interface {
	ClaimVault(ctx context.Context, vaultID string, userID int64) error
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
	// WriteBlobs stores a batch of blobs in one write transaction; created[i]
	// reports whether blobs[i] was a first write (parallel to the input slice).
	WriteBlobs(ctx context.Context, vaultID string, blobs []BlobInput) (created []bool, err error)
	// WriteBlobFrom streams one blob's bytes from r (a single PUT body) to disk,
	// keeping a large blob off the heap. created reports a first write.
	WriteBlobFrom(ctx context.Context, vaultID string, hash BlobHash, r io.Reader) (created bool, err error)
	// OpenBlob opens a blob for streaming to the client, returning the reader and
	// its byte size, or ErrBlobNotFound. The caller must Close the reader.
	OpenBlob(ctx context.Context, vaultID string, hash BlobHash) (rc io.ReadCloser, size int64, err error)
	// ReadBlobs reads a batch of blobs by hash in one shot (the read-side
	// counterpart of WriteBlobs). It returns a BlobOutput for each requested hash
	// the vault holds; a hash the vault lacks is simply omitted, so the caller
	// derives the missing set from the difference. It returns ErrBlobBatchTooLarge
	// if the combined size of the present blobs would exceed maxTotalBytes,
	// rejecting the whole batch before any bytes are read into memory.
	ReadBlobs(ctx context.Context, vaultID string, hashes []BlobHash, maxTotalBytes int64) (blobs []BlobOutput, err error)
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

// TokenAdmin mints, lists, and revokes a user's API tokens. The name arrives as
// a resolved TokenName value (empty already defaulted), so the implementation
// only persists it.
type TokenAdmin interface {
	CreateAPIToken(ctx context.Context, userID int64, name TokenName) (plaintext string, err error)
	ListAPITokens(ctx context.Context, userID int64) ([]APIToken, error)
	DeleteAPIToken(ctx context.Context, userID, tokenID int64) error
}

// VaultLister lists the vaults a user owns with usage stats.
type VaultLister interface {
	ListVaults(ctx context.Context, userID int64) ([]VaultInfo, error)
}

// AdminVaultLister lists every managed vault (across all owners) with usage
// stats, for the admin panel. The web shell gates this behind an admin check.
type AdminVaultLister interface {
	ListAllVaults(ctx context.Context) ([]AdminVaultInfo, error)
}

// AdminVaultDeleter erases a vault and all its data (ops, blobs, metadata) from
// the server. It is a destructive admin action; the web shell gates it behind an
// admin check. Deleting a vault that no longer exists is a no-op.
type AdminVaultDeleter interface {
	DeleteVault(ctx context.Context, vaultID string) error
}

// LoginAttemptTracker counts recent failed attempts per throttle key (a
// username, an IP address, or any other string the caller chooses), for
// DecideLoginAttempt to judge against. It is process-local, in-memory state —
// not persisted — mirroring the existing token last-used-at throttle in
// internal/store. The same port backs both the login and registration
// throttles; each gets its own instance so their windows never interact.
type LoginAttemptTracker interface {
	// Failures returns how many failed attempts are currently counted in the
	// window for key.
	Failures(key string) int
	// RecordFailure records one failed attempt for key.
	RecordFailure(key string)
	// Reset clears key's failure count, called on a successful attempt.
	Reset(key string)
}

// ── App-level ports (internal/app) ──────────────────────────────────────────

// HealthChecker is a cheap liveness probe, backing GET /healthz. It reports
// whether the underlying store is actually reachable, not just that the HTTP
// listener is up.
type HealthChecker interface {
	Ping(ctx context.Context) error
}
