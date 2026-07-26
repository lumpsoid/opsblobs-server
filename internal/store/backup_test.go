package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// TestBackupProducesConsistentSnapshotUnderConcurrentWrites drives concurrent
// AppendOps writes against the store while Backup runs, then confirms the
// resulting file is a valid, openable SQLite database that passes
// PRAGMA integrity_check — VACUUM INTO must be safe to run without pausing
// the server (spec P11).
func TestBackupProducesConsistentSnapshotUnderConcurrentWrites(t *testing.T) {
	st, ctx, vaultID := newVault(t)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if _, _, err := st.AppendOps(ctx, vaultID, []AppendInput{
				{ClientOpID: fmt.Sprintf("w:%d", i), Ciphertext: "eA==", BlobRefs: []string{}},
			}); err != nil {
				t.Errorf("concurrent append: %v", err)
				return
			}
		}
	}()

	outPath := filepath.Join(t.TempDir(), "backup.db")
	if err := st.Backup(ctx, outPath); err != nil {
		t.Fatalf("backup: %v", err)
	}
	close(stop)
	wg.Wait()

	backupDB, err := sql.Open("sqlite", outPath)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer backupDB.Close()

	var result string
	if err := backupDB.QueryRowContext(context.Background(), "PRAGMA integrity_check").Scan(&result); err != nil {
		t.Fatalf("integrity_check: %v", err)
	}
	if result != "ok" {
		t.Fatalf("integrity_check: want ok, got %q", result)
	}
}
