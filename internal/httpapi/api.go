// Package httpapi implements the client↔server sync contract from
// docs/server-api-spec.md: the oplog (§4) and blob (§5) endpoints, guarded by
// Bearer-token auth. The server stores only ciphertext and never merges.
package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
	"github.com/lumpsoid/obsidian-sync-server/internal/reqid"
)

// API holds the dependencies for the sync endpoints. Each is a narrow,
// single-purpose port (contract §5); the concrete store satisfies all of them,
// but this feature only sees the capabilities it uses.
type API struct {
	Auth   domain.TokenAuthenticator
	Vaults domain.VaultAccess
	Owners domain.VaultOwnerReader
	OpsR   domain.OpLogReader
	OpsW   domain.OpLogAppender
	Blobs  domain.BlobStore
	Cfg    *config.Config
	Log    *slog.Logger
}

// Register wires the spec endpoints onto mux. All live under
// /v1/vaults/{vaultId}/ and require a Bearer token.
func (a *API) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/vaults/{vaultId}/preflight", a.handlePreflight)
	mux.HandleFunc("GET /v1/vaults/{vaultId}/ops", a.handlePullOps)
	mux.HandleFunc("POST /v1/vaults/{vaultId}/ops", a.handleAppendOps)
	mux.HandleFunc("POST /v1/vaults/{vaultId}/blobs:check", a.handleCheckBlobs)
	mux.HandleFunc("POST /v1/vaults/{vaultId}/blobs:batch", a.handleBatchBlobs)
	mux.HandleFunc("POST /v1/vaults/{vaultId}/blobs:fetch", a.handleFetchBlobs)
	mux.HandleFunc("PUT /v1/vaults/{vaultId}/blobs/{hash}", a.handlePutBlob)
	mux.HandleFunc("GET /v1/vaults/{vaultId}/blobs/{hash}", a.handleGetBlob)
}

// ── Wire types (field names must match the client, src/network/server-sync.ts) ─

type opRecordJSON struct {
	Seq        int64    `json:"seq"`
	DeviceID   string   `json:"deviceId"`
	TS         int64    `json:"ts"`
	Ciphertext string   `json:"ciphertext"`
	BlobRefs   []string `json:"blobRefs"`
}

type pullResultJSON struct {
	Ops        []opRecordJSON `json:"ops"`
	NextCursor int64          `json:"nextCursor"`
	HasMore    bool           `json:"hasMore"`
}

type appendOpJSON struct {
	ClientOpID string   `json:"clientOpId"`
	Ciphertext string   `json:"ciphertext"`
	BlobRefs   []string `json:"blobRefs"`
}

type appendReqJSON struct {
	BaseCursor int64          `json:"baseCursor"`
	Ops        []appendOpJSON `json:"ops"`
}

type assignedJSON struct {
	ClientOpID string `json:"clientOpId"`
	Seq        int64  `json:"seq"`
}

type appendResultJSON struct {
	Assigned   []assignedJSON `json:"assigned"`
	HeadCursor int64          `json:"headCursor"`
}

type checkReqJSON struct {
	Hashes []string `json:"hashes"`
}

type checkResJSON struct {
	Missing []string `json:"missing"`
}

type batchBlobJSON struct {
	Hash string `json:"hash"`
	Data string `json:"data"` // standard base64 (with padding) of the encrypted bytes
}

type batchReqJSON struct {
	Blobs []batchBlobJSON `json:"blobs"`
}

type batchResJSON struct {
	Count int `json:"count"` // number of blobs stored (== len(blobs) on success)
}

type fetchReqJSON struct {
	Hashes []string `json:"hashes"`
}

type fetchResJSON struct {
	Blobs   []batchBlobJSON `json:"blobs"`   // hash + standard base64 of the bytes, for each held blob
	Missing []string        `json:"missing"` // requested hashes the vault does not hold
}

