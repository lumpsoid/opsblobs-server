# Preflight API — client integration reference

This document specifies the **preflight** endpoint so a client can implement the
"Test connection" (and "Unlock & verify" fingerprint) settings check without
reading the server source:

- `GET /v1/vaults/{vaultId}/preflight` — a **read-only, side-effect-free** probe
  of server URL + token + vault access, optionally returning the vault's
  key-check record so the client can classify the passphrase in one round-trip.

It is the one sync endpoint that **never mutates**. In particular it does **not
claim the vault**: unlike every other endpoint (`ops`, `blobs:*`, `blobs/{hash}`),
which claim an unclaimed `vaultId` for the token's account on first touch,
preflight only reads the ownership verdict. A user can press "Test connection"
any number of times, with any account, without staking a claim.

Handler source: `internal/httpapi/api.go` (`handlePreflight`).

---

## Common conventions

- **Base path:** all sync paths live under `/v1/vaults/{vaultId}/`. `vaultId` is
  the client-controlled opaque vault id.
- **Auth:** the request needs `Authorization: Bearer <token>`.
- **Response type:** `application/json`. Every error body is `{"error": "<message>"}`.
- **No claim:** the endpoint reads ownership; it never writes. An unclaimed vault
  stays unclaimed after a preflight.

---

## Request

```
GET /v1/vaults/{vaultId}/preflight[?keyCheck=<hash>]
Authorization: Bearer <token>
```

- `keyCheck` (query, optional) — the hex hash of the **key-check blob** for this
  vault. The server can't know which of a vault's blobs is the key-check record
  (its key is derived client-side, from the blind sub-key), so the client names
  it. When present, the server returns that blob's bytes if the owned vault holds
  it. Same hex shape as any blob key (`[0-9a-f]{8,128}`). Omit it to run an
  access-only probe.

## Response — `200 OK`

```json
{
  "claimed": true,
  "keyCheck": "<base64>"
}
```

- `claimed` — `true` when the vault is already owned by **this** account;
  `false` when the vault is unclaimed (a first real sync from this account would
  claim it). A `403` (below) is the third case: owned by *another* account.
- `keyCheck` — base64 of the key-check blob's bytes when `?keyCheck=<hash>` was
  passed **and** the owned vault holds that blob; otherwise `null`. It is `null`
  for an unclaimed vault, an unrequested key-check, or a hash the vault doesn't
  hold. The bytes are the opaque encrypted record the client stamped; the server
  never interprets them.

A reachable `200` with no `403` is the full "server URL + token + vault" check.
The client maps `keyCheck` to its passphrase verdict:

| `keyCheck` | Client meaning |
| --- | --- |
| base64 record that this device's key verifies | **match** — passphrase agrees with the vault. |
| base64 record that this device's key **fails** to verify | **mismatch** — wrong passphrase (or salt); do not sync. |
| `null` | **unstamped** — the vault has no key-check yet; this device establishes it on first sync. |

## Errors

| Status | When |
| --- | --- |
| `401 Unauthorized` | Missing/malformed `Authorization` header, or invalid token. |
| `403 Forbidden` | The vault is owned by another account. |
| `400 Bad Request` | `?keyCheck=` is present but not a valid hex hash (`"invalid keyCheck hash"`). |

A key-check blob larger than a plausible record (server cap ~64 KiB) is treated
as "not a key-check": the response is `200` with `keyCheck: null` rather than
inlining a large blob. Fetch large blobs via the streaming `GET /blobs/{hash}`.

---

## Where it fits — the "Test connection" flow

The client's settings preflight (mirrors `preflight()` in
`src/network/server-sync.ts`) collapses to a single request:

```
GET /preflight?keyCheck=<keyCheckBlobKey>
  → 401            → "Check the token."
  → 403            → "This vault belongs to another account."
  → 200 keyCheck=match     → "Connected — passphrase matches this vault."
  → 200 keyCheck=mismatch  → "Passphrases don't match — fix before syncing."
  → 200 keyCheck=null      → "Connected — vault is empty; this device will
                              establish the key on first sync."
```

### Suggested client method (TypeScript sketch)

Add to the `ServerApi` transport alongside `checkBlobs` / `getBlob` in
`src/network/server-http.ts`:

```ts
async preflight(keyCheckKey: string): Promise<{ claimed: boolean; keyCheck: Uint8Array | null }> {
  const q = keyCheckKey ? `?keyCheck=${encodeURIComponent(keyCheckKey)}` : '';
  const resp = await this.request('checking the server', {
    url: `${this.vaultBase()}/preflight${q}`,
    method: 'GET',
    headers: this.authHeader(),
  }, this.metaTimeout);
  if (resp.status !== 200) throw this.statusError(resp.status, 'checking the server');
  const json = resp.json as { claimed: boolean; keyCheck: string | null };
  return { claimed: json.claimed, keyCheck: json.keyCheck ? base64ToBytes(json.keyCheck) : null };
}
```

This replaces the previous two-call preflight (`checkBlobs([])` +
`getBlob(keyCheckBlobKey)`) with one round-trip **and** fixes the side effect:
`checkBlobs` ran through the claiming access path, so the old "Test connection"
would claim an unclaimed vault; `preflight` never does.

---

## Edge-case checklist (for tests)

- Missing/invalid token → `401`.
- Preflight an unclaimed vault → `200 {claimed:false, keyCheck:null}`, and the
  vault is **still unclaimed** afterwards (another account can claim it).
- Vault owned by another account → `403`.
- Owned vault, no `?keyCheck=` → `200 {claimed:true, keyCheck:null}`.
- Owned vault, `?keyCheck=<held hash>` → `200` with that blob's base64 bytes.
- Owned vault, `?keyCheck=<absent hash>` → `200 {…, keyCheck:null}`.
- `?keyCheck=<not hex>` → `400`.
