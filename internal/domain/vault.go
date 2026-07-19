package domain

// DecideVaultAccess renders the vault-ownership verdict from already-fetched
// data (contract §2 ladder L3): it decides, it never fetches. A vaultId is an
// opaque client-generated identifier; the first authenticated account to touch
// it becomes its owner, and only that account may access it thereafter (spec
// §9.2, account-scoped claim).
//
// existingOwner is the current owner's user id, or nil if the vault has never
// been claimed. The verdict is:
//   - unclaimed (nil)          → (claim=true, nil):  the requester should claim it.
//   - owned by the requester   → (claim=false, nil): access granted, nothing to do.
//   - owned by another account → (false, ErrVaultForbidden).
func DecideVaultAccess(existingOwner *int64, requester int64) (claim bool, err error) {
	if existingOwner == nil {
		return true, nil
	}
	if *existingOwner != requester {
		return false, ErrVaultForbidden
	}
	return false, nil
}
