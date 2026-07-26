package app

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
)

// metricsTestConfig builds a minimal server config rooted at a temp dir,
// enough to open a store for TestMetricsEndpointServesPrometheusFormat.
func metricsTestConfig(t *testing.T) *config.Config {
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

// TestMetricsSyntheticPanicIncrementsCounter drives a panicking handler
// through recoverPanic wired to a real *metrics (the P1 test-route pattern
// from middleware_test.go), and asserts panics_total goes from 0 to 1 and
// shows up in the rendered exposition text.
func TestMetricsSyntheticPanicIncrementsCounter(t *testing.T) {
	m := newMetrics()
	panicking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})
	handler := recoverPanic(nil, m, panicking)

	req := httptest.NewRequest(http.MethodGet, "/boom", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	if got := m.panics.Load(); got != 1 {
		t.Fatalf("panics_total = %d, want 1", got)
	}

	var sb strings.Builder
	m.WriteText(&sb)
	if !strings.Contains(sb.String(), "panics_total 1\n") {
		t.Fatalf("exposition text missing panics_total 1: %s", sb.String())
	}
}

// TestRecordMetricsUsesPatternNotLiteralPath drives a request through a real
// mux (so http.ServeMux populates r.Pattern) wrapped in recordMetrics, and
// asserts the emitted label is the route pattern — not the literal path, so
// distinct vaultId values collapse to a single bounded series.
func TestRecordMetricsUsesPatternNotLiteralPath(t *testing.T) {
	m := newMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/vaults/{vaultId}/preflight", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	handler := recordMetrics(m, mux)

	for _, vaultID := range []string{"alice-vault", "bob-vault"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/vaults/"+vaultID+"/preflight", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
	}

	var sb strings.Builder
	m.WriteText(&sb)
	out := sb.String()

	want := `http_requests_total{method="GET",path_group="/v1/vaults/{vaultId}/preflight",status="200"} 2`
	if !strings.Contains(out, want) {
		t.Fatalf("exposition text missing %q: %s", want, out)
	}
	if strings.Contains(out, "alice-vault") || strings.Contains(out, "bob-vault") {
		t.Fatalf("exposition text leaked a raw vaultId (unbounded cardinality): %s", out)
	}
}

// TestRecordMetricsUnmatchedRoute covers a request that matches no
// registered pattern (a plain 404): it must collapse to "unmatched" rather
// than echoing the raw, attacker-controlled request path as a label.
func TestRecordMetricsUnmatchedRoute(t *testing.T) {
	m := newMetrics()
	mux := http.NewServeMux()
	handler := recordMetrics(m, mux)

	req := httptest.NewRequest(http.MethodGet, "/no/such/route/12345", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	var sb strings.Builder
	m.WriteText(&sb)
	out := sb.String()

	want := `http_requests_total{method="GET",path_group="unmatched",status="404"} 1`
	if !strings.Contains(out, want) {
		t.Fatalf("exposition text missing %q: %s", want, out)
	}
	if strings.Contains(out, "12345") {
		t.Fatalf("exposition text leaked the raw unmatched path: %s", out)
	}
}

// TestRecordMetricsTracksBytesAndDuration checks the byte counters and
// duration histogram are populated from a real request/response round trip.
func TestRecordMetricsTracksBytesAndDuration(t *testing.T) {
	m := newMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/vaults/{vaultId}/blobs/{hash}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("created"))
	})
	handler := recordMetrics(m, mux)

	body := strings.NewReader("ciphertext-blob-body")
	req := httptest.NewRequest(http.MethodPut, "/v1/vaults/v1/blobs/deadbeef", body)
	req.ContentLength = int64(body.Len())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	var sb strings.Builder
	m.WriteText(&sb)
	out := sb.String()

	if !strings.Contains(out, `http_request_bytes_total{method="PUT",path_group="/v1/vaults/{vaultId}/blobs/{hash}"} 20`) {
		t.Fatalf("exposition text missing expected request bytes: %s", out)
	}
	if !strings.Contains(out, `http_response_bytes_total{method="PUT",path_group="/v1/vaults/{vaultId}/blobs/{hash}"} 7`) {
		t.Fatalf("exposition text missing expected response bytes: %s", out)
	}
	if !strings.Contains(out, `http_request_duration_seconds_count{method="PUT",path_group="/v1/vaults/{vaultId}/blobs/{hash}"} 1`) {
		t.Fatalf("exposition text missing duration count: %s", out)
	}
}

// TestMetricsEndpointServesPrometheusFormat wires the full Handler() stack
// and scrapes GET /metrics, checking the response looks like valid
// Prometheus text-exposition format (HELP/TYPE lines, correct content type,
// no auth required per P6's decision).
func TestMetricsEndpointServesPrometheusFormat(t *testing.T) {
	handler, closer, err := New(metricsTestConfig(t), nil, "test-version")
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	t.Cleanup(func() { _ = closer.Close() })

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("Content-Type = %q, want text/plain prefix", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"# TYPE http_requests_total counter",
		"# TYPE http_request_duration_seconds histogram",
		"# TYPE panics_total counter",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics body missing %q: %s", want, body)
		}
	}
}
