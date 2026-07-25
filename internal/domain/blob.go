package domain

import "regexp"

// Blinded blob keys are HMAC-SHA256 hex (64 chars); accept 8..128 hex chars to
// stay tolerant of future hash sizes while blocking path-traversal. This regex
// is the single home of the rule (contract §3): it lives inside ParseBlobHash
// and nowhere else.
var hashRe = regexp.MustCompile(`^[0-9a-f]{8,128}$`)

// BlobHash is a syntactically valid content-addressed blob key. Build it with
// ParseBlobHash at the HTTP boundary; once constructed it is valid by
// definition, so the store consumes it without re-checking (parse, don't
// validate — never re-validate downstream). The server can't verify the bytes
// actually hash to the key (they are encrypted, D5), but a parsed BlobHash is
// guaranteed hex, which is what keeps derived filesystem paths safe.
type BlobHash struct{ v string }

// ParseBlobHash rejects a key that isn't a plausible hex hash with
// ErrInvalidHash.
func ParseBlobHash(raw string) (BlobHash, error) {
	if !hashRe.MatchString(raw) {
		return BlobHash{}, ErrInvalidHash
	}
	return BlobHash{v: raw}, nil
}

// String returns the canonical hex key.
func (h BlobHash) String() string { return h.v }

// BlobInput is one blob in a batch upload: its already-parsed key plus the
// (encrypted) bytes to store. Like BlobHash, the Hash is valid by construction,
// so the store never re-checks the key syntax.
type BlobInput struct {
	Hash BlobHash
	Data []byte
}

// BlobOutput is one blob in a batch download: its key plus the stored
// (encrypted) bytes. It is the read-side counterpart of BlobInput — the value
// ReadBlobs returns for each hash the vault actually holds.
type BlobOutput struct {
	Hash BlobHash
	Data []byte
}
