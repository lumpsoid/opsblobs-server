package httpapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
	"github.com/lumpsoid/obsidian-sync-server/internal/httpapi"
	"github.com/lumpsoid/obsidian-sync-server/internal/store"
	"github.com/lumpsoid/obsidian-sync-server/internal/usecase"
)

// mkUser registers an account through the store, constructing the domain value
// objects the CreateUser port now requires.
func mkUser(t *testing.T, st *store.Store, name, password string) *store.User {
	t.Helper()
	un, err := domain.NewUsername(name)
	if err != nil {
		t.Fatalf("username %q: %v", name, err)
	}
	pw, err := domain.NewPassword(password)
	if err != nil {
		t.Fatalf("password: %v", err)
	}
	u, err := st.CreateUser(context.Background(), un, pw)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	return u
}

// harness spins up a real store (temp dir) behind the HTTP API, with one
// registered user + token.
type harness struct {
	t      *testing.T
	srv    *httptest.Server
	token  string
	store  *store.Store
	userID int64
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"), filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		MaxBlobSize: 1024, MaxRequestBodySize: 1 << 20, MaxOpsPerPost: 3,
		MaxBlobsPerBatch: 3, MaxBlobBatchSize: 1 << 20,
		DefaultPullLimit: 2, MaxPullLimit: 10,
	}
	u := mkUser(t, st, "alice", "password123")
	token, err := st.CreateAPIToken(context.Background(), u.ID, domain.NewTokenName("test"))
	if err != nil {
		t.Fatalf("create token: %v", err)
	}

	api := &httpapi.API{
		Auth:   st,
		Vaults: usecase.VaultAccess{Owners: st, Claimer: st},
		Owners: st,
		OpsR:   st, OpsW: st, Blobs: st, Cfg: cfg,
	}
	mux := http.NewServeMux()
	api.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &harness{t: t, srv: srv, token: token, store: st, userID: u.ID}
}

