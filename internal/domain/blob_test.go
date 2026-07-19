package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestParseBlobHash(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{"64-char sha256 hex", strings.Repeat("a", 64), false},
		{"minimum 8 hex chars", "0123abcd", false},
		{"maximum 128 hex chars", strings.Repeat("f", 128), false},
		{"empty", "", true},
		{"too short (7 chars)", "0123abc", true},
		{"too long (129 chars)", strings.Repeat("a", 129), true},
		{"uppercase hex rejected", strings.Repeat("A", 64), true},
		{"non-hex letter", strings.Repeat("g", 64), true},
		{"path traversal chars", "../../etc/passwd", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, err := ParseBlobHash(tc.raw)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidHash) {
					t.Errorf("ParseBlobHash(%q) err = %v, want ErrInvalidHash", tc.raw, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseBlobHash(%q) unexpected err: %v", tc.raw, err)
			}
			if h.String() != tc.raw {
				t.Errorf("String() = %q, want %q", h.String(), tc.raw)
			}
		})
	}
}
