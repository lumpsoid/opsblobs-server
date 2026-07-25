# Ops batch API — client integration reference

This document specifies the two **ops** endpoints so a client can implement the
calls without reading the server source. Ops are the operation log — the ordered,
server-sequenced record of vault changes; each op carries opaque ciphertext and
zero or more blob references:

- `POST /v1/vaults/{vaultId}/ops` — **append** many ops in one request.
- `GET  /v1/vaults/{vaultId}/ops` — **pull** many ops in one request.

Unlike blobs (which also have a single-item `PUT`/`GET /blobs/{hash}`), ops have
**no single-op endpoint** — both directions are inherently batched. `POST /ops`
takes an array and `GET /ops` returns a page, so one round-trip already moves
many ops. A client chunks its own op list to stay under the per-request caps
below.

Handler source: `internal/httpapi/api.go` (`handleAppendOps`, `handlePullOps`).

---

## Common conventions

- **Base path:** all sync paths live under `/v1/vaults/{vaultId}/`. `vaultId` is
  the client-controlled opaque vault id.
- **Auth:** every request needs `Authorization: Bearer <token>`.
- **Content types:** request and response bodies are `application/json`.
- **Ciphertext on the wire:** an op's `ciphertext` is an opaque string (the
  client's base64 of the encrypted op) in the `ciphertext` field. The server
  stores it verbatim and never decrypts it.
- **Blob references:** an op's `blobRefs` is a list of blob hashes (hex, the same
  content-addressed key used by the blob endpoints). Every referenced blob must
  already be uploaded before the op is appended (see `422` below).
- **Cursor:** `seq` is the server-assigned, per-vault monotonic sequence number.
  The vault's `headCursor` is the highest `seq` assigned so far. Pull is driven
  by a `since` cursor; a client persists the last cursor it has fully applied.

### Shared error responses (both endpoints)

Every error body is JSON: `{"error": "<message>"}`.

| Status | When |
| --- | --- |
| `401 Unauthorized` | Missing/malformed `Authorization` header, or invalid token. |
| `403 Forbidden` | The vault is owned by another account. |

---

## Upload — `POST /v1/vaults/{vaultId}/ops`

Appends many ops in one request, assigning each a monotonic `seq`. **Idempotent
by `clientOpId`**, so the whole batch can be safely retried.

### Request

```
POST /v1/vaults/{vaultId}/ops
Authorization: Bearer <token>
Content-Type: application/json
```

```json
{
  "baseCursor": 0,
  "ops": [
    { "clientOpId": "device-a:1", "ciphertext": "<base64>", "blobRefs": [] },
    { "clientOpId": "device-a:2", "ciphertext": "<base64>", "blobRefs": [ "aaaaaaaa…64hex" ] }
  ]
}
```

- `baseCursor` — the cursor the client believes the vault head is at. It is
  **advisory only in v1**: the log is append-only and never clobbers, so the
  server always accepts. Send the last `headCursor`/`nextCursor` you observed.
- `ops[i].clientOpId` — a client-chosen unique id for the op (**required**,
  non-empty). It is the idempotency key: re-posting an op with a `clientOpId`
  the vault already holds returns that op's **prior `seq`** and appends nothing.
- `ops[i].ciphertext` — the opaque encrypted op bytes (**required**, non-empty).
- `ops[i].blobRefs` — hashes of blobs this op references. Optional; omit or send
  `[]` for none. **Every referenced blob must already be stored** (upload blobs
  first, e.g. via `blobs:batch`), or the whole batch is rejected — see `422`.

### Response — `200 OK`

```json
{
  "assigned": [
    { "clientOpId": "device-a:1", "seq": 1 },
    { "clientOpId": "device-a:2", "seq": 2 }
  ],
  "headCursor": 2
}
```

- `assigned` — one entry **per op in the request, in request order**. `seq` is
  the sequence number the op holds: a freshly-appended op gets the next number;
  a `clientOpId` replay reports its existing `seq`.
- `headCursor` — the vault's head (highest `seq`) after the batch. Persist it as
  your next `baseCursor` / pull `since`.
- An empty `ops` request is a no-op `200` with `assigned: []` and the unchanged
  `headCursor`.

### Errors specific to this endpoint

| Status | When |
| --- | --- |
| `413 Request Entity Too Large` | More than `SYNC_MAX_OPS_PER_POST` ops in one request (`"too many ops in one request (max N)"`). |
| `422 Unprocessable Entity` | An op references a blob the vault does not hold (`"referenced blob not present: <hash>"`). Upload the blob first, then retry. |
| `400 Bad Request` | Body is not valid JSON **or exceeds `SYNC_MAX_REQUEST_BODY_SIZE`** (both surface as `"invalid JSON body"`), or an op is missing `clientOpId` or `ciphertext` (`"each op needs clientOpId and ciphertext"`). |

> Note the asymmetry with `blobs:batch`: on ops, an over-size **body** is a
> `400` (`"invalid JSON body"`), whereas too many **ops** is a `413`. The blob
> endpoint reports an over-size body as `413`. Chunk by op count *and* keep each
> request's JSON comfortably under `SYNC_MAX_REQUEST_BODY_SIZE`.

---

## Download — `GET /v1/vaults/{vaultId}/ops`

Returns one page of ops with `seq` greater than a cursor, in `seq` order. Loop
until `hasMore` is `false` to drain the log.

### Request

```
GET /v1/vaults/{vaultId}/ops?since=<cursor>&limit=<n>
Authorization: Bearer <token>
```

- `since` — **exclusive** lower-bound cursor: the server returns ops with
  `seq > since`. Start a full sync at `since=0`; thereafter pass the previous
  response's `nextCursor`. A negative value is floored to `0`.
