// Package usecase holds application use cases: thin orchestrators that fetch
// via narrow domain ports, call DOWN into the domain for every verdict, and
// persist — the use-case body contains zero business decisions (contract §2
// ladder L4, "fetching never decides").
package usecase

import (
	"context"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

// VaultAccess orchestrates first-touch vault claiming and owner verification. It
// satisfies domain.VaultAccess for the sync shell, but owns no rules of its own:
// the ownership verdict is domain.DecideVaultAccess, and the reads/writes go
// through two narrow ports.
type VaultAccess struct {
	Owners  domain.VaultOwnerReader
	Claimer domain.VaultClaimer
}

// EnsureVaultAccess grants access if the requester already owns the vault,
// claims it on first touch, or returns domain.ErrVaultForbidden if another
// account owns it. The flow is fetch → decide → (maybe) claim → re-read to
// confirm we won any race with a concurrent first-touch.
func (uc VaultAccess) EnsureVaultAccess(ctx context.Context, vaultID string, userID int64) error {
	owner, err := uc.Owners.VaultOwner(ctx, vaultID)
	if err != nil {
		return err
	}
	claim, err := domain.DecideVaultAccess(owner, userID)
	if err != nil {
		return err
	}
	if !claim {
		return nil // requester already owns it
	}

	if err := uc.Claimer.ClaimVault(ctx, vaultID, userID); err != nil {
		return err
	}
	// ClaimVault is a no-op on conflict, so a racing account may have won. Re-read
	// and let the domain render the verdict again — now the loser sees the winner.
	owner, err = uc.Owners.VaultOwner(ctx, vaultID)
	if err != nil {
		return err
	}
	_, err = domain.DecideVaultAccess(owner, userID)
	return err
}
