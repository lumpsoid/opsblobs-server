package usecase

import (
	"context"
	"errors"
	"testing"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

// memVaults is an in-memory fake for both narrow vault ports — the cheap variant
// the narrow-port refactor (F1) was meant to unlock: this whole file tests the
// orchestration with no SQLite, no HTTP, no mocks framework.
type memVaults struct {
	owner map[string]int64
	// raceFirstReadNil makes the first VaultOwner call report "unclaimed" even
	// when owner is already set, to simulate a concurrent first-touch that wins
	// between our read and our claim.
	raceFirstReadNil bool
	reads            int
}

func (m *memVaults) VaultOwner(_ context.Context, vaultID string) (*int64, error) {
	m.reads++
	if m.raceFirstReadNil && m.reads == 1 {
		return nil, nil
	}
	if id, ok := m.owner[vaultID]; ok {
		return &id, nil
	}
	return nil, nil
}

// ClaimVault mirrors the store's ON CONFLICT DO NOTHING: it only sets the owner
// if the vault is currently unclaimed.
func (m *memVaults) ClaimVault(_ context.Context, vaultID string, userID int64) error {
	if _, ok := m.owner[vaultID]; !ok {
		m.owner[vaultID] = userID
	}
	return nil
}

func TestEnsureVaultAccess(t *testing.T) {
	const vault = "v1"

	t.Run("first touch claims the vault", func(t *testing.T) {
		m := &memVaults{owner: map[string]int64{}}
		uc := VaultAccess{Owners: m, Claimer: m}
		if err := uc.EnsureVaultAccess(context.Background(), vault, 7); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if m.owner[vault] != 7 {
			t.Errorf("owner = %d, want 7", m.owner[vault])
		}
	})

	t.Run("owner re-accessing is granted without re-claim", func(t *testing.T) {
		m := &memVaults{owner: map[string]int64{vault: 7}}
		uc := VaultAccess{Owners: m, Claimer: m}
		if err := uc.EnsureVaultAccess(context.Background(), vault, 7); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
	})

	t.Run("another account is forbidden", func(t *testing.T) {
		m := &memVaults{owner: map[string]int64{vault: 7}}
		uc := VaultAccess{Owners: m, Claimer: m}
		err := uc.EnsureVaultAccess(context.Background(), vault, 8)
		if !errors.Is(err, domain.ErrVaultForbidden) {
			t.Fatalf("err = %v, want ErrVaultForbidden", err)
		}
	})

	t.Run("lost race is caught by the confirm read", func(t *testing.T) {
		// The vault is already owned by 7, but our first read sees it unclaimed;
		// our claim no-ops, and the confirm read must reject account 8.
		m := &memVaults{owner: map[string]int64{vault: 7}, raceFirstReadNil: true}
		uc := VaultAccess{Owners: m, Claimer: m}
		err := uc.EnsureVaultAccess(context.Background(), vault, 8)
		if !errors.Is(err, domain.ErrVaultForbidden) {
			t.Fatalf("err = %v, want ErrVaultForbidden", err)
		}
	})
}