- `limit` — max ops to return. Omitted or non-positive → `SYNC_DEFAULT_PULL_LIMIT`;
  a value above `SYNC_MAX_PULL_LIMIT` is clamped down to it.

### Response — `200 OK`

```json
{
  "ops": [
    { "seq": 1, "deviceId": "", "ts": 1737800000000, "ciphertext": "<base64>", "blobRefs": [] },
    { "seq": 2, "deviceId": "", "ts": 1737800000001, "ciphertext": "<base64>", "blobRefs": [ "aaaaaaaa…64hex" ] }
  ],
  "nextCursor": 2,
  "hasMore": false
}
```

- `ops` — the page, ascending by `seq` (at most `limit` entries). Each carries
  its `seq`, a server-stored `deviceId` (may be empty), a server-assigned `ts`
  (append time, epoch milliseconds), the opaque `ciphertext`, and its `blobRefs`.
- `nextCursor` — the `seq` of the **last** op in this page (equals `since` when
  the page is empty). Pass it as the next request's `since`.
- `hasMore` — `true` when more ops exist beyond this page; keep pulling. `false`
  means you have reached the head.
- `ops` is always present (never `null`); it is empty once you are caught up.

This endpoint has no batch-specific error beyond the shared `401`/`403`.

---

## Limits (server config)

Defaults; overridable via environment variables on the server.

| Env var | Default | Meaning |
| --- | --- | --- |
| `SYNC_MAX_OPS_PER_POST` | `1000` | Max ops in one `POST /ops` request (over → `413`). |
| `SYNC_MAX_REQUEST_BODY_SIZE` | `8 MiB` | Max JSON body for `POST /ops` (over → `400`). |
| `SYNC_DEFAULT_PULL_LIMIT` | `500` | Page size used when `GET /ops` omits `?limit=`. |
| `SYNC_MAX_PULL_LIMIT` | `2000` | Hard cap on `GET /ops?limit=` (higher values clamp down). |

A client should chunk its own op list to stay under `SYNC_MAX_OPS_PER_POST` and
keep each request's encoded JSON under `SYNC_MAX_REQUEST_BODY_SIZE`.

---

## Where it fits in the sync round

Ops bracket the round — pull remote ops first, push local ops last:

```
1. GET  /ops?since=cursor            (loop until hasMore=false)  → remote ops
2. POST /blobs:fetch  { hashes }     for referenced blobs not held locally
3. …apply ops locally…
4. POST /blobs:check → POST /blobs:batch   upload new content
5. POST /ops         with baseCursor=cursor and the new ops        → assigned seqs
```

Recommended client flow for each direction:

**Pulling (step 1).** Start from your persisted cursor. `GET /ops?since=cursor`,
apply the returned `ops`, set `cursor = nextCursor`, and repeat while
`hasMore` is `true`. Before applying an op, ensure its `blobRefs` are held
locally (fetch missing ones via `blobs:fetch`).

**Appending (step 5).** Upload any new blobs first (else the append `422`s).
Split your pending ops into chunks of ≤ `SYNC_MAX_OPS_PER_POST` and
`POST /ops` each chunk with `baseCursor` = your current cursor. Because append
is idempotent by `clientOpId`, a timed-out chunk is safe to resend. Advance your
cursor to the response's `headCursor`.

### Suggested client method (TypeScript sketch)

Mirrors the existing `appendOps` / `pullOps` in `src/network/server-http.ts`.

```ts
async appendOps(baseCursor: number, ops: AppendOp[]): Promise<AppendResult> {
  const resp = await this.request('uploading your changes', {
    url: `${this.vaultBase()}/ops`,
    method: 'POST',
    headers: { ...this.authHeader(), 'Content-Type': 'application/json' },
    body: JSON.stringify({ baseCursor, ops }),
  });
  if (resp.status !== 200) throw this.statusError(resp.status, 'uploading your changes');
  return resp.json as AppendResult;   // { assigned: {clientOpId, seq}[], headCursor }
}

async pullOps(since: number, limit: number): Promise<PullOpsResult> {
  const resp = await this.request('downloading changes', {
    url: `${this.vaultBase()}/ops?since=${since}&limit=${limit}`,
    method: 'GET',
    headers: this.authHeader(),
  });
  if (resp.status !== 200) throw this.statusError(resp.status, 'downloading changes');
  return resp.json as PullOpsResult;  // { ops: OpRecord[], nextCursor, hasMore }
}
```

The caller chunks `ops` to ≤ `SYNC_MAX_OPS_PER_POST` before `appendOps`, and
loops `pullOps` until `hasMore` is `false`.

---

## Edge-case checklist (for tests)

- Append then pull the same ops → each op comes back once, ascending by `seq`;
  `headCursor` equals the last `seq`.
- Re-post a batch with the same `clientOpId`s → `assigned` reports the **prior**
  `seq`s, no new ops are appended, `headCursor` is unchanged (idempotent replay).
- Append an op whose `blobRefs` names an un-uploaded blob → `422`; the **whole**
  batch is rejected (upload the blob, then retry).
- Op missing `clientOpId` or `ciphertext` → `400`.
- Empty `ops` → `200` with `assigned: []` and the current `headCursor`.
- Over `SYNC_MAX_OPS_PER_POST` ops → `413`; a body over `SYNC_MAX_REQUEST_BODY_SIZE`
  → `400`. The client falls back to smaller chunks.
- Pull with `since` at the head → `200` with `ops: []`, `hasMore: false`,
  `nextCursor == since`.
- Pull a vault with more than `limit` ops → first page has `limit` ops,
  `hasMore: true`, `nextCursor` = last returned `seq`; pass it as the next `since`.
- Missing/invalid token → `401`; wrong vault owner → `403`.
```
