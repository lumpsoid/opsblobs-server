package domain

import (
	"errors"
	"testing"
)

func TestNewUsername(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr error
	}{
		{"plain", "alice", "alice", nil},
		{"trims surrounding whitespace", "  bob \t", "bob", nil},
		{"empty is rejected", "", "", ErrUsernameRequired},
		{"whitespace-only is rejected", "   ", "", ErrUsernameRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := NewUsername(tt.raw)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("NewUsername(%q) err = %v, want %v", tt.raw, err, tt.wantErr)
			}
			if err == nil && u.String() != tt.want {
				t.Fatalf("NewUsername(%q) = %q, want %q", tt.raw, u.String(), tt.want)
			}
		})
	}
}

func TestNewPassword(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr error
	}{
		{"exactly the minimum length", "12345678", nil},
		{"longer than minimum", "password123", nil},
		{"one short of the minimum", "1234567", ErrPasswordTooShort},
		{"empty", "", ErrPasswordTooShort},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := NewPassword(tt.raw)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("NewPassword(%q) err = %v, want %v", tt.raw, err, tt.wantErr)
			}
			if err == nil && p.Value() != tt.raw {
				t.Fatalf("NewPassword(%q).Value() = %q, want %q", tt.raw, p.Value(), tt.raw)
			}
		})
	}
}

func TestMinPasswordLenBoundary(t *testing.T) {
	// The rule lives in exactly one place; the boundary is MinPasswordLen chars.
	if _, err := NewPassword(string(make([]byte, MinPasswordLen))); err != nil {
		t.Fatalf("password of length MinPasswordLen should be valid, got %v", err)
	}
	if _, err := NewPassword(string(make([]byte, MinPasswordLen-1))); !errors.Is(err, ErrPasswordTooShort) {
		t.Fatalf("password shorter than MinPasswordLen should be rejected, got %v", err)
	}
}
