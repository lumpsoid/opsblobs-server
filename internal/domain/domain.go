// Package domain holds the pure business types, rules, and port interfaces for
// the vault-sync server. It has no knowledge of SQLite, HTTP, or any other
// infrastructure: dependencies point inward toward this package only.
//
// The shells (internal/httpapi, internal/web) depend on the narrow ports
// declared here (ports.go), not on any concrete persistence type. The store
// package implements those ports.
package domain

import "time"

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