type preflightResJSON struct {
	Claimed  bool    `json:"claimed"`  // true once this account owns the vault
	KeyCheck *string `json:"keyCheck"` // base64 of the key-check blob, or null when absent/unrequested
}

// maxKeyCheckBytes caps the key-check blob preflight will inline. The real
// record is a sealed tag of ~100 bytes; anything larger isn't a key-check, so
// preflight leaves it out rather than buffering a big blob into a JSON string
// (large blobs belong on the streaming GET /blobs/{hash} path).
const maxKeyCheckBytes = 64 << 10

// ── Auth ──────────────────────────────────────────────────────────────────────

type authedVault struct {
	user    *domain.User
	vaultID string
}

// authVault resolves the Bearer token and vault access, writing the appropriate
// error response and returning ok=false on failure.
func (a *API) authVault(w http.ResponseWriter, r *http.Request) (authedVault, bool) {
	token, ok := bearerToken(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "missing or malformed Authorization header")
		return authedVault{}, false
	}
	user, err := a.Auth.AuthenticateToken(r.Context(), token)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid token")
		return authedVault{}, false
	}
	vaultID := r.PathValue("vaultId")
	if vaultID == "" {
		writeError(w, http.StatusBadRequest, "missing vaultId")
		return authedVault{}, false
	}
	if err := a.Vaults.EnsureVaultAccess(r.Context(), vaultID, user.ID); err != nil {
		if errors.Is(err, domain.ErrVaultForbidden) {
			writeError(w, http.StatusForbidden, "vault owned by another account")
			return authedVault{}, false
		}
		a.internalError(w, r, "ensure vault access", err)
		return authedVault{}, false
	}
	return authedVault{user: user, vaultID: vaultID}, true
}

func bearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(h[len(prefix):]), true
}

// ── Handlers ──────────────────────────────────────────────────────────────────

