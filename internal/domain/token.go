package domain

import "strings"

// Token-format policy. These are the single home of the credential format
// (contract §3): the display prefix that makes a Vault Sync key recognisable,
// how much entropy each kind of token carries, and how many leading characters
// are kept as a searchable, non-secret prefix. Changing the format is a one-file
// change here; the store only assembles bytes to these rules.
const (
	// APITokenDisplayPrefix marks an API key's plaintext (<prefix><random body>)
	// so it is recognisable in UIs and logs.
	APITokenDisplayPrefix = "vsk_"
	// APITokenRandomBytes is the entropy of an API token body before encoding.
	APITokenRandomBytes = 24
	// APITokenPrefixLen is how many leading plaintext chars are persisted as a
	// searchable, non-secret display prefix.
	APITokenPrefixLen = 12
	// SessionTokenRandomBytes is the entropy of a web-UI session cookie.
	SessionTokenRandomBytes = 32
	// DefaultTokenName labels an API token when the user supplies no name.
	DefaultTokenName = "token"
)

// TokenName is a non-empty label for an API token. Build it with NewTokenName;
// an empty or whitespace-only input defaults to DefaultTokenName, so the store
// never has to apply that rule (parse, don't validate). Unlike Username it has
// no failure mode — a missing name is a default, not an error.
type TokenName struct{ v string }

// NewTokenName trims raw and substitutes DefaultTokenName when the result is
// empty.
func NewTokenName(raw string) TokenName {
	t := strings.TrimSpace(raw)
	if t == "" {
		t = DefaultTokenName
	}
	return TokenName{v: t}
}

// String returns the resolved token label.
func (n TokenName) String() string { return n.v }
