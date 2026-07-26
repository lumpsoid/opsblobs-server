package web_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
	"github.com/lumpsoid/obsidian-sync-server/internal/store"
	"github.com/lumpsoid/obsidian-sync-server/internal/web"
)

func newWebServer(t *testing.T, allowReg bool) (*httptest.Server, *store.Store, *http.Client) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"), filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		SessionTTL: time.Hour, AllowRegistration: allowReg,
		LoginMaxAttempts: 10, LoginWindow: 5 * time.Minute,
		RegisterMaxAttempts: 20, RegisterWindow: time.Hour,
	}
	w, err := web.New(web.Deps{
		Accounts: st, Auth: st, Sessions: st, Tokens: st, Vaults: st,
		AdminVaults: st, AdminDelete: st,
		LoginAttempts:    store.NewLoginThrottle(cfg.LoginWindow),
		RegisterAttempts: store.NewLoginThrottle(cfg.RegisterWindow),
	}, cfg, nil)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	mux := http.NewServeMux()
	w.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	jar, _ := cookiejar.New(nil)
	// Don't auto-follow redirects, so we can assert on 303s.
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return srv, st, client
}

func postForm(t *testing.T, c *http.Client, url string, form url.Values) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

var tokenRe = regexp.MustCompile(`vsk_[A-Za-z0-9_-]+`)

