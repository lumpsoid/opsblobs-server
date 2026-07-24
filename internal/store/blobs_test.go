package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

// hashN builds a deterministic, syntactically valid 64-hex blob key for index n.
func hashN(t *testing.T, n int) domain.BlobHash {
	t.Helper()
	h, err := domain.ParseBlobHash(fmt.Sprintf("%064x", n))
	if err != nil {
		t.Fatalf("hashN(%d): %v", n, err)
	}
	return h
}

// newVault spins up a store with one user owning one vault, ready for blob writes
// (the blobs table has an FK to vaults, so a vault row must exist first).
func newVault(t *testing.T) (*Store, context.Context, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "test.db"), filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()

	uname, _ := domain.NewUsername("alice")
	pw, _ := domain.NewPassword("correct horse battery staple")
	u, err := st.CreateUser(ctx, uname, pw)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	const vaultID = "vault-1"
	if err := st.ClaimVault(ctx, vaultID, u.ID); err != nil {
		t.Fatalf("claim vault: %v", err)
	}
	return st, ctx, vaultID
}

// TestCheckBlobsChunking exercises CheckBlobs across the checkBlobsChunk boundary:
// the missing set must be exact and in input order regardless of how the query is
// batched.
func TestCheckBlobsChunking(t *testing.T) {
	st, ctx, vaultID := newVault(t)

	// Write the even-indexed blobs; odd ones stay absent. Span > 1 chunk.
	total := checkBlobsChunk*2 + 37
	var present []domain.BlobInput
	for i := 0; i < total; i += 2 {
		present = append(present, domain.BlobInput{Hash: hashN(t, i), Data: []byte{byte(i)}})
	}
	if _, err := st.WriteBlobs(ctx, vaultID, present); err != nil {
		t.Fatalf("write blobs: %v", err)
	}

	// Query all of them in order; expect exactly the odd indices back, in order.
	query := make([]domain.BlobHash, total)
	for i := range query {
		query[i] = hashN(t, i)
	}
	missing, err := st.CheckBlobs(ctx, vaultID, query)
	if err != nil {
		t.Fatalf("check blobs: %v", err)
	}

	var want []string
	for i := 1; i < total; i += 2 {
		want = append(want, hashN(t, i).String())
	}
	if len(missing) != len(want) {
		t.Fatalf("missing count: want %d, got %d", len(want), len(missing))
	}
	for i := range want {
		if missing[i].String() != want[i] {
			t.Fatalf("missing[%d]: want %s, got %s", i, want[i], missing[i].String())
		}
	}
}

// TestCheckBlobsDuplicatesAndEmpty covers the edge cases: an absent hash repeated
// in the input is reported once per occurrence; a present hash repeated is dropped;
// an empty input yields an empty (non-nil) result.
func TestCheckBlobsDuplicatesAndEmpty(t *testing.T) {
	st, ctx, vaultID := newVault(t)

	if _, err := st.WriteBlobs(ctx, vaultID, []domain.BlobInput{{Hash: hashN(t, 1), Data: []byte("x")}}); err != nil {
		t.Fatalf("write blob: %v", err)
	}

	got, err := st.CheckBlobs(ctx, vaultID, nil)
	if err != nil {
		t.Fatalf("check empty: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("check empty: want non-nil empty slice, got %#v", got)
	}

	// hashN(1) present (deduped away), hashN(2) absent and repeated twice.
	missing, err := st.CheckBlobs(ctx, vaultID, []domain.BlobHash{
		hashN(t, 1), hashN(t, 2), hashN(t, 1), hashN(t, 2),
	})
	if err != nil {
		t.Fatalf("check dup: %v", err)
	}
	if len(missing) != 2 || missing[0].String() != hashN(t, 2).String() || missing[1].String() != hashN(t, 2).String() {
		t.Fatalf("check dup: want [hash2 hash2], got %v", missing)
	}
}
