package domain

import (
	"errors"
	"testing"
	"time"
)

func TestDecideLoginAttempt(t *testing.T) {
	bounds := LoginThrottleBounds{MaxAttempts: 3, Window: 5 * time.Minute}

	tests := []struct {
		name     string
		failures int
		wantErr  bool
	}{
		{"no failures yet", 0, false},
		{"under the cap", 2, false},
		{"exactly at the cap", 3, true},
		{"over the cap", 4, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := DecideLoginAttempt(tc.failures, bounds)
			if tc.wantErr {
				if !errors.Is(err, ErrTooManyAttempts) {
					t.Errorf("DecideLoginAttempt(%d, ...) err = %v, want ErrTooManyAttempts", tc.failures, err)
				}
				return
			}
			if err != nil {
				t.Errorf("DecideLoginAttempt(%d, ...) = %v, want nil", tc.failures, err)
			}
		})
	}
}
