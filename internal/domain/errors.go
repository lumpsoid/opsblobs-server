package domain

import "errors"

// Cross-boundary domain errors. Shells branch on these with errors.Is; the
// store package returns them (and re-exports them as aliases so its own method
// bodies keep compiling — see internal/store/store.go).
var (
	// ErrUserExists is returned when a username is already taken.
	ErrUserExists = errors.New("username already taken")
	// ErrNoUser is returned when no account matches a username (e.g.
	// PromoteToAdmin). Authenticate does not return this — it maps an unknown
	// username to ErrBadPassword to avoid a username-enumeration signal.
	ErrNoUser = errors.New("no such user")
	// ErrBadPassword is returned when a password does not match.
	ErrBadPassword = errors.New("incorrect password")
	// ErrUsernameRequired is returned when a new username is empty (after
	// trimming surrounding whitespace).
	ErrUsernameRequired = errors.New("username is required")
	// ErrPasswordTooShort is returned when a new password is shorter than
	// MinPasswordLen.
	ErrPasswordTooShort = errors.New("password is too short")
	// ErrInvalidToken is returned for an unknown or malformed Bearer token.
	ErrInvalidToken = errors.New("invalid or unknown token")
	// ErrTooManyAttempts is returned when a login or registration attempt
	// exceeds the configured brute-force threshold for its throttle key
	// (→ HTTP 429).
	ErrTooManyAttempts = errors.New("too many attempts")

	// ErrMissingBlob is returned when an op references a blob that was never
	// uploaded (spec §4.2 → HTTP 422). Push blobs before ops.
	ErrMissingBlob = errors.New("referenced blob not present")
	// ErrBatchTooLarge is returned when a single POST /ops carries more ops than
	// the configured MaxOpsPerPost (spec §9.6 → HTTP 413).
	ErrBatchTooLarge = errors.New("too many ops in one request")
	// ErrVaultForbidden is returned when a token's owner does not own the vault.
	ErrVaultForbidden = errors.New("vault owned by another account")

	// ErrBlobNotFound is returned when a blob hash is absent (→ HTTP 404).
	ErrBlobNotFound = errors.New("blob not found")
	// ErrInvalidHash is returned for a blob key that isn't a plausible hex hash.
	ErrInvalidHash = errors.New("invalid blob hash")
	// ErrBlobBatchTooLarge is returned when the blobs a batch download would
	// return exceed the configured MaxBlobBatchSize combined (→ HTTP 413). The
	// client should request fewer blobs, or fetch a large blob via single GET
	// (which streams).
	ErrBlobBatchTooLarge = errors.New("blob batch response exceeds max size")
)
