package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

// TestWriteBlobFromAndOpenBlob covers the streaming PUT/GET path: WriteBlobFrom
// records the streamed byte count and reports first-write vs dedup, OpenBlob
// returns the exact bytes and size, and a missing blob is ErrBlobNotFound.
func TestWriteBlobFromAndOpenBlob(t *testing.T) {
	st, ctx, vaultID := newVault(t)
	h := hashN(t, 7)
	payload := bytes.Repeat([]byte("z"), 4096)

	created, err := st.WriteBlobFrom(ctx, vaultID, h, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("write blob from: %v", err)
	}
	if !created {
		t.Fatalf("first write: want created=true")
	}

	// Re-write the same hash → dedup (created=false).
	created, err = st.WriteBlobFrom(ctx, vaultID, h, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("re-write blob from: %v", err)
	}
	if created {
		t.Fatalf("second write: want created=false (dedup)")
	}

	rc, size, err := st.OpenBlob(ctx, vaultID, h)
	if err != nil {
		t.Fatalf("open blob: %v", err)
	}
	defer rc.Close()
	if size != int64(len(payload)) {
		t.Fatalf("size: want %d, got %d", len(payload), size)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read blob: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("bytes mismatch: got %d bytes", len(got))
	}

	if _, _, err := st.OpenBlob(ctx, vaultID, hashN(t, 8)); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("open missing: want ErrBlobNotFound, got %v", err)
	}
}

// hashN builds a deterministic, syntactically valid 64-hex blob key for index n.
func hashN(tb testing.TB, n int) domain.BlobHash {
	tb.Helper()
	h, err := domain.ParseBlobHash(fmt.Sprintf("%064x", n))
	if err != nil {
		tb.Fatalf("hashN(%d): %v", n, err)
	}
	return h
}

// newVault spins up a store under a fresh temp dir with one user owning one vault.
func newVault(tb testing.TB) (*Store, context.Context, string) {
	tb.Helper()
	return newVaultAt(tb, tb.TempDir())
}

// newVaultAt is newVault with an explicit data directory, so benchmarks can place
// the store (and its blob files) on real storage instead of a tmpfs temp dir. The
// blobs table has an FK to vaults, so a vault row must exist before any blob write.
func newVaultAt(tb testing.TB, dir string) (*Store, context.Context, string) {
	tb.Helper()
	st, err := Open(filepath.Join(dir, "test.db"), filepath.Join(dir, "blobs"))
	if err != nil {
		tb.Fatalf("open store: %v", err)
	}
	tb.Cleanup(func() { st.Close() })
	ctx := context.Background()

	uname, _ := domain.NewUsername("alice")
	pw, _ := domain.NewPassword("correct horse battery staple")
	u, err := st.CreateUser(ctx, uname, pw)
	if err != nil {
		tb.Fatalf("create user: %v", err)
	}
	const vaultID = "vault-1"
	if err := st.ClaimVault(ctx, vaultID, u.ID); err != nil {
		tb.Fatalf("claim vault: %v", err)
	}
	return st, ctx, vaultID
}

// TestWriteBlobsParallelCreatedFlags checks that the parallel batch write records
// every blob and returns created[] parallel to the input: true for first writes,
// false for hashes already present. Uses enough blobs to cross the worker fan-out.
func TestWriteBlobsParallelCreatedFlags(t *testing.T) {
	st, ctx, vaultID := newVault(t)

	// First batch: 200 distinct blobs, all new.
	first := make([]domain.BlobInput, 200)
	for i := range first {
		first[i] = domain.BlobInput{Hash: hashN(t, i), Data: []byte(fmt.Sprintf("blob-%d", i))}
	}
	created, err := st.WriteBlobs(ctx, vaultID, first)
	if err != nil {
		t.Fatalf("first batch: %v", err)
	}
	for i, c := range created {
		if !c {
			t.Fatalf("first batch created[%d]: want true", i)
		}
	}

	// Second batch overlaps the first on even indices; odd indices are new.
	second := make([]domain.BlobInput, 200)
	for i := range second {
		n := i // even i reuses first's hashes (0..198); odd i is fresh (1000+)
		if i%2 == 1 {
			n = 1000 + i
		}
		second[i] = domain.BlobInput{Hash: hashN(t, n), Data: []byte(fmt.Sprintf("blob-%d", n))}
	}
	created, err = st.WriteBlobs(ctx, vaultID, second)
	if err != nil {
		t.Fatalf("second batch: %v", err)
	}
	for i, c := range created {
		wantCreated := i%2 == 1 // even → dedup (false), odd → new (true)
		if c != wantCreated {
			t.Fatalf("second batch created[%d]: want %v, got %v", i, wantCreated, c)
		}
	}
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

// TestReadBlobsBatch covers the batch download path: present hashes come back
// with their exact bytes (across the worker fan-out), an absent hash is omitted
// (never an error), a duplicate present hash is returned once, and the combined
// size cap rejects an oversized batch before any bytes are read.
func TestReadBlobsBatch(t *testing.T) {
	st, ctx, vaultID := newVault(t)

	// 150 blobs — enough to cross the readBlobFilesParallel worker fan-out.
	const n = 150
	inputs := make([]domain.BlobInput, n)
	for i := range inputs {
		inputs[i] = domain.BlobInput{Hash: hashN(t, i), Data: []byte(fmt.Sprintf("blob-%d", i))}
	}
	if _, err := st.WriteBlobs(ctx, vaultID, inputs); err != nil {
		t.Fatalf("seed batch: %v", err)
	}

	// Request every stored hash plus one absent (hashN(9999)) and a duplicate.
	req := make([]domain.BlobHash, 0, n+2)
	for i := range inputs {
		req = append(req, hashN(t, i))
	}
	req = append(req, hashN(t, 9999), hashN(t, 0)) // absent + duplicate of index 0

	out, err := st.ReadBlobs(ctx, vaultID, req, 1<<30)
	if err != nil {
		t.Fatalf("read blobs: %v", err)
	}
	// n present, each once (absent omitted, duplicate collapsed).
	if len(out) != n {
		t.Fatalf("read blobs: want %d, got %d", n, len(out))
	}
	byHash := make(map[string][]byte, len(out))
	for _, b := range out {
		if _, dup := byHash[b.Hash.String()]; dup {
			t.Fatalf("read blobs: duplicate output for %s", b.Hash)
		}
		byHash[b.Hash.String()] = b.Data
	}
	for i := range inputs {
		got, ok := byHash[hashN(t, i).String()]
		if !ok {
			t.Fatalf("read blobs: missing index %d", i)
		}
		if want := fmt.Sprintf("blob-%d", i); string(got) != want {
			t.Fatalf("read blobs[%d]: want %q, got %q", i, want, got)
		}
	}
	if _, ok := byHash[hashN(t, 9999).String()]; ok {
		t.Fatalf("read blobs: absent hash should be omitted")
	}

	// Combined size cap: "blob-0".."blob-2" total 18 bytes; a 10-byte cap rejects
	// the whole batch (before any file is read).
	_, err = st.ReadBlobs(ctx, vaultID, []domain.BlobHash{hashN(t, 0), hashN(t, 1), hashN(t, 2)}, 10)
	if !errors.Is(err, ErrBlobBatchTooLarge) {
		t.Fatalf("size cap: want ErrBlobBatchTooLarge, got %v", err)
	}

	// Empty input is a nil-safe no-op.
	empty, err := st.ReadBlobs(ctx, vaultID, nil, 1<<30)
	if err != nil || len(empty) != 0 {
		t.Fatalf("read empty: got %v, %v", empty, err)
	}
}
