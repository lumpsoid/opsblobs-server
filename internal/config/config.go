// Package config loads server configuration from the environment with sane
// defaults for a self-hosted, single-node deployment.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

type Config struct {
	// Addr is the listen address (host:port). Default ":8080".
	Addr string
	// DataDir holds the SQLite database and the blob store.
	DataDir string
	// DBPath is the SQLite file (defaults to DataDir/vault-sync.db).
	DBPath string
	// BlobDir is the content-addressed blob root (defaults to DataDir/blobs).
	BlobDir string

	// MaxBlobSize caps a single blob upload in bytes (spec §9.6).
	MaxBlobSize int64
	// MaxRequestBodySize caps a decoded JSON request body in bytes. Ops carry
	// only base64 ciphertext, so this is generous for a metadata request.
	MaxRequestBodySize int64
	// MaxOpsPerPost caps how many ops one POST /ops may append (spec §9.6).
	MaxOpsPerPost int
	// MaxBlobsPerBatch caps how many blobs one POST /blobs:batch may carry, and
	// MaxBlobBatchSize caps that request's total (base64-encoded JSON) body in
	// bytes. The batch endpoint collapses a first sync's thousands of one-blob
	// round-trips into a handful of requests (spec §5.5); large blobs still go
	// individually via PUT and each blob remains bounded by MaxBlobSize.
	MaxBlobsPerBatch int
	MaxBlobBatchSize int64
	// DefaultPullLimit / MaxPullLimit bound GET /ops?limit= (spec §4.1).
	DefaultPullLimit int
	MaxPullLimit     int

	// SessionTTL is how long a web-UI login cookie stays valid.
	SessionTTL time.Duration
	// CookieSecure marks session cookies Secure (set true behind HTTPS/TLS).
	CookieSecure bool

	// AllowRegistration gates the public /register page. When false, no new
	// accounts can be created through the web UI.
	AllowRegistration bool

	// LoginMaxAttempts / LoginWindow bound brute-force guessing against
	// POST /login: a source (keyed independently by username and by client
	// IP) gets no more than LoginMaxAttempts failures inside LoginWindow
	// before further attempts are denied (spec P2).
	LoginMaxAttempts int
	LoginWindow      time.Duration
	// RegisterMaxAttempts / RegisterWindow bound automated account-creation
	// spam against POST /register, keyed by client IP only (no account
	// exists yet to key on).
	RegisterMaxAttempts int
	RegisterWindow      time.Duration
	// TrustProxyHeaders, when true, resolves the client IP used by the
	// login/register throttles from the first entry of X-Forwarded-For
	// instead of the raw socket address (r.RemoteAddr). Only enable this
	// when the server sits behind an operator-controlled reverse proxy that
	// sets this header itself — an internet client can otherwise spoof it to
	// frame another IP or dodge the per-IP limit entirely.
	TrustProxyHeaders bool
}

// Load reads configuration from environment variables, applying defaults.
func Load() (*Config, error) {
	c := &Config{
		Addr:               env("SYNC_ADDR", ":8080"),
		DataDir:            env("SYNC_DATA_DIR", "./data"),
		MaxBlobSize:        envInt64("SYNC_MAX_BLOB_SIZE", 100*1024*1024),
		MaxRequestBodySize: envInt64("SYNC_MAX_REQUEST_BODY_SIZE", 8*1024*1024),
		MaxOpsPerPost:      int(envInt64("SYNC_MAX_OPS_PER_POST", 1000)),
		MaxBlobsPerBatch:   int(envInt64("SYNC_MAX_BLOBS_PER_BATCH", 256)),
		MaxBlobBatchSize:   envInt64("SYNC_MAX_BLOB_BATCH_SIZE", 32*1024*1024),
		DefaultPullLimit:   int(envInt64("SYNC_DEFAULT_PULL_LIMIT", 500)),
		MaxPullLimit:       int(envInt64("SYNC_MAX_PULL_LIMIT", 2000)),
		SessionTTL:         time.Duration(envInt64("SYNC_SESSION_TTL_HOURS", 720)) * time.Hour,
		CookieSecure:       envBool("SYNC_COOKIE_SECURE", false),
		AllowRegistration:  envBool("SYNC_ALLOW_REGISTRATION", true),

		LoginMaxAttempts:    int(envInt64("SYNC_LOGIN_MAX_ATTEMPTS", 10)),
		LoginWindow:         time.Duration(envInt64("SYNC_LOGIN_WINDOW_MINUTES", 5)) * time.Minute,
		RegisterMaxAttempts: int(envInt64("SYNC_REGISTER_MAX_ATTEMPTS", 20)),
		RegisterWindow:      time.Duration(envInt64("SYNC_REGISTER_WINDOW_MINUTES", 60)) * time.Minute,
		TrustProxyHeaders:   envBool("SYNC_TRUST_PROXY_HEADERS", false),
	}
	c.DBPath = env("SYNC_DB_PATH", filepath.Join(c.DataDir, "vault-sync.db"))
	c.BlobDir = env("SYNC_BLOB_DIR", filepath.Join(c.DataDir, "blobs"))

	if c.MaxBlobSize <= 0 {
		return nil, fmt.Errorf("SYNC_MAX_BLOB_SIZE must be positive")
	}
	if c.MaxRequestBodySize <= 0 {
		return nil, fmt.Errorf("SYNC_MAX_REQUEST_BODY_SIZE must be positive")
	}
	if c.MaxOpsPerPost <= 0 {
		return nil, fmt.Errorf("SYNC_MAX_OPS_PER_POST must be positive")
	}
	if c.MaxBlobsPerBatch <= 0 {
		return nil, fmt.Errorf("SYNC_MAX_BLOBS_PER_BATCH must be positive")
	}
	if c.MaxBlobBatchSize <= 0 {
		return nil, fmt.Errorf("SYNC_MAX_BLOB_BATCH_SIZE must be positive")
	}
	if c.DefaultPullLimit <= 0 || c.MaxPullLimit < c.DefaultPullLimit {
		return nil, fmt.Errorf("invalid pull-limit configuration")
	}
	if c.LoginMaxAttempts <= 0 {
		return nil, fmt.Errorf("SYNC_LOGIN_MAX_ATTEMPTS must be positive")
	}
	if c.LoginWindow <= 0 {
		return nil, fmt.Errorf("SYNC_LOGIN_WINDOW_MINUTES must be positive")
	}
	if c.RegisterMaxAttempts <= 0 {
		return nil, fmt.Errorf("SYNC_REGISTER_MAX_ATTEMPTS must be positive")
	}
	if c.RegisterWindow <= 0 {
		return nil, fmt.Errorf("SYNC_REGISTER_WINDOW_MINUTES must be positive")
	}
	return c, nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envInt64(key string, def int64) int64 {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}
