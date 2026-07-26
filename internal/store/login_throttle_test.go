package store

import (
	"testing"
	"time"
)

func TestLoginThrottle(t *testing.T) {
	clock := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	th := &LoginThrottle{
		window:  time.Minute,
		now:     func() time.Time { return clock },
		entries: make(map[string]loginWindow),
	}

	if got := th.Failures("alice"); got != 0 {
		t.Fatalf("Failures on unseen key = %d, want 0", got)
	}

	th.RecordFailure("alice")
	th.RecordFailure("alice")
	if got := th.Failures("alice"); got != 2 {
		t.Fatalf("Failures after 2 recorded = %d, want 2", got)
	}

	th.Reset("alice")
	if got := th.Failures("alice"); got != 0 {
		t.Fatalf("Failures after Reset = %d, want 0", got)
	}

	// A different key's count is tracked independently.
	th.RecordFailure("bob")
	if got := th.Failures("alice"); got != 0 {
		t.Fatalf("alice's Failures affected by bob's = %d, want 0", got)
	}

	// Once the window elapses, the failure is forgotten...
	clock = clock.Add(2 * time.Minute)
	if got := th.Failures("bob"); got != 0 {
		t.Fatalf("Failures after window expiry = %d, want 0", got)
	}

	// ...and a new failure starts a fresh window rather than accumulating
	// onto the stale one.
	th.RecordFailure("bob")
	if got := th.Failures("bob"); got != 1 {
		t.Fatalf("Failures after fresh window = %d, want 1", got)
	}
}
