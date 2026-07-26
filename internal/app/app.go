// Package app assembles the full Vault Sync HTTP handler — the sync API, the
// account web UI, /healthz, and /version — behind the request log middleware.
// It is the single source of truth for how the server is wired, shared by
// cmd/server and by integration tests so the two can never drift.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
	"github.com/lumpsoid/obsidian-sync-server/internal/httpapi"
	"github.com/lumpsoid/obsidian-sync-server/internal/reqid"
	"github.com/lumpsoid/obsidian-sync-server/internal/store"
	"github.com/lumpsoid/obsidian-sync-server/internal/usecase"
	"github.com/lumpsoid/obsidian-sync-server/internal/web"
)

// New opens the store and returns the fully-wired server handler exactly as the
// running server uses it. The returned io.Closer owns the store; the caller must
// Close it when the handler is no longer needed. On error the store is already
// closed and the returned handler/closer are nil.
func New(cfg *config.Config, log *slog.Logger, version string) (http.Handler, io.Closer, error) {
	st, err := store.Open(cfg.DBPath, cfg.BlobDir)
	if err != nil {
		return nil, nil, fmt.Errorf("open store: %w", err)
	}
	handler, err := Handler(st, cfg, log, version)
	if err != nil {
		_ = st.Close()
		return nil, nil, err
	}
	return handler, st, nil
}

// Handler wires the API and web UI onto a fresh mux over an already-open store.
// It is separated from New so tests that want to inspect or reuse the store can
// open it themselves and still get the identical routing.
func Handler(st *store.Store, cfg *config.Config, log *slog.Logger, version string) (http.Handler, error) {
	webUI, err := web.New(web.Deps{
		Accounts: st, Auth: st, Sessions: st, Tokens: st, Vaults: st,
		AdminVaults: st, AdminDelete: st,
		LoginAttempts:    store.NewLoginThrottle(cfg.LoginWindow),
		RegisterAttempts: store.NewLoginThrottle(cfg.RegisterWindow),
	}, cfg, log)
	if err != nil {
		return nil, fmt.Errorf("init web ui: %w", err)
	}
	api := &httpapi.API{
		Auth:   st,
		Vaults: usecase.VaultAccess{Owners: st, Claimer: st},
		Owners: st,
		OpsR:   st, OpsW: st, Blobs: st,
		Cfg: cfg, Log: log,
	}

	webMux := http.NewServeMux()
	webUI.Register(webMux)

	mux := http.NewServeMux()
	api.Register(mux)
	mux.Handle("/", securityHeaders(cfg, webMux))
	var health domain.HealthChecker = st
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := health.Ping(ctx); err != nil {
			if log != nil {
				log.Error("healthz db ping failed", "err", err)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("db unavailable"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	m := newMetrics()
	// Unauthenticated by design: this endpoint is meant to be scraped from a
	// private network/reverse-proxy admin vhost, never exposed on the public
	// vhost alongside /v1/ and the web UI (see PRODUCTION_READINESS_SPEC.md P6).
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		m.WriteText(w)
	})
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"version": version})
	})
	return withRequestID(logRequests(log, recordMetrics(m, recoverPanic(log, m, mux)))), nil
}

// securityHeaders sets browser-facing security headers on every web UI
// response. It is registered only on the webUI sub-mux (mounted at "/"),
// never on the /v1/ sync API or /healthz, since a CSP is meaningless on
// JSON/binary responses and no client there interprets it anyway. The CSP
// blocks scripts outright (`default-src 'none'`, no `script-src` override) —
// the templates carry no <script> tags today, so this makes that a
// guarantee rather than an accident; `style-src 'unsafe-inline'` is required
// by the templates' inline <style> block and style= attributes.
// Strict-Transport-Security is only sent when Cfg.CookieSecure is true
// (i.e. the server is actually behind TLS) so the header never claims a
// guarantee plain HTTP can't back up.
func securityHeaders(cfg *config.Config, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy",
			"default-src 'none'; style-src 'unsafe-inline'; img-src 'self'; "+
				"form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		if cfg.CookieSecure {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

// logRequests is a tiny access log; it deliberately records only method, path,
// status and duration — never bodies (they are ciphertext) or tokens.
func logRequests(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		if log != nil {
			log.Info("req",
				"req_id", reqid.FromContext(r.Context()),
				"method", r.Method, "path", r.URL.Path,
				"status", sw.status, "dur_ms", time.Since(start).Milliseconds())
		}
	})
}

// withRequestID generates a short opaque ID per request, stores it on the
// request context (read downstream via reqid.FromContext, including across
// the internal/httpapi package boundary), and echoes it as X-Request-Id so a
// client can quote it in a bug report.
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := reqid.New()
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(reqid.WithContext(r.Context(), id)))
	})
}

// recoverPanic converts a panicking handler into a logged 500 instead of a
// silently-closed connection. It sits inside logRequests (so the access log
// still records the eventual 500) but outside every business handler. m may
// be nil (tests exercise this middleware without a metrics collector).
func recoverPanic(log *slog.Logger, m *metrics, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			m.incPanics()
			if log != nil {
				log.Error("panic", "req_id", reqid.FromContext(r.Context()),
					"path", r.URL.Path, "panic", rec, "stack", string(debug.Stack()))
			}
			// A response already partially written (e.g. mid-stream GET
			// /blobs/{hash}) can't be un-written — only send the 500 if
			// nothing was sent yet.
			if sw, ok := w.(*statusWriter); ok && sw.wroteHeader {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"internal error"}`))
		}()
		next.ServeHTTP(w, r)
	})
}

// recordMetrics wraps next with request counting: it reads r.Pattern (set by
// http.ServeMux during dispatch inside next, including a panic-recovered
// request — recoverPanic returns normally after writing the 500, so this
// still runs) to label every metric with the low-cardinality route pattern
// rather than the literal request path. m may be nil (tests exercise the
// stack without a metrics collector).
func recordMetrics(m *metrics, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		m.recordRequest(r.Method, r.Pattern, strconv.Itoa(sw.status),
			time.Since(start).Seconds(), r.ContentLength, sw.bytes)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}
