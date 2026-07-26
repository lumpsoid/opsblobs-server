package domain

import "time"

// LoginThrottleBounds are the injected limits that govern brute-force
// protection: how many failed attempts a single key (a username, an IP, or
// any other throttle key the caller chooses) may accumulate inside Window
// before further attempts are denied. Sourced from config at the HTTP seam
// (contract §3).
type LoginThrottleBounds struct {
	MaxAttempts int
	Window      time.Duration
}

// DecideLoginAttempt is pure: given how many failed attempts already landed
// inside the current window for a key, does this attempt proceed? This is the
// single home of the brute-force policy (contract §3); the shell only fetches
// the failure count (LoginAttemptTracker.Failures) and applies this verdict —
// it never counts or judges attempts itself. The same rule guards both
// POST /login (keyed by username and, independently, by IP) and
// POST /register (keyed by IP only), each with its own injected bounds.
func DecideLoginAttempt(failuresInWindow int, b LoginThrottleBounds) error {
	if failuresInWindow >= b.MaxAttempts {
		return ErrTooManyAttempts
	}
	return nil
}
