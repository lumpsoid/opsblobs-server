package store

import "context"

// Backup writes a consistent, defragmented snapshot of the live database to
// outPath via SQLite's VACUUM INTO. Unlike a naive file copy, this is safe to
// run while the server keeps serving requests: a plain `cp` of a WAL-mode
// database mid-write risks capturing the main file out of sync with its
// -wal/-shm files, whereas VACUUM INTO reads a consistent snapshot through
// SQLite itself (spec P11). It does not back up the blob directory — blobs
// are immutable-once-written and content-addressed, so a filesystem-level
// copy of that directory is safe on its own, even running concurrently with
// the server.
func (s *Store) Backup(ctx context.Context, outPath string) error {
	_, err := s.db.ExecContext(ctx, "VACUUM INTO ?", outPath)
	return err
}