func TestRegisterCreateTokenFlow(t *testing.T) {
	srv, st, c := newWebServer(t, true)

	// Register → redirect to dashboard, session cookie set.
	resp := postForm(t, c, srv.URL+"/register", url.Values{"username": {"alice"}, "password": {"supersecret"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/dashboard" {
		t.Fatalf("register: got %d loc=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp.Body.Close()

	// Dashboard loads.
	resp, _ = c.Get(srv.URL + "/dashboard")
	if dash := body(t, resp); !strings.Contains(dash, "API tokens") {
		t.Fatalf("dashboard missing content")
	}

	// Create token → plaintext shown once.
	html := body(t, postForm(t, c, srv.URL+"/tokens", url.Values{"name": {"laptop"}}))
	if !strings.Contains(html, "won't be shown again") {
		t.Fatalf("token page missing one-time notice")
	}
	token := tokenRe.FindString(html)
	if token == "" {
		t.Fatalf("no token rendered")
	}
	// The rendered token really authenticates against the API layer.
	if _, err := st.AuthenticateToken(context.Background(), token); err != nil {
		t.Fatalf("rendered token does not authenticate: %v", err)
	}

	// Later dashboard loads must NOT show the plaintext again.
	if again := body(t, mustGet(t, c, srv.URL+"/dashboard")); strings.Contains(again, token) {
		t.Fatalf("plaintext token leaked on reload")
	}
}

func TestLoginWrongPassword(t *testing.T) {
	srv, _, c := newWebServer(t, true)
	postForm(t, c, srv.URL+"/register", url.Values{"username": {"alice"}, "password": {"supersecret"}}).Body.Close()

	// Fresh client (no cookie) tries a bad password.
	jar, _ := cookiejar.New(nil)
	c2 := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	html := body(t, postForm(t, c2, srv.URL+"/login", url.Values{"username": {"alice"}, "password": {"wrong"}}))
	if !strings.Contains(html, "Invalid username or password") {
		t.Fatalf("expected invalid-login message")
	}
}

// freshClient returns an http.Client with its own cookie jar (no session)
// that doesn't auto-follow redirects, so 303s can be asserted on directly.
func freshClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func TestLoginBruteForceThrottle(t *testing.T) {
	srv, _, c := newWebServer(t, true)
	postForm(t, c, srv.URL+"/register", url.Values{"username": {"alice"}, "password": {"supersecret"}}).Body.Close()

	c2 := freshClient()
	for i := 0; i < 10; i++ {
		resp := postForm(t, c2, srv.URL+"/login", url.Values{"username": {"alice"}, "password": {"wrong"}})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("attempt %d: got %d, want 200", i+1, resp.StatusCode)
		}
		resp.Body.Close()
	}

	// The 11th rapid failed attempt is throttled before Authenticate ever runs.
	resp := postForm(t, c2, srv.URL+"/login", url.Values{"username": {"alice"}, "password": {"wrong"}})
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("11th attempt: got %d, want 429", resp.StatusCode)
	}
	if html := body(t, resp); !strings.Contains(html, "Invalid username or password") {
		t.Fatalf("429 response should reuse the generic flash text, got:\n%s", html)
	}

	// Even the correct password is denied while throttled — the lockout
	// blocks the key, not just repeated bad guesses.
	resp2 := postForm(t, c2, srv.URL+"/login", url.Values{"username": {"alice"}, "password": {"supersecret"}})
	if resp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("correct password while throttled: got %d, want 429", resp2.StatusCode)
	}
	resp2.Body.Close()
}

func TestLoginSuccessResetsThrottle(t *testing.T) {
	srv, _, c := newWebServer(t, true)
	postForm(t, c, srv.URL+"/register", url.Values{"username": {"alice"}, "password": {"supersecret"}}).Body.Close()

	c2 := freshClient()
	for i := 0; i < 5; i++ {
		postForm(t, c2, srv.URL+"/login", url.Values{"username": {"alice"}, "password": {"wrong"}}).Body.Close()
	}

	// A successful login resets the counter for both throttle keys.
	resp := postForm(t, c2, srv.URL+"/login", url.Values{"username": {"alice"}, "password": {"supersecret"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login after 5 failures: got %d, want 303", resp.StatusCode)
	}
	resp.Body.Close()

	// A fresh run of bad guesses starts from zero, not from 5 — it takes a
	// full 10 more before the 11th is throttled again.
	c3 := freshClient()
	for i := 0; i < 10; i++ {
		r := postForm(t, c3, srv.URL+"/login", url.Values{"username": {"alice"}, "password": {"wrong"}})
		if r.StatusCode != http.StatusOK {
			t.Fatalf("post-reset attempt %d: got %d, want 200 (not yet throttled)", i+1, r.StatusCode)
		}
		r.Body.Close()
	}
}

func TestLoginDenialDoesNotLeakReason(t *testing.T) {
	srv, _, c := newWebServer(t, true)
	postForm(t, c, srv.URL+"/register", url.Values{"username": {"alice"}, "password": {"supersecret"}}).Body.Close()

	const wantFlash = "Invalid username or password."

	badPassword := body(t, postForm(t, freshClient(), srv.URL+"/login", url.Values{"username": {"alice"}, "password": {"wrong"}}))
	if !strings.Contains(badPassword, wantFlash) {
		t.Fatalf("bad-password flash = %q, want to contain %q", badPassword, wantFlash)
	}

	unknownUser := body(t, postForm(t, freshClient(), srv.URL+"/login", url.Values{"username": {"nobody"}, "password": {"whatever"}}))
	if !strings.Contains(unknownUser, wantFlash) {
		t.Fatalf("unknown-username flash = %q, want to contain %q", unknownUser, wantFlash)
	}

	throttledClient := freshClient()
	for i := 0; i < 10; i++ {
		postForm(t, throttledClient, srv.URL+"/login", url.Values{"username": {"carol"}, "password": {"wrong"}}).Body.Close()
	}
	rateLimited := body(t, postForm(t, throttledClient, srv.URL+"/login", url.Values{"username": {"carol"}, "password": {"wrong"}}))
	if !strings.Contains(rateLimited, wantFlash) {
		t.Fatalf("rate-limited flash = %q, want to contain %q", rateLimited, wantFlash)
	}
}

func TestRegisterIPThrottle(t *testing.T) {
	srv, _, _ := newWebServer(t, true)

	c := freshClient()
	for i := 0; i < 20; i++ {
		// Deliberately invalid (empty username) so no accounts pile up; each
		// still counts as a failed attempt against the IP throttle.
		resp := postForm(t, c, srv.URL+"/register", url.Values{"username": {""}, "password": {"supersecret"}})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("attempt %d: got %d, want 200", i+1, resp.StatusCode)
		}
		resp.Body.Close()
	}

	resp := postForm(t, c, srv.URL+"/register", url.Values{"username": {"dave"}, "password": {"supersecret"}})
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("21st registration attempt: got %d, want 429", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestRegistrationDisabled(t *testing.T) {
	srv, _, c := newWebServer(t, false)
	resp := postForm(t, c, srv.URL+"/register", url.Values{"username": {"eve"}, "password": {"supersecret"}})
	// Redirected to login, no account created.
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("disabled register: got %d", resp.StatusCode)
	}
	resp.Body.Close()
	// The would-be user cannot log in (never created).
	html := body(t, postForm(t, c, srv.URL+"/login", url.Values{"username": {"eve"}, "password": {"supersecret"}}))
	if !strings.Contains(html, "Invalid username or password") {
		t.Fatalf("eve should not exist")
	}
}

func TestAdminPanelGating(t *testing.T) {
	srv, st, c := newWebServer(t, true)
	ctx := context.Background()

	// Register alice, who owns a vault with one op (gives it last-activity).
	postForm(t, c, srv.URL+"/register", url.Values{"username": {"alice"}, "password": {"supersecret"}}).Body.Close()
	if err := st.ClaimVault(ctx, "vault-abc", 1); err != nil {
		t.Fatalf("claim vault: %v", err)
	}
	if _, _, err := st.AppendOps(ctx, "vault-abc", []store.AppendInput{
		{ClientOpID: "op1", Ciphertext: "ZW5j", BlobRefs: []string{}},
	}); err != nil {
		t.Fatalf("append op: %v", err)
	}

	// Before promotion, /admin is hidden (404) even though alice is logged in.
	resp := mustGet(t, c, srv.URL+"/admin")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("non-admin /admin: got %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()

	// Promote alice; the next request re-reads the session and sees is_admin.
	if err := st.PromoteToAdmin(ctx, "alice"); err != nil {
		t.Fatalf("promote: %v", err)
	}
	html := body(t, mustGet(t, c, srv.URL+"/admin"))
	if !strings.Contains(html, "Managed vaults") {
		t.Fatalf("admin panel missing heading:\n%s", html)
	}
	if !strings.Contains(html, "vault-abc") {
		t.Fatalf("admin panel missing the vault row:\n%s", html)
	}
	if !strings.Contains(html, "alice") {
		t.Fatalf("admin panel missing owner name")
	}
	// The admin nav link now appears in the layout for an admin.
	if !strings.Contains(html, `href="/admin"`) {
		t.Fatalf("admin nav link missing for admin user")
	}
}

func TestAdminDeleteVault(t *testing.T) {
	srv, st, c := newWebServer(t, true)
	ctx := context.Background()

	// Register alice and give her a vault with one op and one blob.
	postForm(t, c, srv.URL+"/register", url.Values{"username": {"alice"}, "password": {"supersecret"}}).Body.Close()
	if err := st.ClaimVault(ctx, "vault-abc", 1); err != nil {
		t.Fatalf("claim vault: %v", err)
	}
	hash, err := domain.ParseBlobHash("deadbeef")
	if err != nil {
		t.Fatalf("parse hash: %v", err)
	}
	if _, err := st.WriteBlob(ctx, "vault-abc", hash, []byte("ciphertext")); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	if _, _, err := st.AppendOps(ctx, "vault-abc", []store.AppendInput{
		{ClientOpID: "op1", Ciphertext: "ZW5j", BlobRefs: []string{"deadbeef"}},
	}); err != nil {
		t.Fatalf("append op: %v", err)
	}

	// A non-admin delete is refused with the same 404 that hides the panel, and
	// the vault survives.
	resp := postForm(t, c, srv.URL+"/admin/vaults/delete", url.Values{"vault_id": {"vault-abc"}})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("non-admin delete: got %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
	if vs, _ := st.ListAllVaults(ctx); len(vs) != 1 {
		t.Fatalf("vault deleted by non-admin: %d vaults remain", len(vs))
	}

	// Promote alice, then delete the vault for real.
	if err := st.PromoteToAdmin(ctx, "alice"); err != nil {
		t.Fatalf("promote: %v", err)
	}
	resp = postForm(t, c, srv.URL+"/admin/vaults/delete", url.Values{"vault_id": {"vault-abc"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin" {
		t.Fatalf("admin delete: got %d loc=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp.Body.Close()

	// The vault row (and, by cascade, its ops/blob metadata) is gone...
	if vs, _ := st.ListAllVaults(ctx); len(vs) != 0 {
		t.Fatalf("vault not deleted: %d vaults remain", len(vs))
	}
	// ...and so are the on-disk blob bytes.
	if _, err := st.ReadBlob(ctx, "vault-abc", hash); !errors.Is(err, store.ErrBlobNotFound) {
		t.Fatalf("blob bytes not removed: err=%v", err)
	}
}

func TestPromoteUnknownUser(t *testing.T) {
	_, st, _ := newWebServer(t, true)
	if err := st.PromoteToAdmin(context.Background(), "nobody"); !errors.Is(err, store.ErrNoUser) {
		t.Fatalf("promote unknown: got %v, want ErrNoUser", err)
	}
}

func mustGet(t *testing.T, c *http.Client, u string) *http.Response {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}
