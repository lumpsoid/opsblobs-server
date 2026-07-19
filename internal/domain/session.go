package domain

import "time"

// Session is a resolved web-UI login session: the authenticated user and the
// instant its cookie stops being valid. Whether the session is still live is a
// business decision (IsExpired) that belongs next to this data, not fused into
// the query that loaded it — "deciding never fetches".
type Session struct {
	User      User
	ExpiresAt time.Time
}

// IsExpired reports whether the session is no longer valid at now. now is passed
// in (not read from the clock) so the rule is deterministic and testable with
// plain values.
func (s Session) IsExpired(now time.Time) bool { return now.After(s.ExpiresAt) }
