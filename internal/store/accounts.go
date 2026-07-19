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

	"golang.org/x/crypto/bcrypt"
)

var (
	ErrUserExists   = errors.New("username already taken")
	ErrNoUser       = errors.New("no such user")
	ErrBadPassword  = errors.New("incorrect password")
	ErrInvalidToken = errors.New("invalid or unknown token")
)

type User struct {
	ID       int64
	Username string
}

// ── Accounts ────────────────────────────────────────────────────────────────

// CreateUser registers a new account with a bcrypt-hashed password.
func (s *Store) CreateUser(ctx context.Context, username, password string) (*User, error) {
	username = strings.TrimSpace(username)
	if username == "" || len(password) < 8 {
		return nil, errors.New("username required and password must be >= 8 chars")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO users(username, password_hash, created_at) VALUES(?,?,?)`,
		username, string(hash), nowMS())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrUserExists
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &User{ID: id, Username: username}, nil
}

// Authenticate verifies a username/password pair.
func (s *Store) Authenticate(ctx context.Context, username, password string) (*User, error) {
	var id int64
	var hash string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, password_hash FROM users WHERE username = ?`,
		strings.TrimSpace(username)).Scan(&id, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoUser
	}
	if err != nil {
		return nil, err
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return nil, ErrBadPassword
	}
	return &User{ID: id, Username: username}, nil
}

// ── Sessions (web UI cookie) ──────────────────────────────────────────────────

// CreateSession issues a random session token; only its hash is stored.
func (s *Store) CreateSession(ctx context.Context, userID int64, ttl time.Duration) (string, error) {
	raw, err := randomToken(32)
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

// UserForSession resolves a session cookie value to its user, or nil if the
// session is unknown or expired.
func (s *Store) UserForSession(ctx context.Context, raw string) (*User, error) {
	var u User
	var expires int64
	err := s.db.QueryRowContext(ctx,
		`SELECT u.id, u.username, sess.expires_at
		   FROM sessions sess JOIN users u ON u.id = sess.user_id
		  WHERE sess.token_hash = ?`, hashToken(raw)).Scan(&u.ID, &u.Username, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if nowMS() > expires {
		_ = s.DeleteSession(ctx, raw)
		return nil, nil
	}
	return &u, nil
}

// DeleteSession logs a cookie out.
func (s *Store) DeleteSession(ctx context.Context, raw string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hashToken(raw))
	return err
}

// ── API tokens ────────────────────────────────────────────────────────────────

type APIToken struct {
	ID         int64
	Name       string
	Prefix     string
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

const tokenDisplayPrefix = "vsk_"

// CreateAPIToken mints a Bearer token for a user and returns the plaintext
// once. Only the SHA-256 of the token is persisted.
func (s *Store) CreateAPIToken(ctx context.Context, userID int64, name string) (plaintext string, err error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "token"
	}
	body, err := randomToken(24)
	if err != nil {
		return "", err
	}
	plaintext = tokenDisplayPrefix + body
	prefix := plaintext[:min(len(plaintext), 12)]
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO api_tokens(user_id, name, token_hash, prefix, created_at) VALUES(?,?,?,?,?)`,
		userID, name, hashToken(plaintext), prefix, nowMS())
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
	// Best-effort last-used stamp; ignore contention.
	s.writeMu.Lock()
	_, _ = s.db.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, nowMS(), tokenID)
	s.writeMu.Unlock()
	return &u, nil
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
