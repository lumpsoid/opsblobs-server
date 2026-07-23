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
)

// API holds the dependencies for the sync endpoints. Each is a narrow,
// single-purpose port (contract §5); the concrete store satisfies all of them,
// but this feature only sees the capabilities it uses.
type API struct {
	Auth   domain.TokenAuthenticator
	Vaults domain.VaultAccess
	OpsR   domain.OpLogReader
	OpsW   domain.OpLogAppender
	Blobs  domain.BlobStore
	Cfg    *config.Config
	Log    *slog.Logger
}

// Register wires the spec endpoints onto mux. All live under
// /v1/vaults/{vaultId}/ and require a Bearer token.
func (a *API) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/vaults/{vaultId}/ops", a.handlePullOps)
	mux.HandleFunc("POST /v1/vaults/{vaultId}/ops", a.handleAppendOps)
	mux.HandleFunc("POST /v1/vaults/{vaultId}/blobs:check", a.handleCheckBlobs)
	mux.HandleFunc("POST /v1/vaults/{vaultId}/blobs:batch", a.handleBatchBlobs)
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
		a.internalError(w, "ensure vault access", err)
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
		a.internalError(w, "pull ops", err)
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
		a.internalError(w, "append ops", err)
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
		a.internalError(w, "check blobs", err)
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
		a.internalError(w, "batch blobs", err)
		return
	}
	writeJSON(w, http.StatusOK, batchResJSON{Count: len(inputs)})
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
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "blob exceeds max size")
			return
		}
		writeError(w, http.StatusBadRequest, "could not read body")
		return
	}
	created, err := a.Blobs.WriteBlob(r.Context(), av.vaultID, hash, data)
	if err != nil {
		a.internalError(w, "put blob", err)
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
	data, err := a.Blobs.ReadBlob(r.Context(), av.vaultID, hash)
	if errors.Is(err, domain.ErrBlobNotFound) {
		writeError(w, http.StatusNotFound, "blob not found")
		return
	}
	if err != nil {
		a.internalError(w, "get blob", err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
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

func (a *API) internalError(w http.ResponseWriter, ctx string, err error) {
	if a.Log != nil {
		a.Log.Error("internal error", "op", ctx, "err", err)
	}
	writeError(w, http.StatusInternalServerError, "internal error")
}
