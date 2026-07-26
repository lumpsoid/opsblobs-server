package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

// newAccountStore spins up a store under a fresh temp dir with one registered
// user, without the vault-claiming newVault does (accounts don't need one).
func newAccountStore(tb testing.TB) (*Store, context.Context) {
	tb.Helper()
	dir := tb.TempDir()
	st, err := Open(filepath.Join(dir, "test.db"), filepath.Join(dir, "blobs"))
	if err != nil {
		tb.Fatalf("open store: %v", err)
	}
	tb.Cleanup(func() { st.Close() })
	ctx := context.Background()

	uname, _ := domain.NewUsername("alice")
	pw, _ := domain.NewPassword("correct horse battery staple")
	if _, err := st.CreateUser(ctx, uname, pw); err != nil {
		tb.Fatalf("create user: %v", err)
	}
	return st, ctx
}

// TestAuthenticateUnknownUsernameReturnsErrBadPassword covers P3: an unknown
// username must not be distinguishable from a known username with a wrong
// password by error value (that distinction is the enumeration signal).
func TestAuthenticateUnknownUsernameReturnsErrBadPassword(t *testing.T) {
	st, ctx := newAccountStore(t)

	_, err := st.Authenticate(ctx, "nonexistent-user", "anything")
	if !errors.Is(err, ErrBadPassword) {
		t.Fatalf("unknown username: got %v, want ErrBadPassword", err)
	}
	if errors.Is(err, ErrNoUser) {
		t.Fatalf("unknown username: got ErrNoUser, want it not to surface from Authenticate")
	}
}

func TestAuthenticateWrongPasswordReturnsErrBadPassword(t *testing.T) {
	st, ctx := newAccountStore(t)

	_, err := st.Authenticate(ctx, "alice", "wrong password")
	if !errors.Is(err, ErrBadPassword) {
		t.Fatalf("wrong password: got %v, want ErrBadPassword", err)
	}
}

func TestAuthenticateSuccess(t *testing.T) {
	st, ctx := newAccountStore(t)

	u, err := st.Authenticate(ctx, "alice", "correct horse battery staple")
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if u.Username != "alice" {
		t.Fatalf("authenticated user = %q, want alice", u.Username)
	}
}

// TestAuthenticateTimingUnknownVsWrongPassword is a coarse regression guard for
// the timing side channel P3 closes: both the unknown-username path and the
// known-username-wrong-password path must pay bcrypt's cost, so their latency
// should be comparable rather than the unknown path returning near-instantly.
// This is not a precise timing-attack test (DB/GC/scheduler noise is real) —
// it only checks that the unknown-username path takes at least a large
// fraction of the known-user path's time, i.e. it didn't skip bcrypt entirely.
func TestAuthenticateTimingUnknownVsWrongPassword(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test skipped in -short mode")
	}
	st, ctx := newAccountStore(t)

	measure := func(username, password string) time.Duration {
		start := time.Now()
		_, _ = st.Authenticate(ctx, username, password)
		return time.Since(start)
	}

	// Warm up (first bcrypt call can be slower due to cold caches/scheduling).
	measure("alice", "wrong password")

	const samples = 5
	var knownTotal, unknownTotal time.Duration
	for i := 0; i < samples; i++ {
		knownTotal += measure("alice", "wrong password")
		unknownTotal += measure("nonexistent-user", "wrong password")
	}

	known := knownTotal / samples
	unknown := unknownTotal / samples
	// The unknown-username path should be at least half the known path's
	// duration — if bcrypt were skipped for unknown usernames (the pre-P3
	// behavior), it would be orders of magnitude faster, not merely a bit
	// faster.
	if unknown < known/2 {
		t.Fatalf("unknown-username path (%v) is much faster than known-user wrong-password path (%v); bcrypt may be getting skipped", unknown, known)
	}
}
