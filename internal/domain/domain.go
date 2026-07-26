// Package domain holds the pure business types, rules, and port interfaces for
// the vault-sync server. It has no knowledge of SQLite, HTTP, or any other
// infrastructure: dependencies point inward toward this package only.
//
// The shells (internal/httpapi, internal/web) depend on the narrow ports
// declared here (ports.go), not on any concrete persistence type. The store
// package implements those ports.
package domain

import (
	"sort"
	"time"
)

// User identifies an authenticated account. IsAdmin gates the admin panel; it is
// populated on the session path (FindSession) where that gate is enforced.
type User struct {
	ID       int64
	Username string
	IsAdmin  bool
}

// APIToken is the metadata for a device Bearer token (never the plaintext).
type APIToken struct {
	ID         int64
	Name       string
	Prefix     string
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

// VaultInfo summarises a vault for the dashboard.
type VaultInfo struct {
	VaultID   string
	HeadSeq   int64
	OpCount   int64
	BlobCount int64
	BlobBytes int64
}

// AdminVaultInfo summarises a vault across all owners for the admin panel. It
// adds the owning account and a last-activity timestamp (the server receive
// time of the newest op, i.e. last write; nil if the vault has no ops yet).
type AdminVaultInfo struct {
	VaultID      string
	OwnerID      int64
	OwnerName    string
	HeadSeq      int64
	OpCount      int64
	BlobCount    int64
	BlobBytes    int64
	LastActivity *time.Time
}

// OwnerStorageSummary rolls up storage usage across every vault owned by one
// account, for the admin panel's storage dashboard.
type OwnerStorageSummary struct {
	OwnerID    int64
	OwnerName  string
	VaultCount int
	BlobCount  int64
	BlobBytes  int64
}

// SummarizeStorageByOwner groups vaults (as already fetched via
// AdminVaultLister.ListAllVaults) by owner, summing blob counts/bytes into one
// row per owner, sorted by BlobBytes descending — so the heaviest user is
// always the first row. Blob storage is not deduplicated across vaults (each
// vault has its own private blob subtree), so summing BlobBytes across all
// vaults is an accurate, non-double-counting server-wide total.
func SummarizeStorageByOwner(vaults []AdminVaultInfo) (byOwner []OwnerStorageSummary, totalBytes int64) {
	order := make([]int64, 0)
	byID := make(map[int64]*OwnerStorageSummary)
	for _, v := range vaults {
		s, ok := byID[v.OwnerID]
		if !ok {
			s = &OwnerStorageSummary{OwnerID: v.OwnerID, OwnerName: v.OwnerName}
			byID[v.OwnerID] = s
			order = append(order, v.OwnerID)
		}
		s.VaultCount++
		s.BlobCount += v.BlobCount
		s.BlobBytes += v.BlobBytes
		totalBytes += v.BlobBytes
	}
	byOwner = make([]OwnerStorageSummary, 0, len(order))
	for _, id := range order {
		byOwner = append(byOwner, *byID[id])
	}
	sort.SliceStable(byOwner, func(i, j int) bool {
		return byOwner[i].BlobBytes > byOwner[j].BlobBytes
	})
	return byOwner, totalBytes
}

// StoredOp is one server-sequenced op as pulled from the log.
type StoredOp struct {
	Seq        int64
	DeviceID   string
	TS         int64
	Ciphertext string
	BlobRefs   []string
}

// AppendInput is one op a client wants to append.
type AppendInput struct {
	ClientOpID string
	DeviceID   string
	Ciphertext string
	BlobRefs   []string
}

// Assigned maps a clientOpId to the seq the server gave it.
type Assigned struct {
	ClientOpID string
	Seq        int64
}
