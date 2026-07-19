package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
)

// ErrBlobNotFound is returned by ReadBlob when a hash is absent (→ HTTP 404).
var ErrBlobNotFound = errors.New("blob not found")

// ErrInvalidHash is returned for a blob key that isn't a plausible hex hash.
// The server can't verify the *content* hashes to the key (bytes are encrypted,
// D5), but it must still reject non-hex keys to keep filesystem paths safe.
var ErrInvalidHash = errors.New("invalid blob hash")

// Blinded blob keys are HMAC-SHA256 hex (64 chars); accept 8..128 hex chars to
// stay tolerant of future hash sizes while blocking path-traversal.
var hashRe = regexp.MustCompile(`^[0-9a-f]{8,128}$`)

// ValidHash reports whether h is a syntactically acceptable blob key.
func ValidHash(h string) bool { return hashRe.MatchString(h) }

// blobPath fans a blob out under a per-vault, hash-sharded directory. The vault
// segment is the hex SHA-256 of the (opaque, client-controlled) vaultId so the
// path can never escape the blob root.
func (s *Store) blobPath(vaultID, hash string) string {
	sum := sha256.Sum256([]byte(vaultID))
	vdir := hex.EncodeToString(sum[:])
	return filepath.Join(s.blobDir, vdir, hash[0:2], hash[2:4], hash)
}

// WriteBlob stores blob bytes idempotently by hash (spec §5.2). Returns created
// = true on first write, false if it already existed.
func (s *Store) WriteBlob(ctx context.Context, vaultID, hash string, data []byte) (created bool, err error) {
	if !ValidHash(hash) {
		return false, ErrInvalidHash
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	var one int
	err = s.db.QueryRowContext(ctx, `SELECT 1 FROM blobs WHERE vault_id = ? AND hash = ?`, vaultID, hash).Scan(&one)
	if err == nil {
		return false, nil // already present
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err // a real DB error
	}

	path := s.blobPath(vaultID, hash)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	// Write to a temp file then rename for atomicity.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return false, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return false, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return false, err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO blobs(vault_id, hash, size, created_at) VALUES(?,?,?,?)`,
		vaultID, hash, len(data), nowMS()); err != nil {
		return false, err
	}
	return true, nil
}

// ReadBlob returns a blob's bytes, or ErrBlobNotFound.
func (s *Store) ReadBlob(ctx context.Context, vaultID, hash string) ([]byte, error) {
	if !ValidHash(hash) {
		return nil, ErrInvalidHash
	}
	data, err := os.ReadFile(s.blobPath(vaultID, hash))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrBlobNotFound
	}
	return data, err
}

// CheckBlobs returns the subset of hashes the vault does not yet have (spec §5.1).
func (s *Store) CheckBlobs(ctx context.Context, vaultID string, hashes []string) ([]string, error) {
	missing := make([]string, 0)
	for _, h := range hashes {
		if !ValidHash(h) {
			missing = append(missing, h)
			continue
		}
		var one int
		err := s.db.QueryRowContext(ctx, `SELECT 1 FROM blobs WHERE vault_id = ? AND hash = ?`, vaultID, h).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			missing = append(missing, h)
			continue
		}
		if err != nil {
			return nil, err
		}
	}
	return missing, nil
}
