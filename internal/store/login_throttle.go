package store

import (
	"sync"
	"time"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
)

// LoginThrottle is an in-memory, process-local, fixed-window failed-attempt
// counter keyed by an arbitrary string (e.g. a username, or "ip:"+addr). It
// implements domain.LoginAttemptTracker. Expired windows are swept lazily on
// access — on Failures/RecordFailure — rather than by a background goroutine,
// keeping this dependency-free and simple for a single-node deployment. The
// login and registration throttles each get their own instance (different
// windows), so a single instance is only ever asked about one window length.
type LoginThrottle struct {
	window time.Duration
	now    func() time.Time // overridden in tests; defaults to time.Now

	mu      sync.Mutex
	entries map[string]loginWindow
}

type loginWindow struct {
	count int
	ends  time.Time
}

// NewLoginThrottle returns a throttle that forgets a key's failures once its
// window (started at that key's first recorded failure) elapses.
func NewLoginThrottle(window time.Duration) *LoginThrottle {
	return &LoginThrottle{window: window, now: time.Now, entries: make(map[string]loginWindow)}
}

var _ domain.LoginAttemptTracker = (*LoginThrottle)(nil)

// Failures reports how many failed attempts are currently counted for key,
// expiring a stale window first.
func (t *LoginThrottle) Failures(key string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireLocked(key)
	return t.entries[key].count
}

// RecordFailure records one failed attempt for key, starting a fresh window if
// none is currently active for it.
func (t *LoginThrottle) RecordFailure(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireLocked(key)
	w := t.entries[key]
	if w.count == 0 {
		w.ends = t.now().Add(t.window)
	}
	w.count++
	t.entries[key] = w
}

// Reset clears key's failure count, called on a successful attempt.
func (t *LoginThrottle) Reset(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, key)
}

// expireLocked drops key's entry once its window has elapsed. Callers hold mu.
func (t *LoginThrottle) expireLocked(key string) {
	if w, ok := t.entries[key]; ok && !t.now().Before(w.ends) {
		delete(t.entries, key)
	}
}
