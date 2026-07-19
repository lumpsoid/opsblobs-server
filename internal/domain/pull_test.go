package domain

import "testing"

func TestResolvePullWindow(t *testing.T) {
	bounds := PullBounds{Default: 500, Max: 2000}

	tests := []struct {
		name      string
		sinceRaw  int64
		limitRaw  int64
		wantSince int64
		wantLimit int
	}{
		{"normal", 42, 100, 42, 100},
		{"limit absent (zero) → default", 42, 0, 42, 500},
		{"limit negative → default", 42, -5, 42, 500},
		{"limit above max → clamped", 0, 9999, 0, 2000},
		{"limit exactly max → kept", 0, 2000, 0, 2000},
		{"since negative → floored at 0", -7, 100, 0, 100},
		{"both bad → floored and defaulted", -1, -1, 0, 500},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := ResolvePullWindow(tc.sinceRaw, tc.limitRaw, bounds)
			if w.Since() != tc.wantSince {
				t.Errorf("Since() = %d, want %d", w.Since(), tc.wantSince)
			}
			if w.Limit() != tc.wantLimit {
				t.Errorf("Limit() = %d, want %d", w.Limit(), tc.wantLimit)
			}
		})
	}
}
