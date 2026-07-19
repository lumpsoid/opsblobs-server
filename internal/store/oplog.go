package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ── Vault ownership ───────────────────────────────────────────────────────────

// EnsureVaultAccess claims the vault for userID on first use, or verifies the
// existing owner. A vaultId is an opaque client-generated identifier; the first
// authenticated account to touch it becomes its owner, and only that account's
// tokens may access it thereafter (spec §9.2, resolved: account-scoped claim).
func (s *Store) EnsureVaultAccess(ctx context.Context, vaultID string, userID int64) error {
	var owner int64
	err := s.db.QueryRowContext(ctx, `SELECT owner_id FROM vaults WHERE vault_id = ?`, vaultID).Scan(&owner)
	switch {
	case err == nil:
		if owner != userID {
			return ErrVaultForbidden
		}
		return nil
	case errors.Is(err, sql.ErrNoRows):
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		// Re-check under the write lock, then claim.
		_, err := s.db.ExecContext(ctx,
			`INSERT INTO vaults(vault_id, owner_id, head_seq, created_at)
			 VALUES(?,?,0,?)
			 ON CONFLICT(vault_id) DO NOTHING`, vaultID, userID, nowMS())
		if err != nil {
			return err
		}
		// Confirm we (and not a racing account) own it.
		if err := s.db.QueryRowContext(ctx, `SELECT owner_id FROM vaults WHERE vault_id = ?`, vaultID).Scan(&owner); err != nil {
			return err
		}
		if owner != userID {
			return ErrVaultForbidden
		}
		return nil
	default:
		return err
	}
}

// VaultInfo summarises a vault for the dashboard.
type VaultInfo struct {
	VaultID   string
	HeadSeq   int64
	OpCount   int64
	BlobCount int64
	BlobBytes int64
}

// ListVaults returns the vaults owned by a user with basic usage stats.
func (s *Store) ListVaults(ctx context.Context, userID int64) ([]VaultInfo, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT v.vault_id, v.head_seq,
		        (SELECT COUNT(*) FROM ops o WHERE o.vault_id = v.vault_id),
		        (SELECT COUNT(*) FROM blobs b WHERE b.vault_id = v.vault_id),
		        (SELECT COALESCE(SUM(size),0) FROM blobs b WHERE b.vault_id = v.vault_id)
		   FROM vaults v WHERE v.owner_id = ? ORDER BY v.created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VaultInfo
	for rows.Next() {
		var vi VaultInfo
		if err := rows.Scan(&vi.VaultID, &vi.HeadSeq, &vi.OpCount, &vi.BlobCount, &vi.BlobBytes); err != nil {
			return nil, err
		}
		out = append(out, vi)
	}
	return out, rows.Err()
}

// ── Oplog ─────────────────────────────────────────────────────────────────────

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

// PullOps returns ops with seq > since, ascending, up to limit. The batch is
// atomic w.r.t. a single append transaction.
func (s *Store) PullOps(ctx context.Context, vaultID string, since int64, limit int) (ops []StoredOp, nextCursor int64, hasMore bool, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, device_id, ts, ciphertext, blob_refs
		   FROM ops WHERE vault_id = ? AND seq > ?
		  ORDER BY seq ASC LIMIT ?`, vaultID, since, limit+1)
	if err != nil {
		return nil, since, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var op StoredOp
		var refsJSON string
		if err := rows.Scan(&op.Seq, &op.DeviceID, &op.TS, &op.Ciphertext, &refsJSON); err != nil {
			return nil, since, false, err
		}
		if err := json.Unmarshal([]byte(refsJSON), &op.BlobRefs); err != nil {
			return nil, since, false, err
		}
		if op.BlobRefs == nil {
			op.BlobRefs = []string{}
		}
		ops = append(ops, op)
	}
	if err := rows.Err(); err != nil {
		return nil, since, false, err
	}
	if len(ops) > limit {
		hasMore = true
		ops = ops[:limit]
	}
	nextCursor = since
	if len(ops) > 0 {
		nextCursor = ops[len(ops)-1].Seq
	}
	return ops, nextCursor, hasMore, nil
}

// AppendOps atomically appends ops to a vault's log, assigning monotonic seqs.
// Idempotent by clientOpId: re-posting an existing clientOpId returns its prior
// seq without appending. If any (new) op references a blob not in the store, the
// whole batch is rejected with ErrMissingBlob. Returns the assignments and the
// vault's head cursor after the batch.
//
// The caller must have verified vault access (EnsureVaultAccess).
func (s *Store) AppendOps(ctx context.Context, vaultID string, ops []AppendInput) ([]Assigned, int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var head int64
	if err := tx.QueryRowContext(ctx, `SELECT head_seq FROM vaults WHERE vault_id = ?`, vaultID).Scan(&head); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, fmt.Errorf("vault %q not found", vaultID)
		}
		return nil, 0, err
	}

	assigned := make([]Assigned, 0, len(ops))
	for _, op := range ops {
		// Idempotent replay?
		var prior int64
		err := tx.QueryRowContext(ctx,
			`SELECT seq FROM ops WHERE vault_id = ? AND client_op_id = ?`,
			vaultID, op.ClientOpID).Scan(&prior)
		if err == nil {
			assigned = append(assigned, Assigned{ClientOpID: op.ClientOpID, Seq: prior})
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, 0, err
		}

		// All referenced blobs must already be uploaded (spec §4.2).
		for _, ref := range op.BlobRefs {
			var one int
			e := tx.QueryRowContext(ctx, `SELECT 1 FROM blobs WHERE vault_id = ? AND hash = ?`, vaultID, ref).Scan(&one)
			if errors.Is(e, sql.ErrNoRows) {
				return nil, 0, fmt.Errorf("%w: %s", ErrMissingBlob, ref)
			}
			if e != nil {
				return nil, 0, e
			}
		}

		refs := op.BlobRefs
		if refs == nil {
			refs = []string{}
		}
		refsJSON, err := json.Marshal(refs)
		if err != nil {
			return nil, 0, err
		}
		head++
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO ops(vault_id, seq, client_op_id, device_id, ts, ciphertext, blob_refs)
			 VALUES(?,?,?,?,?,?,?)`,
			vaultID, head, op.ClientOpID, op.DeviceID, nowMS(), op.Ciphertext, string(refsJSON)); err != nil {
			return nil, 0, err
		}
		assigned = append(assigned, Assigned{ClientOpID: op.ClientOpID, Seq: head})
	}

	if _, err := tx.ExecContext(ctx, `UPDATE vaults SET head_seq = ? WHERE vault_id = ?`, head, vaultID); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return assigned, head, nil
}
