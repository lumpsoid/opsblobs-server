# Vault Sync — Server

An **untrusted, end-to-end-encrypted sync backend** for the Obsidian *Vault Sync* plugin. It is a
small Go service that stores an append-only log of encrypted operations plus encrypted file
blobs, and hands them back to devices in order. It **never decrypts anything and never merges** —
it is a dumb, ordered pipe with the minimum metadata needed to route and sequence data.

- **What it is:** the server half of a client↔server sync protocol. Devices push encrypted
  changes and pull each other's; the server assigns a global order and stores ciphertext.
- **What it is not:** it is not a merge engine, not a file server, and not a trusted store. All
  conflict resolution, encryption, and file semantics live in the client.

---

## Why

The plugin originally synced peer-to-peer. That was replaced with a client↔server model for
reachability (devices are rarely online at the same time; a phone behind CGNAT can't accept
connections) while **keeping the zero-trust property of P2P** — the server operator should learn
as little as a passive network observer.

The design that makes both true:

| # | Decision | Why it matters |
|---|---|---|
| **D1** | **Append-only oplog**, not a mutable state document. Each op gets a monotonic `seq`. | Two devices can append concurrently and never clobber each other. There is **no compare-and-swap** on the log — concurrency is free; the client reconciles logically on the next pull. |
| **D2** | **Content is stored separately, content-addressed.** Ops reference blobs by hash. | Blobs are immutable and deduplicated. A large file synced from two devices is stored once. |
| **D3** | **A single server-assigned `seq` is the sync cursor.** | A device's position is one integer (the highest `seq` it has consumed). No vector clocks at the transport layer — the server linearizes appends, so a scalar suffices. (Causal ordering still lives *inside* the encrypted ops.) |
| **D5** | **Encryption is the client's job.** The server receives ciphertext (AES-256-GCM) under a vault-passphrase-derived key. | The server validates neither plaintext nor that a blob's bytes match its asserted hash. It *can't* — it has no key. |
| **D6** | **Idempotent writes.** Blob `PUT` is keyed by hash; op `POST` carries a `clientOpId`. | A retry after a dropped response never double-writes. |

### Threat model — what the server can and cannot see

**Sees (metadata):** `vaultId`, `deviceId`, `seq`, timestamps, blob byte-sizes, referenced
(blinded) content hashes, and request timing/volume.

**Never sees:** file names or paths, file contents, operation types, or folder structure — all of
it is inside the encrypted `ciphertext` / blob bodies.

