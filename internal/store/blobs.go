package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

// ErrBlobNotFound (blob absent → HTTP 404) and ErrInvalidHash (non-hex key) are
// defined in the domain package and re-exported by store.go. Blob keys arrive as
// already-parsed domain.BlobHash values (validated once by ParseBlobHash at the
// HTTP seam), so these methods never re-check the key syntax — they trust the
// type (parse, don't validate).

// blobPath fans a blob out under a per-vault, hash-sharded directory. The vault
// segment is the hex SHA-256 of the (opaque, client-controlled) vaultId so the
// path can never escape the blob root.
func (s *Store) blobPath(vaultID string, hash domain.BlobHash) string {
	sum := sha256.Sum256([]byte(vaultID))
	vdir := hex.EncodeToString(sum[:])
	h := hash.String()
	return filepath.Join(s.blobDir, vdir, h[0:2], h[2:4], h)
}

// WriteBlob stores blob bytes idempotently by hash (spec §5.2). Returns created
// = true on first write, false if it already existed.
func (s *Store) WriteBlob(ctx context.Context, vaultID string, hash domain.BlobHash, data []byte) (created bool, err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	key := hash.String()
	var one int
	err = s.db.QueryRowContext(ctx, `SELECT 1 FROM blobs WHERE vault_id = ? AND hash = ?`, vaultID, key).Scan(&one)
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
		vaultID, key, len(data), nowMS()); err != nil {
		return false, err
	}
	return true, nil
}

// ReadBlob returns a blob's bytes, or ErrBlobNotFound.
func (s *Store) ReadBlob(ctx context.Context, vaultID string, hash domain.BlobHash) ([]byte, error) {
	data, err := os.ReadFile(s.blobPath(vaultID, hash))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrBlobNotFound
	}
	return data, err
}

// CheckBlobs returns the subset of hashes the vault does not yet have (spec §5.1).
func (s *Store) CheckBlobs(ctx context.Context, vaultID string, hashes []domain.BlobHash) ([]domain.BlobHash, error) {
	missing := make([]domain.BlobHash, 0)
	for _, h := range hashes {
		var one int
		err := s.db.QueryRowContext(ctx, `SELECT 1 FROM blobs WHERE vault_id = ? AND hash = ?`, vaultID, h.String()).Scan(&one)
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
