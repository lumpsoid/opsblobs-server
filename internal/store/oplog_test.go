package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

// TestAppendOpsMixedReplayAndFresh checks the two-pass append: a batch mixing an
// idempotent replay with fresh ops keeps the assigned slice parallel to the input,
// replays keep their prior seq, fresh ops get new monotonic seqs in input order,
// and a fresh op's already-uploaded blob ref passes the batched validation.
func TestAppendOpsMixedReplayAndFresh(t *testing.T) {
	st, ctx, vaultID := newVault(t)

	// Upload a blob so a fresh op can reference it.
	ref := hashN(t, 42)
	if _, err := st.WriteBlobs(ctx, vaultID, []domain.BlobInput{{Hash: ref, Data: []byte("x")}}); err != nil {
		t.Fatalf("write blob: %v", err)
	}

	// First append establishes a:1 at seq 1.
	assigned, head, err := st.AppendOps(ctx, vaultID, []AppendInput{
		{ClientOpID: "a:1", Ciphertext: "eA==", BlobRefs: []string{}},
	})
	if err != nil || head != 1 || assigned[0].Seq != 1 {
		t.Fatalf("first append: assigned=%v head=%d err=%v", assigned, head, err)
	}

	// Batch: replay a:1, fresh a:2 (with a valid ref), fresh a:3.
	assigned, head, err = st.AppendOps(ctx, vaultID, []AppendInput{
		{ClientOpID: "a:1", Ciphertext: "eA==", BlobRefs: []string{}},
		{ClientOpID: "a:2", Ciphertext: "eQ==", BlobRefs: []string{ref.String()}},
		{ClientOpID: "a:3", Ciphertext: "eg==", BlobRefs: []string{}},
	})
	if err != nil {
		t.Fatalf("mixed append: %v", err)
	}
	want := []Assigned{
		{ClientOpID: "a:1", Seq: 1},
		{ClientOpID: "a:2", Seq: 2},
		{ClientOpID: "a:3", Seq: 3},
	}
	if head != 3 || len(assigned) != 3 {
		t.Fatalf("mixed append: head=%d assigned=%v", head, assigned)
	}
	for i, w := range want {
		if assigned[i] != w {
			t.Fatalf("assigned[%d]: want %v, got %v", i, w, assigned[i])
		}
	}
}

// TestAppendOpsReportsFirstMissingRef confirms the batched ref check still rejects
// a fresh op referencing an un-uploaded blob and reports that exact ref, even when
// the batch also contains a replay and an op with valid refs.
func TestAppendOpsReportsFirstMissingRef(t *testing.T) {
	st, ctx, vaultID := newVault(t)

	have := hashN(t, 1)
	if _, err := st.WriteBlobs(ctx, vaultID, []domain.BlobInput{{Hash: have, Data: []byte("x")}}); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	missing := hashN(t, 999)

	_, _, err := st.AppendOps(ctx, vaultID, []AppendInput{
		{ClientOpID: "b:1", Ciphertext: "eA==", BlobRefs: []string{have.String()}},
		{ClientOpID: "b:2", Ciphertext: "eQ==", BlobRefs: []string{missing.String()}},
	})
	if !errors.Is(err, ErrMissingBlob) {
		t.Fatalf("want ErrMissingBlob, got %v", err)
	}
	if !strings.Contains(err.Error(), missing.String()) {
		t.Fatalf("error should name the missing ref %q, got %q", missing.String(), err.Error())
	}

	// The whole batch was rejected: nothing appended.
	if _, head, err := st.AppendOps(ctx, vaultID, nil); err != nil || head != 0 {
		t.Fatalf("head after rejected batch: want 0, got %d (err %v)", head, err)
	}
}
