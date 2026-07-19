package domain

import "strings"

// MinPasswordLen is the minimum length of a new account password. This is the
// single home of the rule (contract §3): raising the bar is a one-line change.
const MinPasswordLen = 8

// Username is a validated, non-empty account name with surrounding whitespace
// trimmed. Build it with NewUsername; once constructed it is valid by
// definition, so downstream never re-checks (parse, don't validate).
type Username struct{ v string }

// NewUsername trims raw and rejects an empty result with ErrUsernameRequired.
func NewUsername(raw string) (Username, error) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return Username{}, ErrUsernameRequired
	}
	return Username{v: t}, nil
}

// String returns the canonical (trimmed) username.
func (u Username) String() string { return u.v }

// Password is a plaintext password that has met the MinPasswordLen policy. It
// is only ever handed to the store to be hashed; it is never persisted as-is.
type Password struct{ v string }

// NewPassword rejects a password shorter than MinPasswordLen with
// ErrPasswordTooShort.
func NewPassword(raw string) (Password, error) {
	if len(raw) < MinPasswordLen {
		return Password{}, ErrPasswordTooShort
	}
	return Password{v: raw}, nil
}

// Value returns the plaintext password for hashing at the persistence boundary.
func (p Password) Value() string { return p.v }
