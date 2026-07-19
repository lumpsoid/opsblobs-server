package domain

import (
	"testing"
	"time"
)

func TestSessionIsExpired(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	sess := Session{User: User{ID: 1, Username: "alice"}, ExpiresAt: base}

	tests := []struct {
		name string
		now  time.Time
		want bool
	}{
		{"before expiry → live", base.Add(-time.Minute), false},
		{"exactly at expiry → live", base, false},
		{"after expiry → expired", base.Add(time.Nanosecond), true},
		{"long after expiry → expired", base.Add(time.Hour), true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sess.IsExpired(tc.now); got != tc.want {
				t.Errorf("IsExpired(%v) = %v, want %v", tc.now, got, tc.want)
			}
		})
	}
}
