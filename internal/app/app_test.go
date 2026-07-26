package app_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lumpsoid/obsidian-sync-server/internal/app"
	"github.com/lumpsoid/obsidian-sync-server/internal/config"
)

// testConfig builds a full server config rooted at a temp dir, with limits set
// low enough that the sync-API paths are exercised without large payloads.
func testConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	return &config.Config{
		Addr:                ":0",
		DataDir:             dir,
		DBPath:              filepath.Join(dir, "vault-sync.db"),
		BlobDir:             filepath.Join(dir, "blobs"),
		MaxBlobSize:         1 << 20,
		MaxRequestBodySize:  1 << 20,
		MaxOpsPerPost:       100,
		DefaultPullLimit:    500,
		MaxPullLimit:        2000,
		SessionTTL:          time.Hour,
		AllowRegistration:   true,
		LoginMaxAttempts:    10,
		LoginWindow:         5 * time.Minute,
		RegisterMaxAttempts: 20,
		RegisterWindow:      time.Hour,
	}
}

var tokenRe = regexp.MustCompile(`vsk_[A-Za-z0-9_-]+`)

// TestFullServerRegisterToSync drives the assembled handler exactly as main()
// wires it: health check, then the cross-package flow of registering through the
// web UI, minting a Bearer token, and using that token against the sync API on
// the same mux.
func TestFullServerRegisterToSync(t *testing.T) {
	handler, closer, err := app.New(testConfig(t), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(func() { _ = closer.Close() })

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	// ── Health check (app-level route, not from either sub-package) ────────────
	resp, err := client.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("healthz: got %d %q", resp.StatusCode, body)
	}

	// ── Register through the web UI (cookie session established) ───────────────
	resp, err = client.PostForm(srv.URL+"/register", url.Values{
		"username": {"alice"}, "password": {"password123"},
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK { // redirected to /dashboard, then 200
		t.Fatalf("register: want 200 after redirect, got %d", resp.StatusCode)
	}

	// ── Mint an API token via the dashboard form; scrape the one-time plaintext ─
	resp, err = client.PostForm(srv.URL+"/tokens", url.Values{"name": {"laptop"}})
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	html, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	token := tokenRe.FindString(string(html))
	if token == "" {
		t.Fatalf("no token rendered in dashboard HTML")
	}

	// ── Use that token against the sync API on the same server ────────────────
	const vault = "vault-e2e"
	append := `{"baseCursor":0,"ops":[{"clientOpId":"a:1","ciphertext":"b3Ax","blobRefs":[]}]}`
	if code := syncReq(t, srv.URL, "POST", "/v1/vaults/"+vault+"/ops", token, append); code != http.StatusOK {
		t.Fatalf("append with web-minted token: want 200, got %d", code)
	}

	// Pull it back to confirm the op is durable and the token authorizes reads.
	resp = doAuthed(t, srv.URL, "GET", "/v1/vaults/"+vault+"/ops?since=0", token, "")
	pull, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(pull), `"ciphertext":"b3Ax"`) {
		t.Fatalf("pull: got %d %s", resp.StatusCode, pull)
	}

	// A request with no token must be rejected — the API auth layer is wired in.
	if code := syncReq(t, srv.URL, "GET", "/v1/vaults/"+vault+"/ops?since=0", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("no-token pull: want 401, got %d", code)
	}
}

func doAuthed(t *testing.T, base, method, path, token, body string) *http.Response {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = bytes.NewReader([]byte(body))
	}
	req, err := http.NewRequest(method, base+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func syncReq(t *testing.T, base, method, path, token, body string) int {
	t.Helper()
	resp := doAuthed(t, base, method, path, token, body)
	resp.Body.Close()
	return resp.StatusCode
}
