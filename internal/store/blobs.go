package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

// ErrBlobNotFound (blob absent → HTTP 404) and ErrInvalidHash (non-hex key) are
// defined in the domain package and re-exported by store.go. Blob keys arrive as
// already-parsed domain.BlobHash values (validated once by ParseBlobHash at the
// HTTP seam), so these methods never re-check the key syntax — they trust the
// type (parse, don't validate).

// vaultBlobDir is the root directory holding every blob for a vault. The segment
// is the hex SHA-256 of the (opaque, client-controlled) vaultId so the path can
// never escape the blob root.
func (s *Store) vaultBlobDir(vaultID string) string {
	sum := sha256.Sum256([]byte(vaultID))
	return filepath.Join(s.blobDir, hex.EncodeToString(sum[:]))
}

// blobPath fans a blob out under the vault's hash-sharded directory.
func (s *Store) blobPath(vaultID string, hash domain.BlobHash) string {
	h := hash.String()
	return filepath.Join(s.vaultBlobDir(vaultID), h[0:2], h[2:4], h)
}

// writeBlobFileFrom streams the bytes from r to path via a temp file + atomic
// rename, returning the number of bytes written. It takes no lock: a blob path
// is content-addressed, so two goroutines racing to write the same hash write
// byte-identical bytes, and the rename is atomic — the file is always either
// absent or a complete, correct copy. Keeping this (the slow filesystem-metadata
// work) off the global writeMu is what lets a client's concurrent uploads
// actually overlap on the server (see WriteBlobFrom). Streaming through io.Copy's
// fixed buffer keeps a large blob off the heap, so a 100 MB PUT never allocates
// 100 MB.
func (s *Store) writeBlobFileFrom(path string, r io.Reader) (int64, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	n, err := io.Copy(tmp, r)
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return 0, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return 0, err
	}
	return n, nil
}

// writeBlobFile lands in-memory bytes at path (the batch path, whose bytes are
// already decoded in memory). It is a thin wrapper over the streaming core.
func (s *Store) writeBlobFile(path string, data []byte) error {
	_, err := s.writeBlobFileFrom(path, bytes.NewReader(data))
	return err
}

// WriteBlob stores blob bytes idempotently by hash (spec §5.2). Returns created
// = true on first write, false if it already existed.
//
// The bytes are written to disk first (unlocked, content-addressed and atomic),
// and only the metadata INSERT is serialised on writeMu. This keeps the lock
// held for a single fast statement instead of a whole file write, so a client's
// concurrent PUTs overlap their disk I/O rather than queueing behind one lock.
// We always write the file — even for an already-recorded blob — which self-heals
// a metadata row whose bytes went missing; the pre-check is skipped since callers
// use blobs:check first, so a hot-path WriteBlob is virtually always a new blob.
func (s *Store) WriteBlob(ctx context.Context, vaultID string, hash domain.BlobHash, data []byte) (created bool, err error) {
	if err := s.writeBlobFile(s.blobPath(vaultID, hash), data); err != nil {
		return false, err
	}
	s.writeMu.Lock()
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO blobs(vault_id, hash, size, created_at) VALUES(?,?,?,?)`,
		vaultID, hash.String(), len(data), nowMS())
	s.writeMu.Unlock()
	if err != nil {
		return false, err
	}
	// A first insert affects one row; an already-present blob is ignored (0 rows).
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// WriteBlobFrom stores one blob's bytes idempotently by hash (spec §5.2),
// streaming them from r (a request body) straight to disk instead of buffering
// the whole blob in memory. The size recorded in the metadata row is the number
// of bytes actually streamed. Like WriteBlob the file write is unlocked
// (content-addressed + atomic) and only the metadata INSERT takes writeMu.
// Returns created = true on first write, false if it already existed.
func (s *Store) WriteBlobFrom(ctx context.Context, vaultID string, hash domain.BlobHash, r io.Reader) (created bool, err error) {
	n, err := s.writeBlobFileFrom(s.blobPath(vaultID, hash), r)
	if err != nil {
		return false, err
	}
	s.writeMu.Lock()
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO blobs(vault_id, hash, size, created_at) VALUES(?,?,?,?)`,
		vaultID, hash.String(), n, nowMS())
	s.writeMu.Unlock()
	if err != nil {
		return false, err
	}
	rows, _ := res.RowsAffected()
	return rows > 0, nil
}

