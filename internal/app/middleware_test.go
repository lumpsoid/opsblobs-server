package app

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestRecoverPanicReturns500WithJSONBody drives a handler wired to panic
// through the exact middleware stack Handler() composes (withRequestID →
// logRequests → recoverPanic), and asserts the client sees a 500 JSON error
// body — not a broken connection — with the panic logged once, tagged with
// the same req_id echoed in the X-Request-Id response header.
func TestRecoverPanicReturns500WithJSONBody(t *testing.T) {
	var logBuf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logBuf, nil))

	panicking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})

	handler := withRequestID(logRequests(log, recoverPanic(log, nil, panicking)))

	req := httptest.NewRequest(http.MethodGet, "/boom", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response body not valid JSON: %v (body: %s)", err, rec.Body.String())
	}
	if body["error"] == "" {
		t.Fatalf("response body missing non-empty \"error\" field: %s", rec.Body.String())
	}

	reqID := rec.Header().Get("X-Request-Id")
	if reqID == "" {
		t.Fatalf("X-Request-Id header not set")
	}

	// Both the panic log line and the access log line must carry this req_id.
	logLines := bytes.Split(bytes.TrimSpace(logBuf.Bytes()), []byte("\n"))
	if len(logLines) != 2 {
		t.Fatalf("want 2 log lines (panic + access), got %d: %s", len(logLines), logBuf.String())
	}
	for _, line := range logLines {
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatalf("log line not valid JSON: %v (%s)", err, line)
		}
		if entry["req_id"] != reqID {
			t.Fatalf("log line req_id = %v, want %q: %s", entry["req_id"], reqID, line)
		}
	}
	if !bytes.Contains(logBuf.Bytes(), []byte(`"panic":"boom"`)) {
		t.Fatalf("log output missing panic value: %s", logBuf.String())
	}
	if !bytes.Contains(logBuf.Bytes(), []byte(`"msg":"panic"`)) {
		t.Fatalf("log output missing panic log line: %s", logBuf.String())
	}
}

// TestRecoverPanicSkipsWriteIfHeaderAlreadySent covers the case a response was
// already partially written (e.g. mid-stream) before the panic: the recover
// handler must not attempt WriteHeader again.
func TestRecoverPanicSkipsWriteIfHeaderAlreadySent(t *testing.T) {
	panicking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		panic("boom after headers")
	})

	handler := logRequests(nil, recoverPanic(nil, nil, panicking))

	req := httptest.NewRequest(http.MethodGet, "/boom", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (already written before panic)", rec.Code, http.StatusOK)
	}
}

// TestNonPanickingRequestUnaffected is a control: normal requests still get a
// req_id header and no panic log line.
func TestNonPanickingRequestUnaffected(t *testing.T) {
	var logBuf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logBuf, nil))

	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("fine"))
	})

	handler := withRequestID(logRequests(log, recoverPanic(log, nil, ok)))

	req := httptest.NewRequest(http.MethodGet, "/fine", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != "fine" {
		t.Fatalf("got %d %q, want 200 %q", rec.Code, rec.Body.String(), "fine")
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("X-Request-Id header not set on normal request")
	}
	if bytes.Contains(logBuf.Bytes(), []byte(`"msg":"panic"`)) {
		t.Fatalf("panic log line present on a non-panicking request: %s", logBuf.String())
	}
}
