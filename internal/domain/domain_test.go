package domain_test

import (
	"testing"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

func TestSummarizeStorageByOwnerEmpty(t *testing.T) {
	byOwner, total := domain.SummarizeStorageByOwner(nil)
	if len(byOwner) != 0 {
		t.Fatalf("byOwner = %v, want empty", byOwner)
	}
	if total != 0 {
		t.Fatalf("total = %d, want 0", total)
	}
}

func TestSummarizeStorageByOwnerMultipleVaultsPerOwner(t *testing.T) {
	vaults := []domain.AdminVaultInfo{
		{VaultID: "v1", OwnerID: 1, OwnerName: "alice", BlobCount: 3, BlobBytes: 300},
		{VaultID: "v2", OwnerID: 1, OwnerName: "alice", BlobCount: 2, BlobBytes: 200},
		{VaultID: "v3", OwnerID: 2, OwnerName: "bob", BlobCount: 10, BlobBytes: 1000},
	}

	byOwner, total := domain.SummarizeStorageByOwner(vaults)

	if total != 1500 {
		t.Fatalf("total = %d, want 1500", total)
	}
	if len(byOwner) != 2 {
		t.Fatalf("len(byOwner) = %d, want 2", len(byOwner))
	}
	// Sorted by BlobBytes descending: bob (1000) before alice's rollup (500).
	if byOwner[0].OwnerName != "bob" || byOwner[0].BlobBytes != 1000 || byOwner[0].VaultCount != 1 || byOwner[0].BlobCount != 10 {
		t.Fatalf("byOwner[0] = %+v, want bob rollup", byOwner[0])
	}
	if byOwner[1].OwnerName != "alice" || byOwner[1].BlobBytes != 500 || byOwner[1].VaultCount != 2 || byOwner[1].BlobCount != 5 {
		t.Fatalf("byOwner[1] = %+v, want alice rollup", byOwner[1])
	}

	var sum int64
	for _, o := range byOwner {
		sum += o.BlobBytes
	}
	if sum != total {
		t.Fatalf("sum of per-owner bytes = %d, want %d", sum, total)
	}
}
