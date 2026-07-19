package domain

import "testing"

func TestNewTokenName(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"plain name kept", "laptop", "laptop"},
		{"surrounding whitespace trimmed", "  phone  ", "phone"},
		{"empty → default", "", DefaultTokenName},
		{"whitespace-only → default", "   ", DefaultTokenName},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := NewTokenName(tc.raw).String(); got != tc.want {
				t.Errorf("NewTokenName(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
