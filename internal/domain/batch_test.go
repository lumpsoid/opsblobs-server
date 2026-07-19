package domain

import (
	"errors"
	"testing"
)

func TestCheckBatchSize(t *testing.T) {
	const max = 3

	tests := []struct {
		name    string
		n       int
		wantErr bool
	}{
		{"under the cap", 2, false},
		{"exactly at the cap", 3, false},
		{"empty batch", 0, false},
		{"over the cap", 4, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckBatchSize(tc.n, max)
			if tc.wantErr {
				if !errors.Is(err, ErrBatchTooLarge) {
					t.Errorf("CheckBatchSize(%d, %d) err = %v, want ErrBatchTooLarge", tc.n, max, err)
				}
				return
			}
			if err != nil {
				t.Errorf("CheckBatchSize(%d, %d) = %v, want nil", tc.n, max, err)
			}
		})
	}
}
