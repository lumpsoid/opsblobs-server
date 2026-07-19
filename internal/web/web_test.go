package web_test

import (
	"context"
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

	cfg := &config.Config{SessionTTL: time.Hour, AllowRegistration: allowReg}
	w, err := web.New(web.Deps{
		Accounts: st, Auth: st, Sessions: st, Tokens: st, Vaults: st,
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

func mustGet(t *testing.T, c *http.Client, u string) *http.Response {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}