**Residual leak & mitigation:** content hashes would let an operator fingerprint known files, so
the client **blinds** them — the blob key is `HMAC-SHA256(blindKey, sha256(plaintext))`, where
`blindKey` is derived from the vault passphrase. Dedup still works (same key → same HMAC across a
vault's devices), but the operator can't map a key back to known plaintext. The server treats the
key as an opaque hex string.

> Because the server can't read anything, **losing the vault passphrase means losing the data.**
> There is no server-side recovery. Back up the passphrase.

---

## Concepts & identifiers

| Term | Meaning |
|---|---|
| **vaultId** | Opaque, client-generated ID (e.g. a UUID) for one logical vault. Configured identically on every device syncing that vault. |
| **deviceId** | Stable per-device ID. Appears on op records for debugging; the authoritative copy is *inside* the ciphertext, so on the wire it may be empty. |
| **seq** | Server-assigned, strictly increasing integer **per vault**, assigned at append time. |
| **cursor** | A device's last-consumed `seq`. Persisted client-side. `0` = "seen nothing". |
| **hash** | Content address of a blob = `HMAC-SHA256(blindKey, sha256Hex(plaintext))` as hex. |
| **clientOpId** | Client-generated unique string per op, for idempotent append. |

---

## The contract (API v1)

- **Transport:** HTTP. **TLS is required in production** — Bearer tokens and ciphertext travel in
  requests. Terminate TLS at a reverse proxy.
- **Versioning:** every path is under `/v1/`. Breaking changes bump to `/v2/`.
- **Auth:** `Authorization: Bearer <token>` on every `/v1/...` request. See
  [Auth & vault ownership](#auth--vault-ownership).
- **Content types:** JSON for metadata endpoints; `application/octet-stream` for blob bodies.
- **Encoding:** all ciphertext/binary fields inside JSON are **base64**.
- **Errors:** non-2xx metadata responses carry a JSON body `{ "error": "<message>" }`.

All sync paths live under `/v1/vaults/{vaultId}/`.

### 1. Pull ops

```
GET /v1/vaults/{vaultId}/ops?since={cursor}&limit={n}
```

Returns ops with `seq > since`, ascending, up to `limit` (server-capped). The client loops with
`since = nextCursor` while `hasMore` is true.

**200**
```json
{
  "ops": [
    {
      "seq": 1043,
      "deviceId": "",
      "ts": 1721300000000,
      "ciphertext": "<base64 AES-GCM of the serialized Operation>",
      "blobRefs": ["<hash>", "<hash>"]
    }
  ],
  "nextCursor": 1043,
  "hasMore": false
}
```

- `blobRefs` lists the content hashes this op depends on, so the client can prefetch. It is
  routing metadata; it reveals no content.
- `ts` is the server's receive time (ms). `nextCursor` equals the last returned `seq`, or `since`
  when the page is empty.

### 2. Append ops

```
POST /v1/vaults/{vaultId}/ops
Content-Type: application/json
```
```json
{
  "baseCursor": 1043,
  "ops": [
    { "clientOpId": "dev-abc:9f2c...", "ciphertext": "<base64>", "blobRefs": ["<hash>"] }
  ]
}
```

- **`baseCursor`** is **advisory and ignored** — append-only never clobbers, so the server always
  accepts (see §9.3 below). It documents the cursor the client merged against.
- Referenced blobs must already exist: if any `blobRefs` hash is absent the **whole batch** is
  rejected with **422** — *upload blobs before ops.*
- **`clientOpId`** makes append idempotent: re-posting an already-appended `clientOpId` returns
  its existing `seq` instead of appending again.

**200**
```json
{
  "assigned": [ { "clientOpId": "dev-abc:9f2c...", "seq": 1044 } ],
  "headCursor": 1044
}
```

| Status | Meaning |
|---|---|
| `200` | Appended (or idempotently matched). |
| `422` | A referenced blob is missing — upload it first, then retry. |
| `413` | More than `SYNC_MAX_OPS_PER_POST` ops in one request. |
| `400` | Malformed body, or an op missing `clientOpId`/`ciphertext`. |

### 3. Check which blobs the server has

```
POST /v1/vaults/{vaultId}/blobs:check
Content-Type: application/json

{ "hashes": ["<hash>", "<hash>", "<hash>"] }
```
**200** → `{ "missing": ["<hash>"] }`

The client uploads only the missing ones. (Non-hex / malformed keys are reported as "missing".)

### 4. Upload a blob (idempotent)

```
PUT /v1/vaults/{vaultId}/blobs/{hash}
Content-Type: application/octet-stream

<encrypted bytes>
```

| Status | Meaning |
|---|---|
| `201` | Created. |
| `200` | Already existed (no-op — idempotent by hash). |
| `413` | Body exceeds `SYNC_MAX_BLOB_SIZE`. |
| `400` | `{hash}` is not a valid hex key. |

The server **cannot** verify the bytes hash to `{hash}` — they're encrypted (D5). The hash is
client-asserted.

### 5. Download a blob

```
GET /v1/vaults/{vaultId}/blobs/{hash}
```
**200** `application/octet-stream` (encrypted bytes) · **404** if absent.

### 6. Batch upload / download (first-sync fast path)

For many small blobs, `POST /blobs:batch` (upload) and `POST /blobs:fetch`
(download) collapse thousands of one-blob round-trips into a handful of JSON
requests (base64 bytes). Single `PUT`/`GET` above stay the right choice for
large blobs. Full request/response shapes, status codes, limits, and a client
implementation sketch: **[docs/blobs-batch-api.md](docs/blobs-batch-api.md)**.

### Health

```
GET /healthz  →  200 "ok"
GET /version  →  200 {"version": "..."}
```

### Client sync round (how the endpoints compose)

```
1. GET /ops?since=cursor      (loop until hasMore=false)   → remote ops
2. GET /blobs/{hash}          for referenced blobs not held locally
3. merge locally              (client-side CRDT + 3-way text merge)  → new ops + content
4. POST /blobs:check → PUT    the new content
5. POST /ops                  with baseCursor=cursor and the new ops
6. cursor = headCursor        (persist)
```

This is a **pull → merge → push** loop. Everything in step 3 is the client's business; the server
only sees steps 1, 2, 4, 5.

---

## Auth & vault ownership

Tokens are **account-scoped**. A person registers an account through the web UI, mints one or more
Bearer tokens from the dashboard, and configures each device with a token. Only the SHA-256 of a
token is stored — the plaintext is shown **once** at creation.

A `vaultId` is **claimed by the first account that touches it**; afterward only that account's
tokens may read or write it. A token from a different account gets **403**. No token at all, or an
unknown token, gets **401**.

Web UI routes: `/register`, `/login`, `/logout`, `/dashboard` (list vaults, create & revoke
tokens).

---

## Stack & storage

- **Go 1.26**, standard-library HTTP (`net/http` method+wildcard routing — no web framework).
- **SQLite** via [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) — **pure Go, no
  CGO**, so it builds to a single static binary. Holds the oplog, accounts, tokens, and blob
  metadata. WAL mode; writes are serialized in-process.
- **Filesystem blob store** — encrypted blob bytes, sharded by hash under a per-vault directory.
- `golang.org/x/crypto/bcrypt` for account passwords.

```
data/
  vault-sync.db                              # oplog, accounts, tokens, blob metadata
  blobs/<sha256(vaultId)>/<ab>/<cd>/<hash>   # encrypted blob bytes
```

Package layout: `cmd/server` (entrypoint), `internal/config`, `internal/store` (SQLite + blobs),
`internal/httpapi` (the contract above), `internal/web` (account UI).

---

## Quick start

```sh
go build -o vsync-server ./cmd/server
SYNC_DATA_DIR=./data SYNC_ADDR=:8080 ./vsync-server
```

A plain build like the one above reports its version as `dev` (from `GET /version` and the
startup log). To stamp a real version, build with:

```sh
go build -trimpath -ldflags="-s -w -X main.version=$(git describe --tags --always --dirty)" \
  -o vsync-server ./cmd/server
```

Or use [`scripts/build.sh`](scripts/build.sh), which runs the same command (honoring `GOOS`/
`GOARCH` for cross-compiling) and writes the binary plus a `.sha256` checksum to `dist/`.

Open <http://localhost:8080>, register, and create an API token. Configure the plugin with the
server URL, your `vaultId`, the token, and your vault passphrase.

Docker (static distroless image), via the provided [`docker-compose.yml`](docker-compose.yml):

```sh
docker compose up -d
```

This binds the server to `127.0.0.1:8080` only, sets `SYNC_COOKIE_SECURE=true` and
`SYNC_ALLOW_REGISTRATION=false` by default, and runs a healthcheck (the image is distroless, so
the healthcheck execs the binary's own `healthcheck` subcommand rather than `curl`/`wget`, neither
of which exist in the image). Flip `SYNC_ALLOW_REGISTRATION` to `true` in `docker-compose.yml` long
enough to register your account, then back to `false`.

A plain `docker build`/`docker run` also works if you'd rather not use Compose:

```sh
docker build -t vault-sync-server .
docker run -p 127.0.0.1:8080:8080 -v vault-sync-data:/data vault-sync-server
```

Prefer running without Docker? [`docs/vault-sync.service`](docs/vault-sync.service) is a
systemd unit example that runs the binary as an unprivileged, dynamically-allocated user with its
data directory managed by systemd. [`scripts/install.sh`](scripts/install.sh) automates upgrading
that deployment: it atomically replaces `/usr/local/bin/vsync-server`, restarts the unit, polls the
binary's own `healthcheck` subcommand, and rolls back to the previous binary if the new one doesn't
come up healthy. To upgrade a remote host over SSH from your dev machine — the bare-metal
equivalent of `podman save | ssh host podman load` — use
[`scripts/deploy-remote.sh`](scripts/deploy-remote.sh):

```sh
./scripts/deploy-remote.sh admin@vault.example.com          # defaults to linux/amd64
./scripts/deploy-remote.sh admin@vault.example.com linux/arm64
```

It cross-compiles locally, ships the binary and `install.sh` itself to the remote host, runs
`install.sh` there via `ssh`/`sudo` (so the same rollback behavior applies), and finishes by
fetching `GET /version` over the remote's loopback to confirm the new build is actually live.

> **Behind HTTPS:** the server itself only speaks plain HTTP. Put it behind a TLS-terminating
> reverse proxy — [`docs/deploy-caddy-example.md`](docs/deploy-caddy-example.md) is a complete
> Caddy config that terminates TLS, proxies to the loopback port above, and covers when it's safe
> to set `SYNC_TRUST_PROXY_HEADERS=true`.

### Configuration (environment variables)

| Variable | Default | Meaning |
|---|---|---|
| `SYNC_ADDR` | `:8080` | Listen address. |
| `SYNC_DATA_DIR` | `./data` | Root for the DB + blob store. |
| `SYNC_DB_PATH` | `$SYNC_DATA_DIR/vault-sync.db` | Override the SQLite path. |
| `SYNC_BLOB_DIR` | `$SYNC_DATA_DIR/blobs` | Override the blob directory. |
| `SYNC_MAX_BLOB_SIZE` | `104857600` (100 MiB) | Max bytes per blob upload. |
| `SYNC_MAX_OPS_PER_POST` | `1000` | Max ops per `POST /ops`. |
| `SYNC_DEFAULT_PULL_LIMIT` | `500` | Default `GET /ops?limit=`. |
| `SYNC_MAX_PULL_LIMIT` | `2000` | Cap on `GET /ops?limit=`. |
| `SYNC_SESSION_TTL_HOURS` | `720` (30 days) | Web-UI login cookie lifetime. |
| `SYNC_COOKIE_SECURE` | `false` | Mark the session cookie `Secure` (set `true` behind HTTPS). |
| `SYNC_ALLOW_REGISTRATION` | `true` | Allow new accounts. Set `false` after creating yours to lock the server down. |
| `SYNC_LOGIN_MAX_ATTEMPTS` | `10` | Failed `POST /login` attempts allowed per username (and, independently, per client IP) inside `SYNC_LOGIN_WINDOW_MINUTES` before a `429`. |
| `SYNC_LOGIN_WINDOW_MINUTES` | `5` | Window for `SYNC_LOGIN_MAX_ATTEMPTS`. |
| `SYNC_REGISTER_MAX_ATTEMPTS` | `20` | Failed `POST /register` attempts allowed per client IP inside `SYNC_REGISTER_WINDOW_MINUTES` before a `429`. |
| `SYNC_REGISTER_WINDOW_MINUTES` | `60` | Window for `SYNC_REGISTER_MAX_ATTEMPTS`. |
| `SYNC_TRUST_PROXY_HEADERS` | `false` | When `true`, the login/register throttles key the client IP from the first `X-Forwarded-For` entry instead of the raw socket address. Only set this if your reverse proxy (Caddy/nginx/Traefik) connects directly to this server and sets that header itself — otherwise a raw internet client can spoof it to frame another IP or dodge the per-IP limit entirely. |

---

## Backup & restore

The database and the blob directory are two independent stores; back each up separately.

**Database.** `server backup -out <path>` writes a consistent snapshot of the live SQLite
database via `VACUUM INTO`, safe to run while the server keeps serving requests. A naive `cp` of
the on-disk file while it's being written risks an inconsistent snapshot — the `-wal`/`-shm` files
need to be captured consistently with the main file, which `VACUUM INTO` handles for you.

```sh
vsync-server backup -out /backups/vault-sync-$(date +%F).db
```

**Blobs.** Blobs are immutable-once-written and content-addressed, so a plain filesystem copy is
safe to run concurrently with the server — no special tooling needed:

```sh
tar czf /backups/blobs-$(date +%F).tar.gz -C "$SYNC_DATA_DIR" blobs
```

**Cron example** (daily at 03:00, pruning backups older than 30 days):

```
0 3 * * * /usr/local/bin/vsync-server backup -out /backups/vault-sync-$(date +\%F).db && \
          tar czf /backups/blobs-$(date +\%F).tar.gz -C /var/lib/vault-sync blobs && \
          find /backups -mtime +30 -delete
```

**Restore.**

1. Stop the server.
2. Replace `SYNC_DB_PATH` with the backed-up database file, and `SYNC_BLOB_DIR` with the restored
   blob directory.
3. Restart.

A DB backup taken at time T and a blob-directory snapshot taken at a slightly different T' can, in
principle, disagree: a restored op might reference a blob hash the restored blob directory doesn't
have yet, or vice versa. An extra, unreferenced blob file is harmless. A missing blob referenced by
a restored op surfaces to the client as a failed pull of that one blob — an inherent property of
backing up two independent stores, not a bug.

Since blobs are retained forever (see "Disk usage & monitoring" below), backup storage for the
blob directory grows right along with it — plan backup retention/capacity accordingly.

---

## Export/import

`backup` (above) is for disaster recovery on the *same* box: a hot database snapshot, with the
blob directory backed up separately by the operator. **Export/import** is a different job — moving
or migrating a *whole instance* to another machine or deployment style (Docker → bare-metal
systemd, handing an instance to a different operator, standing up a throwaway copy for
support/debugging) — bundled into one portable archive so there's nothing to manually stitch back
together.

```sh
vsync-server export -out /path/to/vault-sync-export.tar
vsync-server import -in /path/to/vault-sync-export.tar
```

`export` takes a consistent `VACUUM INTO` snapshot of the database (the same mechanism as
`backup`), tars it together with every file under the blob directory, and adds a `manifest.json`
(schema version, exporting server's version, export time, blob count). No compression is applied —
blobs are encrypted ciphertext and don't compress meaningfully.

`import` extracts the archive into this instance's configured `SYNC_DB_PATH`/`SYNC_BLOB_DIR`,
validating the manifest and running `PRAGMA integrity_check` on the extracted database *before*
moving anything into place, so a bad archive never leaves a half-imported instance behind.

**`import` targets a fresh instance only.** It refuses to run — touching nothing — if the data
directory already holds a database or blob files, unless `-force` is passed:

```sh
vsync-server import -in vault-sync-export.tar
# import: data directory is not empty (use -force to overwrite)
vsync-server import -in vault-sync-export.tar -force
```

`import` does **not** merge two instances' data. Importing into an instance that already has its
own vaults/ops/blobs (with `-force`) overwrites that data rather than combining it — reconciling
independently-operated instances (id collisions, overlapping vaults, conflicting op sequences) is
out of scope.

---

## Resolved v1 decisions

The protocol spec left several questions open for the server build; v1 resolves them as:

- **Hash blinding** — decided client-side (HMAC-blinded, above). The server treats the blob key as
  an opaque hex string and only validates its shape.
- **Token / auth issuance** — account system with dashboard-minted Bearer tokens (this repo).
- **Stale-writer policy** — **always accept.** `baseCursor` is advisory; append-only + client
  merge makes a stale writer safe, so the server never `409`s.
- **Checkpoints** — **deferred to v2.** v1 is log-only (a fresh device replays the whole log).
- **Blob GC** — **retain-all in v1** (GC is checkpoint-driven, and there are no checkpoints yet).
  Deleting a vault cascades its ops and blob-metadata rows.
- **Limits** — enforced via the config vars above.

---

## Development

```sh
go test ./...     # store + HTTP contract + web-UI flow tests
go vet ./...
gofmt -l .
```

- **Contract tests** (`internal/httpapi`) exercise the wire behavior end to end against a real
  store: idempotent append, `422`-on-missing-blob, pull pagination, cross-device blob dedup, vault
  isolation (403), auth (401), and limits (413).
- **Web-UI tests** (`internal/web`) drive register → mint token → the token authenticates →
  plaintext isn't leaked on reload, plus wrong-password and registration-disabled.

## Not in v1

Checkpoints/snapshots, server-side blob GC, multi-node deployment, and account recovery / token
rotation beyond create-and-revoke.

## Disk usage & monitoring

Blob storage only grows in v1 — see "Blob GC" above. There is no automatic cleanup, so plan disk
capacity for `SYNC_DATA_DIR` up front, sized to your expected vault sizes times the number of
vaults you host, and revisit as vaults grow. Alert on disk-free-space for the `SYNC_DATA_DIR`
mount using whatever monitoring stack you already run — a `node_exporter` disk-space alert on
that mount is sufficient; no new code or endpoint is needed for this. Backup storage (see
"Backup & restore" above) grows proportionally to the same data, so factor it into the same
capacity plan.

## License

[GNU AGPL-3.0](LICENSE) — see the `LICENSE` file for the full text.
