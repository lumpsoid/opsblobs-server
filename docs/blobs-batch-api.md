# Blob batch API — client integration reference

This document specifies the two **batch blob** endpoints so a client can
implement the calls without reading the server source. They collapse a first
sync's thousands of one-blob round-trips into a handful of requests:

- `POST /v1/vaults/{vaultId}/blobs:batch` — **upload** many blobs in one request.
- `POST /v1/vaults/{vaultId}/blobs:fetch` — **download** many blobs in one request.

They sit alongside the existing single-blob `PUT`/`GET /blobs/{hash}` (which
stream one blob and stay the right choice for large blobs). The batch endpoints
are for **many small blobs**; a single blob larger than the batch size cap must
use single `GET`/`PUT`.

Handler source: `internal/httpapi/api.go` (`handleBatchBlobs`, `handleFetchBlobs`).

---

## Common conventions

- **Base path:** all sync paths live under `/v1/vaults/{vaultId}/`. `vaultId` is
  the client-controlled opaque vault id.
- **Auth:** every request needs `Authorization: Bearer <token>`.
- **Content types:** request and response bodies are `application/json`.
- **Blob bytes on the wire:** standard base64 **with padding** (Go
  `base64.StdEncoding`), in the `data` field. The bytes are already ciphertext —
  the server never decrypts.
- **Hash:** a content-addressed blob key, hex, 8–128 chars (HMAC-SHA256 hex is
  64 chars). A syntactically-invalid key can never name a stored blob.

### Shared error responses (both endpoints)

Every error body is JSON: `{"error": "<message>"}`.

| Status | When |
| --- | --- |
| `401 Unauthorized` | Missing/malformed `Authorization` header, or invalid token. |
| `403 Forbidden` | The vault is owned by another account. |
| `400 Bad Request` | Body is not valid JSON, or exceeds `SYNC_MAX_REQUEST_BODY_SIZE`. |

---

## Download — `POST /v1/vaults/{vaultId}/blobs:fetch`

Returns the bytes for a set of blob hashes in one request. The download-side
mirror of `blobs:batch`.

### Request

```
POST /v1/vaults/{vaultId}/blobs:fetch
Authorization: Bearer <token>
Content-Type: application/json
```

```json
{
  "hashes": [
    "aaaaaaaa…64hex",
    "bbbbbbbb…64hex"
  ]
}
```

### Response — `200 OK`

```json
{
  "blobs": [
    { "hash": "aaaaaaaa…64hex", "data": "<base64 bytes>" },
    { "hash": "bbbbbbbb…64hex", "data": "<base64 bytes>" }
  ],
  "missing": [ "cccccccc…64hex" ]
}
```

- `blobs` — one entry **per requested hash the vault holds**, `data` is standard
  base64 of the stored (encrypted) bytes. Order is not guaranteed; match by
  `hash`. A present hash is returned **once** even if requested multiple times.
- `missing` — every requested hash the server did **not** return, in **request
  order**. A hash lands here when the vault does not hold it **or** the hash is
  syntactically invalid. This is a normal "not held" (the batch analogue of the
  single `GET` returning `404`), **not** an error — the request still succeeds
  with `200`.
- Both arrays are always present (never `null`); either may be empty. An empty
  `hashes` request returns `{"blobs": [], "missing": []}` with `200`.

### Errors specific to this endpoint

| Status | When |
| --- | --- |
| `413 Request Entity Too Large` | More than `SYNC_MAX_BLOBS_PER_BATCH` hashes in one request (`"too many blobs in one batch (max N)"`). |
| `413 Request Entity Too Large` | The combined size of the blobs to return would exceed `SYNC_MAX_BLOB_BATCH_SIZE` (`"blob batch response exceeds max size"`). Retry with fewer hashes, or fetch large blobs one at a time via single `GET`. |

> The combined-size cap is checked from stored metadata **before** any bytes are
> read, so an oversized batch fails fast. Keep batches to many *small* blobs.

---

## Upload — `POST /v1/vaults/{vaultId}/blobs:batch`

Stores many blobs in one request. Idempotent by hash (like single `PUT`), so the
whole batch can be safely retried.

### Request

```
POST /v1/vaults/{vaultId}/blobs:batch
Authorization: Bearer <token>
Content-Type: application/json
```

```json
{
  "blobs": [
    { "hash": "aaaaaaaa…64hex", "data": "<base64 bytes>" },
    { "hash": "bbbbbbbb…64hex", "data": "<base64 bytes>" }
  ]
}
```

### Response — `200 OK`

```json
{ "count": 2 }
```

- `count` — number of blobs stored (`== len(blobs)` on success). An empty
  `blobs` request is a no-op `200` with `count: 0`.

