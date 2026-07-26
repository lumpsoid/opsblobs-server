package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

// contentAddressedBlob returns data and its true sha256 hash, so a round-trip
// test can confirm a blob file's on-disk content genuinely matches its
// filename (hashN's synthetic hashes don't, by design — they only need to be
// syntactically valid).
func contentAddressedBlob(tb testing.TB, data []byte) domain.BlobHash {
	tb.Helper()
	sum := sha256.Sum256(data)
	h, err := domain.ParseBlobHash(hex.EncodeToString(sum[:]))
	if err != nil {
		tb.Fatalf("content-addressed hash: %v", err)
	}
	return h
}

// TestExportImportRoundTrip populates a store with ops and blobs, exports it,
// imports the archive into a fresh empty data dir, and confirms the imported
// database passes PRAGMA integrity_check and every blob file's on-disk
// content matches its filename hash (spec P13 acceptance criteria).
func TestExportImportRoundTrip(t *testing.T) {
	st, ctx, vaultID := newVault(t)

	for i := 0; i < 5; i++ {
		data := []byte(fmt.Sprintf("blob-%d", i))
		if _, err := st.WriteBlob(ctx, vaultID, contentAddressedBlob(t, data), data); err != nil {
			t.Fatalf("write blob %d: %v", i, err)
		}
	}
	if _, _, err := st.AppendOps(ctx, vaultID, []AppendInput{
		{ClientOpID: "op-1", Ciphertext: "eA==", BlobRefs: []string{}},
		{ClientOpID: "op-2", Ciphertext: "eQ==", BlobRefs: []string{}},
	}); err != nil {
		t.Fatalf("append ops: %v", err)
	}

	archivePath := filepath.Join(t.TempDir(), "export.tar")
	if err := st.Export(ctx, archivePath, "test-version"); err != nil {
		t.Fatalf("export: %v", err)
	}

	destDir := t.TempDir()
	destDBPath := filepath.Join(destDir, "vault-sync.db")
	destBlobDir := filepath.Join(destDir, "blobs")
	summary, err := Import(ctx, archivePath, destDBPath, destBlobDir, false)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if summary.Manifest.ServerVersion != "test-version" {
		t.Fatalf("manifest server_version: want %q, got %q", "test-version", summary.Manifest.ServerVersion)
	}
	if summary.Manifest.BlobCount != 5 {
		t.Fatalf("manifest blob_count: want 5, got %d", summary.Manifest.BlobCount)
	}
	if summary.OpCount != 2 {
		t.Fatalf("summary op count: want 2, got %d", summary.OpCount)
	}
	if summary.VaultCount != 1 {
		t.Fatalf("summary vault count: want 1, got %d", summary.VaultCount)
	}
	if summary.BlobRowCount != 5 || summary.BlobCount != 5 {
		t.Fatalf("summary blob counts: want 5/5, got rows=%d files=%d", summary.BlobRowCount, summary.BlobCount)
	}

	// The imported database must be a valid, consistent SQLite file.
	if err := checkDBIntegrity(destDBPath); err != nil {
		t.Fatalf("imported db integrity check: %v", err)
	}

	// Every blob file's on-disk content must match its filename hash.
	fileCount := 0
	if err := filepath.WalkDir(destBlobDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		fileCount++
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		wantHash := hex.EncodeToString(sum[:])
		if got := filepath.Base(path); got != wantHash {
			t.Errorf("blob %s: filename hash does not match content hash %s", path, wantHash)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk imported blobs: %v", err)
	}
	if fileCount != 5 {
		t.Fatalf("imported blob file count: want 5, got %d", fileCount)
	}
}

// TestImportRefusesNonEmptyDataDirWithoutForce confirms import leaves an
// already-populated data dir untouched unless -force is passed (spec P13
// acceptance criteria: "fresh-instance-only" decision).
func TestImportRefusesNonEmptyDataDirWithoutForce(t *testing.T) {
	srcSt, ctx, vaultID := newVault(t)
	if _, err := srcSt.WriteBlob(ctx, vaultID, hashN(t, 0), []byte("blob-0")); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	archivePath := filepath.Join(t.TempDir(), "export.tar")
	if err := srcSt.Export(ctx, archivePath, "test-version"); err != nil {
		t.Fatalf("export: %v", err)
	}

	// Populate the destination as an already-used instance, at the exact
	// paths Import will be given.
	destDir := t.TempDir()
	destDBPath := filepath.Join(destDir, "vault-sync.db")
	destBlobDir := filepath.Join(destDir, "blobs")
	existingSt, err := Open(destDBPath, destBlobDir)
	if err != nil {
		t.Fatalf("open existing store: %v", err)
	}
	uname, _ := domain.NewUsername("bob")
	pw, _ := domain.NewPassword("another correct horse battery staple")
	existingUser, err := existingSt.CreateUser(ctx, uname, pw)
	if err != nil {
		t.Fatalf("seed existing user: %v", err)
	}
	const existingVaultID = "existing-vault"
	if err := existingSt.ClaimVault(ctx, existingVaultID, existingUser.ID); err != nil {
		t.Fatalf("seed existing vault: %v", err)
	}
	if _, err := existingSt.WriteBlob(ctx, existingVaultID, hashN(t, 99), []byte("existing")); err != nil {
		t.Fatalf("seed existing blob: %v", err)
	}
	existingSt.Close()

	before, err := os.ReadFile(destDBPath)
	if err != nil {
		t.Fatalf("read existing db: %v", err)
	}

	if _, err := Import(ctx, archivePath, destDBPath, destBlobDir, false); !errors.Is(err, ErrDataDirNotEmpty) {
		t.Fatalf("import without force: want ErrDataDirNotEmpty, got %v", err)
	}

	after, err := os.ReadFile(destDBPath)
	if err != nil {
		t.Fatalf("read db after refused import: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("refused import modified the existing database")
	}

	// -force allows overwriting.
	summary, err := Import(ctx, archivePath, destDBPath, destBlobDir, true)
	if err != nil {
		t.Fatalf("import with force: %v", err)
	}
	if summary.BlobRowCount != 1 {
		t.Fatalf("forced import: want the source's 1 blob row, got %d", summary.BlobRowCount)
	}
}
