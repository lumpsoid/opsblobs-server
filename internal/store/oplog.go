package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

// ── Vault ownership ───────────────────────────────────────────────────────────

// VaultOwner returns the account id that owns vaultID, or nil if the vault has
// never been claimed. It only reads — the claim-or-verify verdict lives in the
// domain (domain.DecideVaultAccess), orchestrated by the vault-access use case.
func (s *Store) VaultOwner(ctx context.Context, vaultID string) (*int64, error) {
	var owner int64
	err := s.db.QueryRowContext(ctx, `SELECT owner_id FROM vaults WHERE vault_id = ?`, vaultID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &owner, nil
}

// ClaimVault records userID as the owner of vaultID on first claim. It is a
// no-op if the vault is already owned (ON CONFLICT DO NOTHING), so a racing
// first-touch can never overwrite the winner. A vaultId is an opaque
// client-generated identifier (spec §9.2, account-scoped claim).
func (s *Store) ClaimVault(ctx context.Context, vaultID string, userID int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO vaults(vault_id, owner_id, head_seq, created_at)
		 VALUES(?,?,0,?)
		 ON CONFLICT(vault_id) DO NOTHING`, vaultID, userID, nowMS())
	return err
}

// DeleteVault erases a vault and everything under it: the on-disk blob bytes
// plus the vault row, whose ON DELETE CASCADE removes the vault's ops and blob
// metadata (spec §9.2). Bytes are removed first — os.RemoveAll is a no-op if the
// directory never existed — so a mid-way failure leaves the authoritative vault
// row intact rather than pointing at missing bytes. It is idempotent: deleting a
// vault that no longer exists is a successful no-op.
//
// This is an admin destructive action; the caller (the /admin panel) gates it.
func (s *Store) DeleteVault(ctx context.Context, vaultID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := os.RemoveAll(s.vaultBlobDir(vaultID)); err != nil {
		return fmt.Errorf("remove vault blobs: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM vaults WHERE vault_id = ?`, vaultID); err != nil {
		return fmt.Errorf("delete vault row: %w", err)
	}
	return nil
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

// ListAllVaults returns every managed vault with usage stats and its owning
// account, for the admin panel. LastActivity is MAX(ops.ts) — the newest op's
// server receive time (last write), left nil when a vault has no ops yet.
func (s *Store) ListAllVaults(ctx context.Context) ([]AdminVaultInfo, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT v.vault_id, v.owner_id, u.username, v.head_seq,
		        (SELECT COUNT(*) FROM ops o WHERE o.vault_id = v.vault_id),
		        (SELECT COUNT(*) FROM blobs b WHERE b.vault_id = v.vault_id),
		        (SELECT COALESCE(SUM(size),0) FROM blobs b WHERE b.vault_id = v.vault_id),
		        (SELECT MAX(ts) FROM ops o WHERE o.vault_id = v.vault_id)
		   FROM vaults v JOIN users u ON u.id = v.owner_id
		  ORDER BY v.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AdminVaultInfo
	for rows.Next() {
		var vi AdminVaultInfo
		var lastTS sql.NullInt64
		if err := rows.Scan(&vi.VaultID, &vi.OwnerID, &vi.OwnerName, &vi.HeadSeq,
			&vi.OpCount, &vi.BlobCount, &vi.BlobBytes, &lastTS); err != nil {
			return nil, err
		}
		if lastTS.Valid {
			ts := time.UnixMilli(lastTS.Int64)
			vi.LastActivity = &ts
		}
		out = append(out, vi)
	}
	return out, rows.Err()
}

// ── Oplog ─────────────────────────────────────────────────────────────────────

// PullOps returns ops with seq > w.Since(), ascending, up to w.Limit(). The
// window arrives already defaulted and clamped (ResolvePullWindow), so this
// method only fetches. The batch is atomic w.r.t. a single append transaction.
func (s *Store) PullOps(ctx context.Context, vaultID string, w PullWindow) (ops []StoredOp, nextCursor int64, hasMore bool, err error) {
	since, limit := w.Since(), w.Limit()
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

// firstMissingBlobRef reports the first blob ref among the fresh ops (scanning
// ops in input order, refs within an op in order) that the vault does not have,
// or "" if all refs are present. It resolves the whole batch's distinct refs with
// one chunked presence query (presentBlobs) rather than a SELECT per ref, while
// still reporting exactly the ref the old per-ref loop would have flagged first.
func firstMissingBlobRef(ctx context.Context, q queryer, vaultID string, ops []AppendInput, freshIdx []int) (string, error) {
	distinct := make(map[string]struct{})
	for _, i := range freshIdx {
		for _, ref := range ops[i].BlobRefs {
			distinct[ref] = struct{}{}
		}
	}
	if len(distinct) == 0 {
		return "", nil
	}
	refs := make([]string, 0, len(distinct))
	for ref := range distinct {
		refs = append(refs, ref)
	}
	present, err := presentBlobs(ctx, q, vaultID, refs)
	if err != nil {
		return "", err
	}
	for _, i := range freshIdx {
		for _, ref := range ops[i].BlobRefs {
			if _, ok := present[ref]; !ok {
				return ref, nil
			}
		}
	}
	return "", nil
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

	assigned := make([]Assigned, len(ops))
	// Classify each op: an idempotent replay keeps its prior seq; a fresh op is
	// queued for insertion. freshIdx holds the input indices of the fresh ops, so
	// seq assignment and the assigned slice stay in input order.
	freshIdx := make([]int, 0, len(ops))
	for i, op := range ops {
		var prior int64
		err := tx.QueryRowContext(ctx,
			`SELECT seq FROM ops WHERE vault_id = ? AND client_op_id = ?`,
			vaultID, op.ClientOpID).Scan(&prior)
		if err == nil {
			assigned[i] = Assigned{ClientOpID: op.ClientOpID, Seq: prior}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, 0, err
		}
		freshIdx = append(freshIdx, i)
	}

	// All referenced blobs must already be uploaded (spec §4.2). Validate every
	// fresh op's refs with one chunked presence query for the whole batch instead
	// of a query per ref, then report the first missing ref in input order (refs
	// within an op in order) — the same ref the old per-ref loop would have flagged.
	if ref, err := firstMissingBlobRef(ctx, tx, vaultID, ops, freshIdx); err != nil {
		return nil, 0, err
	} else if ref != "" {
		return nil, 0, fmt.Errorf("%w: %s", ErrMissingBlob, ref)
	}

	for _, i := range freshIdx {
		op := ops[i]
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
		assigned[i] = Assigned{ClientOpID: op.ClientOpID, Seq: head}
	}

	if _, err := tx.ExecContext(ctx, `UPDATE vaults SET head_seq = ? WHERE vault_id = ?`, head, vaultID); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return assigned, head, nil
}