### Errors specific to this endpoint

| Status | When |
| --- | --- |
| `413 Request Entity Too Large` | More than `SYNC_MAX_BLOBS_PER_BATCH` blobs, the request body exceeds `SYNC_MAX_BLOB_BATCH_SIZE`, or any single blob exceeds `SYNC_MAX_BLOB_SIZE` (`"blob exceeds max size"`). |
| `400 Bad Request` | A blob `hash` is not valid hex, or `data` is not valid base64. |

> Note the asymmetry: on **upload** an invalid hash is a hard `400` (the client
> sent bad data); on **download** an invalid hash is reported in `missing` (it
> simply can't name a held blob).

---

## Limits (server config)

Defaults; overridable via environment variables on the server.

| Env var | Default | Meaning |
| --- | --- | --- |
| `SYNC_MAX_BLOBS_PER_BATCH` | `256` | Max blobs/hashes in one `blobs:batch` or `blobs:fetch` request. |
| `SYNC_MAX_BLOB_BATCH_SIZE` | `32 MiB` | Upload: max request body. Download: max **combined** response bytes. |
| `SYNC_MAX_BLOB_SIZE` | `100 MiB` | Max size of any single blob (enforced on upload; on download, a blob larger than the batch cap must use single `GET`). |
| `SYNC_MAX_REQUEST_BODY_SIZE` | `8 MiB` | Max JSON body for metadata requests (the `blobs:fetch` hash list). |

A client should chunk its own hash lists to stay under
`SYNC_MAX_BLOBS_PER_BATCH`, and be ready to split a batch and retry on `413`.

---

## Where it fits in the sync round

The download batch replaces the per-hash `GET` loop in step 2 of the sync round:

```
1. GET  /ops?since=cursor            (loop until hasMore=false)  → remote ops
2. POST /blobs:fetch  { hashes }     for referenced blobs not held locally
                                     → store returned blobs; a hash in `missing`
                                       is simply not (yet) on the server
3. …apply ops locally…
4. POST /blobs:check → POST /blobs:batch   upload new content
5. POST /ops                         with baseCursor=cursor and the new ops
```

Recommended client flow for downloading:

1. From the pulled ops' `blobRefs`, compute the set of hashes not already held
   locally.
2. Split into chunks of ≤ `SYNC_MAX_BLOBS_PER_BATCH` (and keep each chunk's
   expected total bytes comfortably under `SYNC_MAX_BLOB_BATCH_SIZE`; route any
   individually-large blob to single `GET`).
3. For each chunk, `POST /blobs:fetch`, base64-decode each `blobs[i].data`, and
   store it under `blobs[i].hash`.
4. Treat any hash in `missing` as "server doesn't have it yet" — the same
   handling as a `404` from the single `GET`. Do **not** error the sync.
5. On `413`, halve the chunk and retry.

### Suggested client method (TypeScript sketch)

Mirrors the existing `putBlobBatch` / `getBlob` in `src/network/server-http.ts`.
`bytesToBase64` already exists there; `base64ToBytes` is its inverse.

```ts
async getBlobBatch(hashes: string[]): Promise<{
  blobs: Map<string, Uint8Array>;
  missing: string[];
}> {
  const resp = await this.request('downloading your files', {
    url: `${this.vaultBase()}/blobs:fetch`,
    method: 'POST',
    headers: { ...this.authHeader(), 'Content-Type': 'application/json' },
    body: JSON.stringify({ hashes }),
  }, this.blobTimeout);
  if (resp.status !== 200) throw this.statusError(resp.status, 'downloading your files');
  const json = resp.json as {
    blobs: { hash: string; data: string }[];
    missing: string[];
  };
  const blobs = new Map<string, Uint8Array>();
  for (const b of json.blobs) blobs.set(b.hash, base64ToBytes(b.data));
  return { blobs, missing: json.missing };
}
```

The caller chunks `hashes` to ≤ `SYNC_MAX_BLOBS_PER_BATCH` and, on a `413`,
splits the chunk and retries.

---

## Edge-case checklist (for tests)

- Requesting a mix of held and unheld hashes → held come back in `blobs`, the
  rest in `missing`; response is `200`.
- Duplicate hash in the request → the blob appears once in `blobs`.
- Invalid-hex hash → appears in `missing`, response is still `200`.
- Empty `hashes` → `{"blobs": [], "missing": []}`.
- Over `SYNC_MAX_BLOBS_PER_BATCH` hashes → `413`.
- A batch whose combined bytes exceed `SYNC_MAX_BLOB_BATCH_SIZE` → `413`; the
  client falls back to smaller chunks / single `GET`.
- Missing/invalid token → `401`; wrong vault owner → `403`.