// writeBlobFilesParallel writes every blob's bytes to disk, fanning the work
// across up to GOMAXPROCS goroutines. The writes are independent — each blob path
// is content-addressed, unlocked, and landed atomically (writeBlobFile) — so a
// single batch can saturate parallel storage instead of grinding through its
// blobs one syscall-chain at a time; this decouples per-request throughput from
// the client's request concurrency. Worker w handles a static stripe of indices
// (w, w+workers, …) so there is no shared work channel to deadlock on. It returns
// the first error encountered; any already-written files remain as harmless,
// content-addressed orphans (as documented on WriteBlobs).
func (s *Store) writeBlobFilesParallel(vaultID string, blobs []domain.BlobInput) error {
	workers := min(runtime.GOMAXPROCS(0), len(blobs))
	if workers <= 1 {
		for i := range blobs {
			if err := s.writeBlobFile(s.blobPath(vaultID, blobs[i].Hash), blobs[i].Data); err != nil {
				return err
			}
		}
		return nil
	}

	var wg sync.WaitGroup
	errs := make([]error, workers) // one slot per worker; no lock needed
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(w int) {
			defer wg.Done()
			for i := w; i < len(blobs); i += workers {
				if err := s.writeBlobFile(s.blobPath(vaultID, blobs[i].Hash), blobs[i].Data); err != nil {
					errs[w] = err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// WriteBlobs stores a batch of blobs in one shot, backing the blobs:batch
// endpoint (spec §5.5). It writes every blob's bytes to disk first (unlocked and
// fanned across workers, see writeBlobFilesParallel), then records all metadata
// under a single write transaction — so a batch of N blobs costs one lock
// acquisition and one commit instead of N.
// The returned slice is parallel to blobs: created[i] is true iff blobs[i] was a
// first write. On any error the already-written files remain (harmless orphans,
// content-addressed) and the metadata is rolled back, so the whole batch can be
// safely retried (idempotent by hash).
func (s *Store) WriteBlobs(ctx context.Context, vaultID string, blobs []domain.BlobInput) ([]bool, error) {
	if err := s.writeBlobFilesParallel(vaultID, blobs); err != nil {
		return nil, err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx,
		`INSERT OR IGNORE INTO blobs(vault_id, hash, size, created_at) VALUES(?,?,?,?)`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	now := nowMS()
	created := make([]bool, len(blobs))
	for i := range blobs {
		res, err := stmt.ExecContext(ctx, vaultID, blobs[i].Hash.String(), len(blobs[i].Data), now)
		if err != nil {
			return nil, err
		}
		n, _ := res.RowsAffected()
		created[i] = n > 0
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return created, nil
}

// readBlobFilesParallel reads every hash's bytes from disk, fanning the work
// across up to GOMAXPROCS goroutines — the read-side mirror of
// writeBlobFilesParallel. The reads are independent (each blob path is
// content-addressed and immutable), so a first-sync batch download can saturate
// parallel storage instead of grinding one file at a time. Worker w handles a
// static stripe of indices (w, w+workers, …). out[i] holds the bytes for
// hashes[i]; a file that has gone missing since its metadata row was written
// (a torn write, an orphaned row) leaves out[i] nil rather than failing the
// whole batch — the caller treats a nil slot as "not held", exactly as the
// single GET returns 404. It returns the first genuine (non-not-exist) error.
func (s *Store) readBlobFilesParallel(vaultID string, hashes []domain.BlobHash) ([][]byte, error) {
	out := make([][]byte, len(hashes))
	read := func(i int) error {
		data, err := os.ReadFile(s.blobPath(vaultID, hashes[i]))
		if errors.Is(err, os.ErrNotExist) {
			return nil // leave out[i] nil: reported as missing by the caller
		}
		if err != nil {
			return err
		}
		out[i] = data
		return nil
	}

	workers := min(runtime.GOMAXPROCS(0), len(hashes))
	if workers <= 1 {
		for i := range hashes {
			if err := read(i); err != nil {
				return nil, err
			}
		}
		return out, nil
	}

	var wg sync.WaitGroup
	errs := make([]error, workers) // one slot per worker; no lock needed
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(w int) {
			defer wg.Done()
			for i := w; i < len(hashes); i += workers {
				if err := read(i); err != nil {
					errs[w] = err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ReadBlobs reads a batch of blobs by hash (spec §5.6), the read-side
// counterpart of WriteBlobs. Presence is defined by the blobs metadata table
// (as in CheckBlobs), which also yields each blob's recorded size — so the
// combined response size is bounded against maxTotalBytes *before* any file
// bytes are read into memory. If it would be exceeded, the whole batch is
// rejected with ErrBlobBatchTooLarge (the client should fetch fewer, or pull a
// large blob via the streaming single GET). A requested hash the vault does not
// hold is omitted from the result; duplicate input hashes are returned once.
func (s *Store) ReadBlobs(ctx context.Context, vaultID string, hashes []domain.BlobHash, maxTotalBytes int64) ([]domain.BlobOutput, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	keys := make([]string, len(hashes))
	for i, h := range hashes {
		keys[i] = h.String()
	}
	sizes, err := presentBlobSizes(ctx, s.db, vaultID, keys)
	if err != nil {
		return nil, err
	}

	// Collect the present hashes once each (first occurrence wins), summing their
	// sizes so an oversized batch is refused before we touch the filesystem.
	present := make([]domain.BlobHash, 0, len(hashes))
	seen := make(map[string]struct{}, len(hashes))
	var total int64
	for i, key := range keys {
		size, ok := sizes[key]
		if !ok {
			continue // vault does not hold this blob → omitted (caller's missing set)
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		total += size
		if total > maxTotalBytes {
			return nil, domain.ErrBlobBatchTooLarge
		}
		present = append(present, hashes[i])
	}

	data, err := s.readBlobFilesParallel(vaultID, present)
	if err != nil {
		return nil, err
	}
	out := make([]domain.BlobOutput, 0, len(present))
	for i, h := range present {
		if data[i] == nil {
			continue // metadata row without bytes → treat as not held
		}
		out = append(out, domain.BlobOutput{Hash: h, Data: data[i]})
	}
	return out, nil
}

// ReadBlob returns a blob's bytes, or ErrBlobNotFound. Prefer OpenBlob on the
// hot download path; this whole-file read is retained for tests and callers that
// genuinely want the bytes in memory.
func (s *Store) ReadBlob(ctx context.Context, vaultID string, hash domain.BlobHash) ([]byte, error) {
	data, err := os.ReadFile(s.blobPath(vaultID, hash))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrBlobNotFound
	}
	return data, err
}

// OpenBlob opens a blob's bytes for streaming to the client, returning the
// reader and its size, or ErrBlobNotFound. The caller must Close the reader.
// This keeps a download off the heap: the bytes go file-to-socket through a
// fixed io.Copy buffer rather than being read whole into memory (see handleGetBlob).
func (s *Store) OpenBlob(ctx context.Context, vaultID string, hash domain.BlobHash) (io.ReadCloser, int64, error) {
	f, err := os.Open(s.blobPath(vaultID, hash))
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, ErrBlobNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, fi.Size(), nil
}

// checkBlobsChunk bounds how many hashes go into a single `hash IN (...)` query.
// A first sync checks thousands of hashes at once; batching them into chunked IN
// clauses turns thousands of round trips into a handful (see presentBlobs), while
// staying well under SQLite's default 999-variable limit (one slot is the vaultID).
const checkBlobsChunk = 500

// queryer is the read subset shared by *sql.DB and *sql.Tx, so presentBlobs can
// run either against the store directly (CheckBlobs) or inside an open append
// transaction (AppendOps' blob-ref validation).
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// presentBlobs returns which of hashes the vault already has, resolved in chunks
// of checkBlobsChunk via `hash IN (...)`. This is the shared primitive that keeps
// both blobs:check and op append off the per-hash N+1: ceil(N/500) queries, not N.
func presentBlobs(ctx context.Context, q queryer, vaultID string, hashes []string) (map[string]struct{}, error) {
	present := make(map[string]struct{}, len(hashes))
	for start := 0; start < len(hashes); start += checkBlobsChunk {
		end := min(start+checkBlobsChunk, len(hashes))
		chunk := hashes[start:end]

		// args: vaultID followed by each hash; placeholders: one ? per hash.
		args := make([]any, 0, len(chunk)+1)
		args = append(args, vaultID)
		var ph strings.Builder
		for i, h := range chunk {
			if i > 0 {
				ph.WriteByte(',')
			}
			ph.WriteByte('?')
			args = append(args, h)
		}

		rows, err := q.QueryContext(ctx,
			`SELECT hash FROM blobs WHERE vault_id = ? AND hash IN (`+ph.String()+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				rows.Close()
				return nil, err
			}
			present[h] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return present, nil
}

// presentBlobSizes returns, for the subset of hashes the vault holds, each
// blob's recorded size — the size-carrying sibling of presentBlobs, resolved in
// the same chunks of checkBlobsChunk via `hash IN (...)`. It backs ReadBlobs'
// pre-read size cap: summing these lets a batch download reject an oversized
// response before reading any file bytes. A hash absent from the result is one
// the vault does not hold.
func presentBlobSizes(ctx context.Context, q queryer, vaultID string, hashes []string) (map[string]int64, error) {
	sizes := make(map[string]int64, len(hashes))
	for start := 0; start < len(hashes); start += checkBlobsChunk {
		end := min(start+checkBlobsChunk, len(hashes))
		chunk := hashes[start:end]

		// args: vaultID followed by each hash; placeholders: one ? per hash.
		args := make([]any, 0, len(chunk)+1)
		args = append(args, vaultID)
		var ph strings.Builder
		for i, h := range chunk {
			if i > 0 {
				ph.WriteByte(',')
			}
			ph.WriteByte('?')
			args = append(args, h)
		}

		rows, err := q.QueryContext(ctx,
			`SELECT hash, size FROM blobs WHERE vault_id = ? AND hash IN (`+ph.String()+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var h string
			var size int64
			if err := rows.Scan(&h, &size); err != nil {
				rows.Close()
				return nil, err
			}
			sizes[h] = size
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return sizes, nil
}

// CheckBlobs returns the subset of hashes the vault does not yet have (spec §5.1),
// in input order. It resolves the whole set with one chunked presence query, then
// reports every hash not returned as missing — collapsing the first-sync N+1 into
// ceil(N/500) queries. Duplicate input hashes are reported once per occurrence
// (present ones are dropped, absent ones each pass through), matching the prior
// per-hash behaviour.
func (s *Store) CheckBlobs(ctx context.Context, vaultID string, hashes []domain.BlobHash) ([]domain.BlobHash, error) {
	keys := make([]string, len(hashes))
	for i, h := range hashes {
		keys[i] = h.String()
	}
	present, err := presentBlobs(ctx, s.db, vaultID, keys)
	if err != nil {
		return nil, err
	}
	missing := make([]domain.BlobHash, 0)
	for i, h := range hashes {
		if _, ok := present[keys[i]]; !ok {
			missing = append(missing, h)
		}
	}
	return missing, nil
}
