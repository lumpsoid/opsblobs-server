package domain

import (
	"errors"
	"testing"
)

func TestDecideVaultAccess(t *testing.T) {
	owner := func(id int64) *int64 { return &id }

	tests := []struct {
		name      string
		owner     *int64
		requester int64
		wantClaim bool
		wantErr   error
	}{
		{"unclaimed → claim", nil, 7, true, nil},
		{"owned by requester → granted", owner(7), 7, false, nil},
		{"owned by another → forbidden", owner(7), 8, false, ErrVaultForbidden},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			claim, err := DecideVaultAccess(tc.owner, tc.requester)
			if claim != tc.wantClaim {
				t.Errorf("claim = %v, want %v", claim, tc.wantClaim)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