func (a *API) handlePullOps(w http.ResponseWriter, r *http.Request) {
	av, ok := a.authVault(w, r)
	if !ok {
		return
	}
	// Parse the raw query values (plumbing); the decision of how to default and
	// clamp them lives in the domain (contract §3).
	window := domain.ResolvePullWindow(
		parseInt(r.URL.Query().Get("since"), 0),
		parseInt(r.URL.Query().Get("limit"), 0),
		domain.PullBounds{Default: a.Cfg.DefaultPullLimit, Max: a.Cfg.MaxPullLimit},
	)

	ops, nextCursor, hasMore, err := a.OpsR.PullOps(r.Context(), av.vaultID, window)
	if err != nil {
		a.internalError(w, r, "pull ops", err)
		return
	}
	out := pullResultJSON{Ops: make([]opRecordJSON, 0, len(ops)), NextCursor: nextCursor, HasMore: hasMore}
	for _, op := range ops {
		out.Ops = append(out.Ops, opRecordJSON{
			Seq: op.Seq, DeviceID: op.DeviceID, TS: op.TS,
			Ciphertext: op.Ciphertext, BlobRefs: op.BlobRefs,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) handleAppendOps(w http.ResponseWriter, r *http.Request) {
	av, ok := a.authVault(w, r)
	if !ok {
		return
	}
	var req appendReqJSON
	if !a.decodeJSON(w, r, &req) {
		return
	}
	// baseCursor is advisory only — append-only never clobbers, so we always
	// accept (spec §9.3, resolved: always-accept in v1). The batch-size cap is a
	// named domain rule (contract §3); the handler only maps its verdict to HTTP.
	if err := domain.CheckBatchSize(len(req.Ops), a.Cfg.MaxOpsPerPost); err != nil {
		writeError(w, http.StatusRequestEntityTooLarge,
			"too many ops in one request (max "+strconv.Itoa(a.Cfg.MaxOpsPerPost)+")")
		return
	}

	inputs := make([]domain.AppendInput, 0, len(req.Ops))
	for _, op := range req.Ops {
		if op.ClientOpID == "" || op.Ciphertext == "" {
			writeError(w, http.StatusBadRequest, "each op needs clientOpId and ciphertext")
			return
		}
		refs := op.BlobRefs
		if refs == nil {
			refs = []string{}
		}
		inputs = append(inputs, domain.AppendInput{
			ClientOpID: op.ClientOpID,
			Ciphertext: op.Ciphertext,
			BlobRefs:   refs,
		})
	}

	assigned, head, err := a.OpsW.AppendOps(r.Context(), av.vaultID, inputs)
	if err != nil {
		if errors.Is(err, domain.ErrMissingBlob) {
			// Spec §4.2: reference to an un-uploaded blob → 422; upload blobs first.
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		a.internalError(w, r, "append ops", err)
		return
	}
	out := appendResultJSON{Assigned: make([]assignedJSON, 0, len(assigned)), HeadCursor: head}
	for _, as := range assigned {
		out.Assigned = append(out.Assigned, assignedJSON{ClientOpID: as.ClientOpID, Seq: as.Seq})
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) handleCheckBlobs(w http.ResponseWriter, r *http.Request) {
	av, ok := a.authVault(w, r)
	if !ok {
		return
	}
	var req checkReqJSON
	if !a.decodeJSON(w, r, &req) {
		return
	}
	// Parse each key at the seam. A syntactically-invalid key can't name a blob
	// the vault has, so it reports as "missing" (preserving the pre-parse
	// behaviour); only well-formed keys reach the store.
	parsed := make([]domain.BlobHash, 0, len(req.Hashes))
	missing := make([]string, 0)
	for _, raw := range req.Hashes {
		h, err := domain.ParseBlobHash(raw)
		if err != nil {
			missing = append(missing, raw)
			continue
		}
		parsed = append(parsed, h)
	}
	absent, err := a.Blobs.CheckBlobs(r.Context(), av.vaultID, parsed)
	if err != nil {
		a.internalError(w, r, "check blobs", err)
		return
	}
	for _, h := range absent {
		missing = append(missing, h.String())
	}
	writeJSON(w, http.StatusOK, checkResJSON{Missing: missing})
}

// handleBatchBlobs stores many blobs in one request (spec §5.5), collapsing a
// first sync's thousands of one-blob PUT round-trips into a handful of calls.
// The body is JSON with base64 blob bytes; it is capped by MaxBlobBatchSize
// (larger than the ordinary JSON body cap) and MaxBlobsPerBatch. Each blob is
// still bounded by MaxBlobSize. Like PUT it is idempotent by hash, so a client
// safely retries the whole batch.
func (a *API) handleBatchBlobs(w http.ResponseWriter, r *http.Request) {
	av, ok := a.authVault(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, a.Cfg.MaxBlobBatchSize)
	var req batchReqJSON
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "blob batch exceeds max size")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if len(req.Blobs) > a.Cfg.MaxBlobsPerBatch {
		writeError(w, http.StatusRequestEntityTooLarge,
			"too many blobs in one batch (max "+strconv.Itoa(a.Cfg.MaxBlobsPerBatch)+")")
		return
	}

	inputs := make([]domain.BlobInput, 0, len(req.Blobs))
	for _, b := range req.Blobs {
		hash, err := domain.ParseBlobHash(b.Hash)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid blob hash")
			return
		}
		data, err := base64.StdEncoding.DecodeString(b.Data)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid base64 blob data")
			return
		}
		if int64(len(data)) > a.Cfg.MaxBlobSize {
			writeError(w, http.StatusRequestEntityTooLarge, "blob exceeds max size")
			return
		}
		inputs = append(inputs, domain.BlobInput{Hash: hash, Data: data})
	}
	if len(inputs) == 0 {
		writeJSON(w, http.StatusOK, batchResJSON{Count: 0})
		return
	}
	if _, err := a.Blobs.WriteBlobs(r.Context(), av.vaultID, inputs); err != nil {
		a.internalError(w, r, "batch blobs", err)
		return
	}
	writeJSON(w, http.StatusOK, batchResJSON{Count: len(inputs)})
}

// handleFetchBlobs returns many blobs' bytes in one request (spec §5.6), the
// download-side mirror of blobs:batch — collapsing a first sync's thousands of
// one-blob GET round-trips into a handful of calls. The body is JSON with the
// requested hashes; the response carries each held blob (base64 bytes) plus a
// missing list for hashes the vault does not hold (a hash absent here is a
// legitimate "not held", not an error, matching the single GET's 404). It is
// capped by MaxBlobsPerBatch (request count) and MaxBlobBatchSize (combined
// response bytes); a batch whose blobs would exceed the latter is refused with
// 413 so the client can request fewer or stream a large blob via single GET.
func (a *API) handleFetchBlobs(w http.ResponseWriter, r *http.Request) {
	av, ok := a.authVault(w, r)
	if !ok {
		return
	}
	var req fetchReqJSON
	if !a.decodeJSON(w, r, &req) {
		return
	}
	if len(req.Hashes) > a.Cfg.MaxBlobsPerBatch {
		writeError(w, http.StatusRequestEntityTooLarge,
			"too many blobs in one batch (max "+strconv.Itoa(a.Cfg.MaxBlobsPerBatch)+")")
		return
	}
	// A syntactically-invalid key can't name a blob the vault holds, so it reports
	// as missing (never reaching the store) — the tolerant behaviour of blobs:check.
	parsed := make([]domain.BlobHash, 0, len(req.Hashes))
	for _, raw := range req.Hashes {
		if h, err := domain.ParseBlobHash(raw); err == nil {
			parsed = append(parsed, h)
		}
	}

	blobs, err := a.Blobs.ReadBlobs(r.Context(), av.vaultID, parsed, a.Cfg.MaxBlobBatchSize)
	if err != nil {
		if errors.Is(err, domain.ErrBlobBatchTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "blob batch response exceeds max size")
			return
		}
		a.internalError(w, r, "fetch blobs", err)
		return
	}

	out := fetchResJSON{
		Blobs:   make([]batchBlobJSON, 0, len(blobs)),
		Missing: make([]string, 0),
	}
	found := make(map[string]struct{}, len(blobs))
	for _, b := range blobs {
		found[b.Hash.String()] = struct{}{}
		out.Blobs = append(out.Blobs, batchBlobJSON{
			Hash: b.Hash.String(),
			Data: base64.StdEncoding.EncodeToString(b.Data),
		})
	}
	// Every requested hash the store did not return (unheld or invalid) is missing,
	// reported in request order.
	for _, raw := range req.Hashes {
		if _, ok := found[raw]; !ok {
			out.Missing = append(out.Missing, raw)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) handlePutBlob(w http.ResponseWriter, r *http.Request) {
	av, ok := a.authVault(w, r)
	if !ok {
		return
	}
	hash, err := domain.ParseBlobHash(r.PathValue("hash"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid blob hash")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, a.Cfg.MaxBlobSize)
	created, err := a.Blobs.WriteBlobFrom(r.Context(), av.vaultID, hash, r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "blob exceeds max size")
			return
		}
		a.internalError(w, r, "put blob", err)
		return
	}
	if created {
		w.WriteHeader(http.StatusCreated) // 201
	} else {
		w.WriteHeader(http.StatusOK) // 200 already existed
	}
}

func (a *API) handleGetBlob(w http.ResponseWriter, r *http.Request) {
	av, ok := a.authVault(w, r)
	if !ok {
		return
	}
	hash, err := domain.ParseBlobHash(r.PathValue("hash"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid blob hash")
		return
	}
	rc, size, err := a.Blobs.OpenBlob(r.Context(), av.vaultID, hash)
	if errors.Is(err, domain.ErrBlobNotFound) {
		writeError(w, http.StatusNotFound, "blob not found")
		return
	}
	if err != nil {
		a.internalError(w, r, "get blob", err)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

// handlePreflight is the side-effect-free setup probe behind the client's
// "Test connection" button (and the "Unlock & verify" fingerprint check).
// Unlike every other endpoint it must NOT claim the vault: it resolves the
// Bearer token and reports whether this account owns the vault (401 bad token,
// 403 owned by another account), reading the ownership verdict from the domain
// without ever writing. A reachable 200 with the right token and no 403 is the
// whole "server URL + token + vault" check the client needs.
//
// When the client passes ?keyCheck=<hash> and the owned vault holds that
// (client-derived) key-check blob, its bytes come back base64-encoded so the
// client can classify the passphrase as match/mismatch/unstamped in the same
// round-trip. The server can't know which blob is the key-check record — its key
// is derived client-side — so the client names it; the server only serves the
// bytes of a blob the vault already holds. Otherwise keyCheck is null.
func (a *API) handlePreflight(w http.ResponseWriter, r *http.Request) {
	token, ok := bearerToken(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "missing or malformed Authorization header")
		return
	}
	user, err := a.Auth.AuthenticateToken(r.Context(), token)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid token")
		return
	}
	vaultID := r.PathValue("vaultId")
	if vaultID == "" {
		writeError(w, http.StatusBadRequest, "missing vaultId")
		return
	}

	// Read the ownership verdict without claiming: the domain decides, we only
	// map it. claim==true means "unclaimed — a first-touch would claim it", so
	// it is not yet claimed; claim==false with no error means this account
	// already owns it; ErrVaultForbidden means another account does.
	owner, err := a.Owners.VaultOwner(r.Context(), vaultID)
	if err != nil {
		a.internalError(w, r, "preflight vault owner", err)
		return
	}
	claim, err := domain.DecideVaultAccess(owner, user.ID)
	if errors.Is(err, domain.ErrVaultForbidden) {
		writeError(w, http.StatusForbidden, "vault owned by another account")
		return
	}
	if err != nil {
		a.internalError(w, r, "preflight decide access", err)
		return
	}
	out := preflightResJSON{Claimed: !claim}

	// Fold the key-check fetch into this round-trip when asked. Only an owned
	// vault holds blobs, so we skip the lookup for an unclaimed one. A blob
	// larger than a key-check record can plausibly be is left out (keyCheck stays
	// null) — preflight is not a large-blob fetch path.
	if raw := r.URL.Query().Get("keyCheck"); raw != "" && out.Claimed {
		hash, err := domain.ParseBlobHash(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid keyCheck hash")
			return
		}
		rc, size, err := a.Blobs.OpenBlob(r.Context(), vaultID, hash)
		switch {
		case errors.Is(err, domain.ErrBlobNotFound):
			// unstamped — leave keyCheck null
		case err != nil:
			a.internalError(w, r, "preflight key-check", err)
			return
		default:
			defer rc.Close()
			if size <= maxKeyCheckBytes {
				b, err := io.ReadAll(rc)
				if err != nil {
					a.internalError(w, r, "preflight read key-check", err)
					return
				}
				s := base64.StdEncoding.EncodeToString(b)
				out.KeyCheck = &s
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// ── Small helpers ─────────────────────────────────────────────────────────────

func parseInt(s string, def int64) int64 {
	if s == "" {
		return def
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return def
	}
	return n
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (a *API) decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, a.Cfg.MaxRequestBodySize)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

func (a *API) internalError(w http.ResponseWriter, r *http.Request, ctx string, err error) {
	if a.Log != nil {
		a.Log.Error("internal error", "req_id", reqid.FromContext(r.Context()), "op", ctx, "err", err)
	}
	writeError(w, http.StatusInternalServerError, "internal error")
}