func (h *harness) do(method, path string, body []byte, token string) *http.Response {
	h.t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, h.srv.URL+path, r)
	if err != nil {
		h.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

func (h *harness) jsonReq(method, path string, payload any) *http.Response {
	b, _ := json.Marshal(payload)
	return h.do(method, path, b, h.token)
}

func decode[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	defer resp.Body.Close()
	var v T
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return v
}

const vault = "vault-1"

func opsPath() string          { return "/v1/vaults/" + vault + "/ops" }
func blobPath(h string) string { return "/v1/vaults/" + vault + "/blobs/" + h }

// A valid blinded-hash-shaped key (hex).
const hashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const hashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// ── Tests ─────────────────────────────────────────────────────────────────────

func TestAuthRequired(t *testing.T) {
	h := newHarness(t)
	// No token.
	resp := h.do("GET", opsPath()+"?since=0", nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: want 401, got %d", resp.StatusCode)
	}
	resp.Body.Close()
	// Bad token.
	resp = h.do("GET", opsPath()+"?since=0", nil, "vsk_nope")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: want 401, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestVaultOwnershipIsolation(t *testing.T) {
	h := newHarness(t)
	// alice claims the vault by appending.
	resp := h.jsonReq("POST", opsPath(), map[string]any{
		"baseCursor": 0,
		"ops":        []map[string]any{{"clientOpId": "a:1", "ciphertext": "Zg==", "blobRefs": []string{}}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("alice append: %d", resp.StatusCode)
	}
	resp.Body.Close()

	// bob (different account/token) must not access alice's vault.
	bob := mkUser(t, h.store, "bob", "password123")
	bobToken, _ := h.store.CreateAPIToken(context.Background(), bob.ID, domain.NewTokenName("t"))
	resp = h.do("GET", opsPath()+"?since=0", nil, bobToken)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bob access: want 403, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestAppendPullRoundtripAndSeq(t *testing.T) {
	h := newHarness(t)
	// Append op with no blob refs.
	resp := h.jsonReq("POST", opsPath(), map[string]any{
		"baseCursor": 0,
		"ops":        []map[string]any{{"clientOpId": "a:1", "ciphertext": "b3Ax", "blobRefs": []string{}}},
	})
	var ar struct {
		Assigned []struct {
			ClientOpId string
			Seq        int64
		} `json:"assigned"`
		HeadCursor int64 `json:"headCursor"`
	}
	ar = decode[struct {
		Assigned []struct {
			ClientOpId string
			Seq        int64
		} `json:"assigned"`
		HeadCursor int64 `json:"headCursor"`
	}](t, resp)
	if len(ar.Assigned) != 1 || ar.Assigned[0].Seq != 1 || ar.HeadCursor != 1 {
		t.Fatalf("first append: %+v", ar)
	}

	// Pull from 0 → see it.
	resp = h.do("GET", opsPath()+"?since=0", nil, h.token)
	pr := decode[struct {
		Ops []struct {
			Seq        int64  `json:"seq"`
			Ciphertext string `json:"ciphertext"`
		} `json:"ops"`
		NextCursor int64 `json:"nextCursor"`
		HasMore    bool  `json:"hasMore"`
	}](t, resp)
	if len(pr.Ops) != 1 || pr.Ops[0].Seq != 1 || pr.Ops[0].Ciphertext != "b3Ax" || pr.NextCursor != 1 {
		t.Fatalf("pull: %+v", pr)
	}
}

func TestIdempotentAppend(t *testing.T) {
	h := newHarness(t)
	payload := map[string]any{
		"baseCursor": 0,
		"ops":        []map[string]any{{"clientOpId": "a:1", "ciphertext": "eA==", "blobRefs": []string{}}},
	}
	type appendResp struct {
		Assigned []struct {
			ClientOpId string `json:"clientOpId"`
			Seq        int64  `json:"seq"`
		} `json:"assigned"`
		HeadCursor int64 `json:"headCursor"`
	}
	first := decode[appendResp](t, h.jsonReq("POST", opsPath(), payload))
	second := decode[appendResp](t, h.jsonReq("POST", opsPath(), payload))
	if first.Assigned[0].Seq != 1 || second.Assigned[0].Seq != 1 {
		t.Fatalf("idempotency broken: %+v %+v", first, second)
	}
	// Only one op should exist.
	pr := decode[struct {
		Ops []json.RawMessage `json:"ops"`
	}](t, h.do("GET", opsPath()+"?since=0", nil, h.token))
	if len(pr.Ops) != 1 {
		t.Fatalf("double append: %d ops", len(pr.Ops))
	}
}

func TestMissingBlobIs422(t *testing.T) {
	h := newHarness(t)
	resp := h.jsonReq("POST", opsPath(), map[string]any{
		"baseCursor": 0,
		"ops":        []map[string]any{{"clientOpId": "a:1", "ciphertext": "eA==", "blobRefs": []string{hashA}}},
	})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("missing blob: want 422, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Upload the blob, then the append succeeds.
	put := h.do("PUT", blobPath(hashA), []byte("ciphertext-bytes"), h.token)
	if put.StatusCode != http.StatusCreated {
		t.Fatalf("put blob: want 201, got %d", put.StatusCode)
	}
	put.Body.Close()

	resp = h.jsonReq("POST", opsPath(), map[string]any{
		"baseCursor": 0,
		"ops":        []map[string]any{{"clientOpId": "a:1", "ciphertext": "eA==", "blobRefs": []string{hashA}}},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("append after upload: want 200, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestBlobLifecycleAndDedup(t *testing.T) {
	h := newHarness(t)
	// check → missing both
	chk := decode[struct {
		Missing []string `json:"missing"`
	}](t,
		h.jsonReq("POST", "/v1/vaults/"+vault+"/blobs:check", map[string]any{"hashes": []string{hashA, hashB}}))
	if len(chk.Missing) != 2 {
		t.Fatalf("check: want 2 missing, got %v", chk.Missing)
	}
	// upload A
	put := h.do("PUT", blobPath(hashA), []byte("hello"), h.token)
	if put.StatusCode != http.StatusCreated {
		t.Fatalf("put A: %d", put.StatusCode)
	}
	put.Body.Close()
	// re-put A → 200 (dedup)
	put = h.do("PUT", blobPath(hashA), []byte("hello"), h.token)
	if put.StatusCode != http.StatusOK {
		t.Fatalf("re-put A: want 200, got %d", put.StatusCode)
	}
	put.Body.Close()
	// check → only B missing
	chk = decode[struct {
		Missing []string `json:"missing"`
	}](t,
		h.jsonReq("POST", "/v1/vaults/"+vault+"/blobs:check", map[string]any{"hashes": []string{hashA, hashB}}))
	if len(chk.Missing) != 1 || chk.Missing[0] != hashB {
		t.Fatalf("check after upload: %v", chk.Missing)
	}
	// GET A → bytes
	get := h.do("GET", blobPath(hashA), nil, h.token)
	body, _ := io.ReadAll(get.Body)
	get.Body.Close()
	if get.StatusCode != 200 || string(body) != "hello" {
		t.Fatalf("get A: %d %q", get.StatusCode, body)
	}
	// GET B → 404
	get = h.do("GET", blobPath(hashB), nil, h.token)
	get.Body.Close()
	if get.StatusCode != http.StatusNotFound {
		t.Fatalf("get B: want 404, got %d", get.StatusCode)
	}
}

const hashC = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

func batchPath() string { return "/v1/vaults/" + vault + "/blobs:batch" }

// b64 is the wire encoding the batch endpoint expects for blob bytes.
func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestBatchBlobUpload(t *testing.T) {
	h := newHarness(t)

	// Batch-upload A and B in one request.
	resp := h.jsonReq("POST", batchPath(), map[string]any{
		"blobs": []map[string]any{
			{"hash": hashA, "data": b64("alpha")},
			{"hash": hashB, "data": b64("bravo")},
		},
	})
	res := decode[struct {
		Count int `json:"count"`
	}](t, resp)
	if resp.StatusCode != http.StatusOK || res.Count != 2 {
		t.Fatalf("batch: status %d count %d", resp.StatusCode, res.Count)
	}

	// blobs:check now reports both present (nothing missing).
	chk := decode[struct {
		Missing []string `json:"missing"`
	}](t, h.jsonReq("POST", "/v1/vaults/"+vault+"/blobs:check",
		map[string]any{"hashes": []string{hashA, hashB}}))
	if len(chk.Missing) != 0 {
		t.Fatalf("check after batch: want none missing, got %v", chk.Missing)
	}

	// Bytes are retrievable via the ordinary GET.
	get := h.do("GET", blobPath(hashB), nil, h.token)
	body, _ := io.ReadAll(get.Body)
	get.Body.Close()
	if get.StatusCode != 200 || string(body) != "bravo" {
		t.Fatalf("get B: %d %q", get.StatusCode, body)
	}

	// Re-batching the same blobs is idempotent (still 200).
	resp = h.jsonReq("POST", batchPath(), map[string]any{
		"blobs": []map[string]any{{"hash": hashA, "data": b64("alpha")}},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-batch: want 200, got %d", resp.StatusCode)
	}
}

func TestBatchBlobLimits(t *testing.T) {
	h := newHarness(t)

	// Empty batch is a no-op 200.
	resp := h.jsonReq("POST", batchPath(), map[string]any{"blobs": []map[string]any{}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("empty batch: want 200, got %d", resp.StatusCode)
	}

	// More than MaxBlobsPerBatch (3) → 413.
	resp = h.jsonReq("POST", batchPath(), map[string]any{
		"blobs": []map[string]any{
			{"hash": hashA, "data": b64("a")},
			{"hash": hashB, "data": b64("b")},
			{"hash": hashC, "data": b64("c")},
			{"hash": "ddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", "data": b64("d")},
		},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized count: want 413, got %d", resp.StatusCode)
	}

	// A single blob over MaxBlobSize (1024) → 413.
	big := make([]byte, 1025)
	resp = h.jsonReq("POST", batchPath(), map[string]any{
		"blobs": []map[string]any{{"hash": hashA, "data": base64.StdEncoding.EncodeToString(big)}},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized blob: want 413, got %d", resp.StatusCode)
	}

	// A malformed hash → 400.
	resp = h.jsonReq("POST", batchPath(), map[string]any{
		"blobs": []map[string]any{{"hash": "not-hex!", "data": b64("x")}},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad hash: want 400, got %d", resp.StatusCode)
	}
}

func fetchPath() string { return "/v1/vaults/" + vault + "/blobs:fetch" }

// fetchRes mirrors the blobs:fetch response wire shape.
type fetchRes struct {
	Blobs []struct {
		Hash string `json:"hash"`
		Data string `json:"data"`
	} `json:"blobs"`
	Missing []string `json:"missing"`
}

func TestBatchBlobFetch(t *testing.T) {
	h := newHarness(t)

	// Seed A and B via the batch upload; C is never uploaded.
	resp := h.jsonReq("POST", batchPath(), map[string]any{
		"blobs": []map[string]any{
			{"hash": hashA, "data": b64("alpha")},
			{"hash": hashB, "data": b64("bravo")},
		},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seed batch: %d", resp.StatusCode)
	}

	// Fetch A, B, C in one call: A and B come back with bytes; C is missing.
	res := decode[fetchRes](t, h.jsonReq("POST", fetchPath(),
		map[string]any{"hashes": []string{hashA, hashB, hashC}}))
	got := map[string]string{}
	for _, b := range res.Blobs {
		raw, err := base64.StdEncoding.DecodeString(b.Data)
		if err != nil {
			t.Fatalf("decode %s: %v", b.Hash, err)
		}
		got[b.Hash] = string(raw)
	}
	if len(got) != 2 || got[hashA] != "alpha" || got[hashB] != "bravo" {
		t.Fatalf("fetch: got %v", got)
	}
	if len(res.Missing) != 1 || res.Missing[0] != hashC {
		t.Fatalf("fetch: want missing [C], got %v", res.Missing)
	}

	// A syntactically-invalid key reports as missing (never reaches the store).
	res = decode[fetchRes](t, h.jsonReq("POST", fetchPath(),
		map[string]any{"hashes": []string{"not-hex!"}}))
	if len(res.Blobs) != 0 || len(res.Missing) != 1 || res.Missing[0] != "not-hex!" {
		t.Fatalf("fetch invalid: blobs %v missing %v", res.Blobs, res.Missing)
	}

	// More than MaxBlobsPerBatch (3) → 413.
	resp = h.jsonReq("POST", fetchPath(), map[string]any{
		"hashes": []string{hashA, hashB, hashC,
			"ddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized count: want 413, got %d", resp.StatusCode)
	}
}

func TestPullPagination(t *testing.T) {
	h := newHarness(t)
	// Append 3 ops (MaxOpsPerPost=3).
	h.jsonReq("POST", opsPath(), map[string]any{
		"baseCursor": 0,
		"ops": []map[string]any{
			{"clientOpId": "a:1", "ciphertext": "MQ==", "blobRefs": []string{}},
			{"clientOpId": "a:2", "ciphertext": "Mg==", "blobRefs": []string{}},
			{"clientOpId": "a:3", "ciphertext": "Mw==", "blobRefs": []string{}},
		},
	}).Body.Close()

	// DefaultPullLimit=2 → first page has 2, hasMore true.
	type pull struct {
		Ops []struct {
			Seq int64 `json:"seq"`
		} `json:"ops"`
		NextCursor int64 `json:"nextCursor"`
		HasMore    bool  `json:"hasMore"`
	}
	p1 := decode[pull](t, h.do("GET", opsPath()+"?since=0", nil, h.token))
	if len(p1.Ops) != 2 || !p1.HasMore || p1.NextCursor != 2 {
		t.Fatalf("page 1: %+v", p1)
	}
	p2 := decode[pull](t, h.do("GET", opsPath()+"?since=2", nil, h.token))
	if len(p2.Ops) != 1 || p2.HasMore || p2.NextCursor != 3 {
		t.Fatalf("page 2: %+v", p2)
	}
}

func TestLimits(t *testing.T) {
	h := newHarness(t)
	// Too many ops (MaxOpsPerPost=3).
	ops := make([]map[string]any, 4)
	for i := range ops {
		ops[i] = map[string]any{"clientOpId": "a:" + string(rune('1'+i)), "ciphertext": "eA==", "blobRefs": []string{}}
	}
	resp := h.jsonReq("POST", opsPath(), map[string]any{"baseCursor": 0, "ops": ops})
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("too many ops: want 413, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Blob too large (MaxBlobSize=1024).
	big := bytes.Repeat([]byte("x"), 2048)
	resp = h.do("PUT", blobPath(hashA), big, h.token)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("big blob: want 413, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func preflightPath() string { return "/v1/vaults/" + vault + "/preflight" }

type preflightResp struct {
	Claimed  bool    `json:"claimed"`
	KeyCheck *string `json:"keyCheck"`
}

// mkToken registers a second account and mints it a token, so tests can prove a
// preflight by one account doesn't affect another's ability to claim.
func mkToken(t *testing.T, st *store.Store, name string) (int64, string) {
	t.Helper()
	u := mkUser(t, st, name, "password123")
	tok, err := st.CreateAPIToken(context.Background(), u.ID, domain.NewTokenName("test"))
	if err != nil {
		t.Fatalf("create token for %s: %v", name, err)
	}
	return u.ID, tok
}

func TestPreflightAuth(t *testing.T) {
	h := newHarness(t)

	// No token → 401.
	resp := h.do("GET", preflightPath(), nil, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: want 401, got %d", resp.StatusCode)
	}

	// Bad token → 401.
	resp = h.do("GET", preflightPath(), nil, "not-a-real-token")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: want 401, got %d", resp.StatusCode)
	}
}

// TestPreflightDoesNotClaim is the load-bearing property: pressing "Test
// connection" on an unclaimed vault must report it un-claimed AND leave it
// un-claimed, so another account can still become its owner.
func TestPreflightDoesNotClaim(t *testing.T) {
	h := newHarness(t)

	// alice preflights a fresh vault → reachable, accessible, not yet claimed.
	pf := decode[preflightResp](t, h.do("GET", preflightPath(), nil, h.token))
	if pf.Claimed || pf.KeyCheck != nil {
		t.Fatalf("fresh preflight: want {claimed:false, keyCheck:null}, got %+v", pf)
	}

	// bob (a different account) can now claim the vault by writing to it — proof
	// alice's preflight didn't stake a claim.
	_, bobToken := mkToken(t, h.store, "bob")
	put := h.do("PUT", blobPath(hashA), []byte("bob's bytes"), bobToken)
	put.Body.Close()
	if put.StatusCode != http.StatusCreated {
		t.Fatalf("bob claim via PUT: want 201, got %d", put.StatusCode)
	}

	// alice now sees the vault as owned by someone else → 403.
	resp := h.do("GET", preflightPath(), nil, h.token)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("preflight after bob claim: want 403, got %d", resp.StatusCode)
	}

	// bob's own preflight sees it claimed.
	pf = decode[preflightResp](t, h.do("GET", preflightPath(), nil, bobToken))
	if !pf.Claimed {
		t.Fatalf("bob preflight: want claimed:true, got %+v", pf)
	}
}

// TestPreflightKeyCheck exercises the folded-in key-check fetch: the client
// names the (client-derived) key-check blob via ?keyCheck=<hash> and gets its
// bytes back in the same round-trip, or null when unstamped/unrequested.
func TestPreflightKeyCheck(t *testing.T) {
	h := newHarness(t)

	// Stamp the vault: alice PUTs the key-check record (also claims the vault).
	put := h.do("PUT", blobPath(hashA), []byte("key-check-bytes"), h.token)
	put.Body.Close()
	if put.StatusCode != http.StatusCreated {
		t.Fatalf("stamp key-check: want 201, got %d", put.StatusCode)
	}

	// Without the param: claimed, but keyCheck null (server doesn't know the key).
	pf := decode[preflightResp](t, h.do("GET", preflightPath(), nil, h.token))
	if !pf.Claimed || pf.KeyCheck != nil {
		t.Fatalf("no param: want {claimed:true, keyCheck:null}, got %+v", pf)
	}

	// Named present blob → its base64 bytes come back.
	pf = decode[preflightResp](t, h.do("GET", preflightPath()+"?keyCheck="+hashA, nil, h.token))
	want := base64.StdEncoding.EncodeToString([]byte("key-check-bytes"))
	if pf.KeyCheck == nil || *pf.KeyCheck != want {
		t.Fatalf("named present: want keyCheck %q, got %+v", want, pf)
	}

	// Named absent blob → null (unstamped from this device's perspective).
	pf = decode[preflightResp](t, h.do("GET", preflightPath()+"?keyCheck="+hashB, nil, h.token))
	if pf.KeyCheck != nil {
		t.Fatalf("named absent: want keyCheck null, got %+v", pf)
	}

	// Malformed hash → 400.
	resp := h.do("GET", preflightPath()+"?keyCheck=not-hex!", nil, h.token)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad keyCheck: want 400, got %d", resp.StatusCode)
	}
}
