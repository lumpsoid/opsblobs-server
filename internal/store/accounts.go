package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/lumpsoid/obsidian-sync-server/internal/domain"

	"golang.org/x/crypto/bcrypt"
)

// ── Accounts ────────────────────────────────────────────────────────────────

// CreateUser registers a new account with a bcrypt-hashed password. The
// username and password arrive already validated as domain value objects, so
// this method only hashes and persists — it makes no policy decisions.
func (s *Store) CreateUser(ctx context.Context, username Username, password Password) (*User, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password.Value()), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	name := username.String()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO users(username, password_hash, created_at) VALUES(?,?,?)`,
		name, string(hash), nowMS())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrUserExists
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &User{ID: id, Username: name}, nil
}

// dummyBcryptHash is a bcrypt hash of a fixed, unused placeholder password
// (generated once, hardcoded). Its plaintext is irrelevant — it exists only
// so Authenticate always pays bcrypt's cost, even for an unknown username,
// keeping the unknown-username and wrong-password paths time-similar and
// closing the structural timing side channel that would otherwise let an
// attacker enumerate valid usernames.
const dummyBcryptHash = "$2a$10$5wJcZmhstBRU0pmZM/CTo.GjuWbANnlPrzEKxLBWLLnc0mi33Z7yK"

// Authenticate verifies a username/password pair. An unknown username and a
// wrong password both return ErrBadPassword — see dummyBcryptHash for why.
func (s *Store) Authenticate(ctx context.Context, username, password string) (*User, error) {
	var id int64
	var hash string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, password_hash FROM users WHERE username = ?`,
		strings.TrimSpace(username)).Scan(&id, &hash)
	known := true
	if errors.Is(err, sql.ErrNoRows) {
		known = false
		hash = dummyBcryptHash
	} else if err != nil {
		return nil, err
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil || !known {
		return nil, ErrBadPassword
	}
	return &User{ID: id, Username: username}, nil
}

// PromoteToAdmin flags an existing account as an admin (idempotent). Returns
// ErrNoUser if no account has that username. Used by the `server promote`
// bootstrap subcommand — the web UI never grants admin.
func (s *Store) PromoteToAdmin(ctx context.Context, username string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET is_admin = 1 WHERE username = ?`, strings.TrimSpace(username))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoUser
	}
	return nil
}

// ── Sessions (web UI cookie) ──────────────────────────────────────────────────

// CreateSession issues a random session token; only its hash is stored.
func (s *Store) CreateSession(ctx context.Context, userID int64, ttl time.Duration) (string, error) {
	raw, err := randomToken(domain.SessionTokenRandomBytes)
	if err != nil {
		return "", err
	}
	now := time.Now()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO sessions(token_hash, user_id, created_at, expires_at) VALUES(?,?,?,?)`,
		hashToken(raw), userID, now.UnixMilli(), now.Add(ttl).UnixMilli())
	if err != nil {
		return "", err
	}
	return raw, nil
}

// FindSession loads the session for a cookie value, or nil if unknown. It does
// not judge expiry — that decision (Session.IsExpired) and any resulting
// cleanup belong to the caller, so this read never fires a hidden delete.
func (s *Store) FindSession(ctx context.Context, raw string) (*Session, error) {
	var u User
	var expires int64
	err := s.db.QueryRowContext(ctx,
		`SELECT u.id, u.username, u.is_admin, sess.expires_at
		   FROM sessions sess JOIN users u ON u.id = sess.user_id
		  WHERE sess.token_hash = ?`, hashToken(raw)).Scan(&u.ID, &u.Username, &u.IsAdmin, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &Session{User: u, ExpiresAt: time.UnixMilli(expires)}, nil
}

// DeleteSession logs a cookie out.
func (s *Store) DeleteSession(ctx context.Context, raw string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hashToken(raw))
	return err
}

// ── API tokens ────────────────────────────────────────────────────────────────

// CreateAPIToken mints a Bearer token for a user and returns the plaintext
// once. Only the SHA-256 of the token is persisted. The name arrives already
// resolved (domain.NewTokenName), and the credential format follows the named
// domain policy — this method makes no format decisions of its own.
func (s *Store) CreateAPIToken(ctx context.Context, userID int64, name TokenName) (plaintext string, err error) {
	body, err := randomToken(domain.APITokenRandomBytes)
	if err != nil {
		return "", err
	}
	plaintext = domain.APITokenDisplayPrefix + body
	prefix := plaintext[:min(len(plaintext), domain.APITokenPrefixLen)]
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO api_tokens(user_id, name, token_hash, prefix, created_at) VALUES(?,?,?,?,?)`,
		userID, name.String(), hashToken(plaintext), prefix, nowMS())
	if err != nil {
		return "", err
	}
	return plaintext, nil
}

// ListAPITokens returns a user's tokens (metadata only), newest first.
func (s *Store) ListAPITokens(ctx context.Context, userID int64) ([]APIToken, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, prefix, created_at, last_used_at
		   FROM api_tokens WHERE user_id = ? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIToken
	for rows.Next() {
		var t APIToken
		var created int64
		var last sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Name, &t.Prefix, &created, &last); err != nil {
			return nil, err
		}
		t.CreatedAt = time.UnixMilli(created)
		if last.Valid {
			ts := time.UnixMilli(last.Int64)
			t.LastUsedAt = &ts
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteAPIToken revokes a token owned by the given user.
func (s *Store) DeleteAPIToken(ctx context.Context, userID, tokenID int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM api_tokens WHERE id = ? AND user_id = ?`, tokenID, userID)
	return err
}

// AuthenticateToken resolves a Bearer token to its owning user and records
// last-used. Returns ErrInvalidToken if unknown.
func (s *Store) AuthenticateToken(ctx context.Context, plaintext string) (*User, error) {
	var u User
	var tokenID int64
	err := s.db.QueryRowContext(ctx,
		`SELECT t.id, u.id, u.username
		   FROM api_tokens t JOIN users u ON u.id = t.user_id
		  WHERE t.token_hash = ?`, hashToken(plaintext)).Scan(&tokenID, &u.ID, &u.Username)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidToken
	}
	if err != nil {
		return nil, err
	}
	// Best-effort last-used stamp, throttled to at most once per token per
	// tokenLastUsedInterval so a burst of authenticated requests (e.g. a first
	// sync's thousands of blob PUTs) doesn't hammer writeMu. Contention is ignored.
	if now := nowMS(); s.claimLastUsedStamp(tokenID, now) {
		s.writeMu.Lock()
		_, _ = s.db.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, now, tokenID)
		s.writeMu.Unlock()
	}
	return &u, nil
}

// claimLastUsedStamp reports whether tokenID is due for a last_used_at write at
// now, recording the stamp if so. It returns false (skip the write) while a
// previous stamp is still within tokenLastUsedInterval.
func (s *Store) claimLastUsedStamp(tokenID, now int64) bool {
	s.lastUsedMu.Lock()
	defer s.lastUsedMu.Unlock()
	if now-s.lastUsedAt[tokenID] < tokenLastUsedInterval {
		return false
	}
	s.lastUsedAt[tokenID] = now
	return true
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func randomToken(nbytes int) (string, error) {
	b := make([]byte, nbytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
