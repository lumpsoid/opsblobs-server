# Business-Logic-Placement Audit & Refactor Spec

> **Status:** ALL FINDINGS APPLIED (F1–F8 done). Each finding below is kept for
> the record with its original analysis plus an "Outcome (applied)" note. Each is
> self-contained: it states the violated rule, shows the current code, explains
> *why* it violates the contract, and gives the target shape plus acceptance
> criteria.
>
> **Source of truth:** the "Business Logic Placement" architectural contract
> (layered domain → application/use-cases → infrastructure → bridge/UI, with a
> functional-core / imperative-shell loop; **dependencies point inward only**).
> Section numbers below (e.g. §2, §5, §4.5) refer to that contract.

## Reviewer's one-paragraph summary

The code is clean and well-documented, but **there is no domain layer**. Every
business decision currently lives in either the shells (`internal/httpapi`,
`internal/web`) or the infrastructure (`internal/store`), and both shells depend
on a single **concrete, fat** `*store.Store`. There are no value objects, no
entities-with-methods, no policy objects, and no ports/interfaces. Decisions
have leaked outward in both directions. The refactor introduces an
`internal/domain` package, narrow capability-named ports, and moves each rule to
the smallest sufficient level of the placement ladder (§2).

## Vocabulary recap (from the contract)

- **Plumbing** = sequencing, fetching, retrying, DTO mapping, dispatching,
  branching on I/O outcomes. Lives in shells / controllers / use cases.
- **Decision** = anything the business could change its mind about: limits,
  costs, thresholds, eligibility, state transitions, validity. Lives in the
  **domain**, next to the data it governs, with a name.
- **Placement ladder (§2):** put each rule at the smallest level with enough
  data to decide.
  1. Rule about **one value** → newtype / value object with a smart
     constructor (*parse, don't validate*).
  2. Rule about **one entity's own fields** → method on that entity (no public
     setters).
  3. Rule **spanning several entities, still pure** → domain service / policy
     object with named, injected config.
  4. Rule **needing fetched data** → a use case orchestrates: fetch via ports,
     then call DOWN into levels 1–3 for the verdict, then persist. The use-case
     body contains **zero** business decisions.
- Mantra: **"Fetching never decides. Deciding never fetches."**
- Self-check (§4.5): a rule is placed right when it is testable with plain
  values — no mocks, no DB, no framework. If testing it needs a repository
  mock, it is in the wrong layer.

## Current file map

| Package | Contract role | Notes |
|---|---|---|
| `cmd/server/main.go` | composition root | fine |
| `internal/config/config.go` | injected config | fine — thresholds are named + injected |
| `internal/httpapi/api.go` | bridge / controller (shell) | contains business `if`s |
| `internal/web/web.go` | bridge / UI (shell) | mostly fine; cosmetics correct |
| `internal/store/*.go` | infrastructure | holds most decisions, mixed with I/O |
| `internal/domain/` | **domain** | **does not exist yet — create it** |

## Recommended execution order

1. **F1** — create `internal/domain` and narrow ports. Nothing else has a home
   until this exists.
2. **F2, F3, F5** — extract value objects (`Username`/`Password`, `PullWindow`,
   `BlobHash`). Each unlocks a "test with plain values" suite.
3. **F6, F7** — move `Session.IsExpired` and the vault-ownership verdict once
   ports exist.
4. **F4, F8** — sweep magic numbers into config / named constants; fix the
   error-handling nits.

After F1–F3 the §4.5 litmus test passes: raising the password minimum, the pull
cap, or the batch limit each becomes a one-file, one-line change.

---

## F1 — No domain layer; shells depend on a concrete, fat `*store.Store`

**Status: DONE** (see "Outcome" at the end of this finding).

**Severity:** highest. **Violates:** §5 (narrow ports), inward-only dependency
rule, §4.5 (testability).

### Current state

- `internal/httpapi/api.go:21` — `API.Store *store.Store`
- `internal/web/web.go:26` — `Web.Store *store.Store`

Both shells hold the **concrete** SQLite-backed type, not an abstract port.
`store.Store` is a single catch-all bundling every external call the whole app
makes: accounts (`CreateUser`, `Authenticate`), sessions (`CreateSession`,
`UserForSession`, `DeleteSession`), API tokens (`CreateAPIToken`,
`ListAPITokens`, `DeleteAPIToken`, `AuthenticateToken`), blobs (`WriteBlob`,
`ReadBlob`, `CheckBlobs`), oplog (`PullOps`, `AppendOps`), and vault ownership
(`EnsureVaultAccess`, `ListVaults`).

### Why this is a violation

- **Dependencies point outward.** Shells depend on a concrete infrastructure
  type, so the arrow runs shell → SQLite. The contract requires dependencies to
  point **inward only** (toward the domain / abstract ports).
- **Fat repository (§5).** One interface bundling every capability "grows
  without bound; every variant must implement all of it." A bare
  `<Feature>Repository`-style catch-all is explicitly named as the anti-pattern.
- **No cheap variants.** There is no in-memory/fake implementation, so the
  existing `*_test.go` files must stand up a real SQLite DB to test anything —
  which is exactly the §4.5 failure mode.

### Target shape

Create `internal/domain` (pure: value objects, entities, policies, port
interfaces, typed errors — no `database/sql`, no `net/http`). Define **narrow,
capability-named ports** and have each shell depend only on the ports it uses.

Suggested ports (names describe the one capability, per §5 "name ports for what
they do"):

```go
// internal/domain/ports.go  (illustrative)
type OpLogReader interface {
    PullOps(ctx context.Context, vaultID string, w PullWindow) (PullResult, error)
}
type OpLogAppender interface {
    AppendOps(ctx context.Context, vaultID string, ops []AppendInput) ([]Assigned, int64, error)
}
type BlobStore interface {
    WriteBlob(ctx context.Context, vaultID string, h BlobHash, data []byte) (created bool, err error)
    ReadBlob(ctx context.Context, vaultID string, h BlobHash) ([]byte, error)
    CheckBlobs(ctx context.Context, vaultID string, hs []BlobHash) ([]BlobHash, error)
}
type VaultAccess interface {
    EnsureVaultAccess(ctx context.Context, vaultID string, userID int64) error
}
type TokenAuthenticator interface {
    AuthenticateToken(ctx context.Context, plaintext string) (*User, error)
}
// ...AccountRegistrar, SessionStore, TokenAdmin, VaultLister for the web shell.
```

- `httpapi.API` depends on: `OpLogReader`, `OpLogAppender`, `BlobStore`,
  `VaultAccess`, `TokenAuthenticator`.
- `web.Web` depends on: `AccountRegistrar`, `SessionStore`, `TokenAdmin`,
  `VaultLister`.
- `store.Store` stays as one struct but **implements** these interfaces; the
  composition root (`cmd/server/main.go`) wires the concrete store into each
  shell's port fields. (The struct satisfying many small interfaces is fine —
  the point is that *callers* only see the narrow port.)

> Note: the port method signatures above already reference `PullWindow`,
> `BlobHash`, etc. from F3/F5. If you do F1 strictly first, start with ports that
> mirror today's primitive signatures, then tighten them as F2/F3/F5 land — or
> do F1 together with F3/F5 so the ports are born with the right types.

### Acceptance criteria

- `httpapi` and `web` no longer import a concrete store field; they hold
  interface-typed dependencies declared in `internal/domain`.
- No `database/sql` or `net/http` import appears in `internal/domain`.
- An in-memory fake implementing (say) `BlobStore` can be written in < 30 lines
  and used in a test with no SQLite.

### Outcome (applied)

- New package `internal/domain`:
  - `domain.go` — the shared business types (`User`, `APIToken`, `VaultInfo`,
    `StoredOp`, `AppendInput`, `Assigned`), moved out of `store`.
  - `errors.go` — the cross-boundary errors, moved out of `store`.
  - `ports.go` — ten narrow, capability-named ports: `TokenAuthenticator`,
    `VaultAccess`, `OpLogReader`, `OpLogAppender`, `BlobStore`,
    `AccountRegistrar`, `PasswordAuthenticator`, `SessionStore`, `TokenAdmin`,
    `VaultLister`.
- `store` re-exports the moved types/errors as **aliases** (`store.go`) so its
  many method signatures compile unchanged; `domain` is the canonical home. A
  compile-time assertion block in `store.go` proves `*Store` implements every
  port (fails to build on signature drift).
- `httpapi.API` now holds `Auth`/`Vaults`/`OpsR`/`OpsW`/`Blobs` port fields
  instead of `Store *store.Store`.
- `web.Web` now holds unexported port fields, populated via a new `web.Deps`
  struct passed to `web.New` (constructor lists each capability, §5).
- `cmd/server/main.go` wires the single `st` into each port field at the
  composition root. Tests updated to the same wiring.
- `go build ./...`, `go vet ./...`, and `go test ./...` all pass.

**Residual (intentional, resolved by F5):** `internal/httpapi` still imports
`store` for the one symbol `store.ValidHash` (blob-hash validation). F5 turns
that into a `domain.BlobHash` value object; when it lands, drop the `store`
import from `httpapi` entirely so the shell depends on `domain` only.

**Deferred to F2–F7 (as planned):** the ports currently mirror today's
primitive signatures (`string` hashes, raw `since`/`limit` ints, plain
`username`/`password` strings). F3 tightens `OpLogReader.PullOps` toward a
`PullWindow`, F5 tightens the blob ports toward `BlobHash`, and F2 introduces
`Username`/`Password` value objects at the account ports.

---

## F2 — Password & username policy inside a persistence method

**Status: DONE** (see "Outcome" at the end of this finding).

**Severity:** high. **Violates:** §2 ladder L1 (rule about one value),
"deciding never fetches", §3 (name every rule), §4.5 (testability).

### Current state

`internal/store/accounts.go:32-54` — `CreateUser`:

```go
username = strings.TrimSpace(username)
if username == "" || len(password) < 8 {
    return nil, errors.New("username required and password must be >= 8 chars")
}
hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
// ...then INSERT INTO users...
```

### Why this is a violation

- `CreateUser` **decides** validity (`len(password) < 8`, the trim/empty check)
  **and** persists in the same method — "Fetching never decides. Deciding never
  fetches."
- The threshold `8` is an **inline magic number** with no name and no single
  home (§3).
- Returns a **stringly-typed** `errors.New(...)`, so callers can't branch on it
  cleanly (see the F8 `web.go` nit that echoes `err.Error()` to the UI).
- The rule is **untestable with plain values** — you need the DB to reach it
  (§4.5 failure).

### Target shape

Value objects with smart constructors in `internal/domain` (parse, don't
validate). After construction the value is valid by definition; downstream never
re-checks.

```go
// internal/domain/account.go
const MinPasswordLen = 8

type Username struct{ v string }
func NewUsername(raw string) (Username, error) {
    t := strings.TrimSpace(raw)
    if t == "" { return Username{}, ErrUsernameRequired }
    return Username{v: t}, nil
}
func (u Username) String() string { return u.v }

type Password struct{ v string }
func NewPassword(raw string) (Password, error) {
    if len(raw) < MinPasswordLen { return Password{}, ErrPasswordTooShort }
    return Password{v: raw}, nil
}
func (p Password) Value() string { return p.v }
```

`CreateUser` then takes `Username` / `Password` (already valid) and only hashes
+ inserts. The HTTP/web boundary runs the constructors and maps
`ErrUsernameRequired` / `ErrPasswordTooShort` to user-facing copy.

### Acceptance criteria

- The `>= 8` rule exists exactly once, as a named constant in `internal/domain`.
- `NewPassword("short")` is unit-tested with no DB and no mocks.
- `CreateUser`'s body contains no validation `if`; it cannot be called with an
  invalid username/password because the types guarantee validity.
- Errors are typed domain errors, not `errors.New` strings.

### Outcome (applied)

- New file `internal/domain/account.go`: `Username` and `Password` value
  objects with smart constructors (`NewUsername`, `NewPassword`) and the named
  `MinPasswordLen = 8` constant — the `>= 8` rule now has exactly one home.
  `Username` trims and rejects empty; `Password` enforces the minimum length.
  Both are valid-by-construction (`parse, don't validate`); the store never
  re-checks.
- `internal/domain/errors.go`: added typed `ErrUsernameRequired` and
  `ErrPasswordTooShort`. The old stringly-typed `errors.New(...)` in the store
  is gone.
- `AccountRegistrar.CreateUser` port now takes `(Username, Password)` instead of
  `(string, string)`; `store.CreateUser` dropped its validation `if` and only
  hashes + inserts. `store.go` gained `Username`/`Password` aliases so the
  store's signature style stays consistent.
- `web.handleRegister` runs the constructors at the boundary and maps
  `ErrUsernameRequired` / `ErrPasswordTooShort` to fixed user-facing copy; it no
  longer echoes `err.Error()` into the UI flash (also resolves the F8 nit #4 on
  this path).
- New `internal/domain/account_test.go` unit-tests both constructors (incl. the
  `MinPasswordLen` boundary) with plain values — no DB, no mocks. The httpapi
  test helper `mkUser` constructs the value objects.
- `go build ./...`, `go vet ./...`, and `go test ./...` all pass.

**Note:** `Authenticate` (login) intentionally keeps raw `string` params — a
password stored under an older policy must still be able to log in, so the login
path must not re-run the new-account length rule.

---

## F3 — Pull-window clamping inlined in the controller

**Status: DONE** (see "Outcome" at the end of this finding).

**Severity:** high. **Violates:** §2 ladder L1/L3, §3 (name every rule).

### Current state

`internal/httpapi/api.go:133-143` — `handlePullOps`:

```go
since := parseInt(r.URL.Query().Get("since"), 0)
if since < 0 {
    since = 0
}
limit := parseInt(r.URL.Query().Get("limit"), int64(a.Cfg.DefaultPullLimit))
if limit <= 0 {
    limit = int64(a.Cfg.DefaultPullLimit)
}
if limit > int64(a.Cfg.MaxPullLimit) {
    limit = int64(a.Cfg.MaxPullLimit)
}
```

### Why this is a violation

- Bounding the pull window (default when absent/≤0, clamp to max, floor `since`
  at 0) is a **business decision** — the business could change these bounds.
- It is written as raw `if`s **in the shell**. The thresholds are correctly
  injected via `Cfg` (good), but the *decision of how to apply them* is inline
  business logic in a controller.
- The rule is untestable without constructing an `http.Request`.

### Target shape

A `PullWindow` value object in `internal/domain` with a resolver that takes the
raw params plus the injected bounds and returns a valid window:

```go
// internal/domain/pull.go
type PullBounds struct{ Default, Max int } // sourced from config at the seam

type PullWindow struct {
    Since int64
    Limit int
}

func ResolvePullWindow(sinceRaw, limitRaw int64, b PullBounds) PullWindow {
    since := sinceRaw
    if since < 0 {
        since = 0
    }
    limit := int(limitRaw)
    if limit <= 0 {
        limit = b.Default
    }
    if limit > b.Max {
        limit = b.Max
    }
    return PullWindow{Since: since, Limit: limit}
}
```

The handler parses query strings (plumbing) then calls `ResolvePullWindow`
(decision) and passes the `PullWindow` to `OpLogReader.PullOps`.

### Acceptance criteria

- `ResolvePullWindow` is unit-tested across a table (`limit=0`, negative
  `since`, `limit > Max`, normal) with plain ints, no HTTP.
- `handlePullOps` contains no clamping `if`.
- Changing the clamp rule touches only `internal/domain/pull.go`.

### Outcome (applied)

- New file `internal/domain/pull.go`: `PullBounds` (injected `Default`/`Max`),
  `PullWindow` (a validated window with **unexported** `since`/`limit` fields and
  `Since()`/`Limit()` accessors), and `ResolvePullWindow`. The default-when-
  absent, floor-`since`-at-0, and clamp-to-`Max` rules now live in exactly one
  place. Fields are unexported so no caller can construct an unclamped window
  (global done-check #4).
- `OpLogReader.PullOps` tightened from `(since int64, limit int)` to
  `(w PullWindow)`; `store.PullOps` takes the `PullWindow` and only fetches
  (`since, limit := w.Since(), w.Limit()`), no re-clamping. `store.go` gained a
  `PullWindow` alias so the store's signature style stays consistent, and the
  compile-time port assertion still proves `*Store` satisfies `OpLogReader`.
- `handlePullOps` now parses the raw `since`/`limit` query strings (plumbing)
  and calls `domain.ResolvePullWindow(..., domain.PullBounds{Default: …, Max: …})`
  (decision), passing the window straight to the port. No clamping `if` remains
  in the shell. Behaviour is preserved: an absent/unparseable/`≤0` limit still
  falls back to `DefaultPullLimit`.
- New `internal/domain/pull_test.go`: table-driven unit test over normal,
  `limit=0`, negative `limit`, `limit > Max`, `limit == Max`, negative `since`,
  and both-bad cases — plain ints, no HTTP. The existing httpapi pagination
  tests continue to pass unchanged.
- `go build ./...`, `go vet ./...`, and `go test ./...` all pass.

---

## F4 — Size/count limits enforced inline in the shell (incl. a hardcoded magic number)

**Status: DONE** (see "Outcome" at the end of this finding).

**Severity:** medium. **Violates:** §2, §3 (name every rule / no inline magic).

### Current state

- `internal/httpapi/api.go:171` — `if len(req.Ops) > a.Cfg.MaxOpsPerPost { ... }`
  (config-backed, but the guard is a business `if` in the controller).
- `internal/httpapi/api.go:238` — blob `MaxBytesReader(w, r.Body, a.Cfg.MaxBlobSize)`
  (config-backed; applied in the handler).
- `internal/httpapi/api.go:310` — `decodeJSON` uses `8*1024*1024` as a
  **hardcoded literal** — a limit with no name, not in `config`.

### Why this is a violation

- Limits are explicitly listed as **decisions** (§1). The `MaxOpsPerPost` /
  `MaxBlobSize` guards are acceptable-ish because the thresholds are named and
  injected, but they read as business `if`s in a shell.
- The `8*1024*1024` JSON body cap is a genuine violation of §3: an unnamed magic
  number with no single home, buried in a helper.

### Target shape

- Minimum: lift the 8 MiB literal into `config.Config` as a named field, e.g.
  `MaxRequestBodySize int64` (env `SYNC_MAX_REQUEST_BODY_SIZE`, default
  `8*1024*1024`), and reference `a.Cfg.MaxRequestBodySize` in `decodeJSON`.
- Preferred: express the batch-size limit as a named policy the handler calls,
  e.g. `domain.CheckBatchSize(len(req.Ops), cfg.MaxOpsPerPost) error`, returning
  a typed `ErrBatchTooLarge`. The handler maps that to
  `413 Request Entity Too Large`.

### Acceptance criteria

- No numeric literal for a size/count limit remains in `internal/httpapi`.
- Every limit has a named config field or a named domain constant.

### Outcome (applied)

- `internal/config/config.go`: new named field `MaxRequestBodySize int64` (env
  `SYNC_MAX_REQUEST_BODY_SIZE`, default `8*1024*1024`) with a positive-value
  check at `Load`. The 8 MiB JSON-body cap now has one home.
- `internal/httpapi/api.go`: `decodeJSON` became the method `(*API).decodeJSON`
  and reads `a.Cfg.MaxRequestBodySize` — the `8*1024*1024` literal is gone. Both
  call sites (`handleAppendOps`, `handleCheckBlobs`) updated.
- New `internal/domain/batch.go`: `CheckBatchSize(n, max int) error` — the named
  home of the batch cap, returning the new typed `domain.ErrBatchTooLarge`
  (added to `errors.go`). `handleAppendOps` now calls the policy and only maps
  the verdict to `413 Request Entity Too Large`; the raw `if len(req.Ops) > …`
  business `if` is gone from the shell.
- The blob-upload cap already used the named `a.Cfg.MaxBlobSize` via
  `MaxBytesReader` (left as-is). A grep confirms the only size args in httpapi
  are now `a.Cfg.MaxBlobSize` and `a.Cfg.MaxRequestBodySize` — no numeric
  literals.
- The httpapi test config sets `MaxRequestBodySize` so bodies aren't capped at
  zero. New `internal/domain/batch_test.go` table-tests `CheckBatchSize`
  (under/at/empty/over) with plain ints. The existing `TestMaxOpsPerPost`-style
  413 path passes unchanged.
- `go build ./...`, `go vet ./...`, and `go test ./...` all pass.

---

## F5 — `ValidHash` is a boolean re-validated at every boundary, not a parsed type

**Status: DONE** (see "Outcome" at the end of this finding).

**Severity:** medium. **Violates:** §3 ("parse, don't validate; never
re-validate downstream").

### Current state

`internal/store/blobs.go:24-27`:

```go
var hashRe = regexp.MustCompile(`^[0-9a-f]{8,128}$`)
func ValidHash(h string) bool { return hashRe.MatchString(h) }
```

`ValidHash` is named and single-homed (good), but it is a **predicate re-run in
five places**:

- `internal/httpapi/api.go:234` — `handlePutBlob`
- `internal/httpapi/api.go:267` — `handleGetBlob`
- `internal/store/blobs.go:41` — `WriteBlob`
- `internal/store/blobs.go:89` — `ReadBlob`
- `internal/store/blobs.go:103` — `CheckBlobs`

### Why this is a violation

§3 is explicit: "After construction the value is valid by definition — never
re-validate downstream." A `string` that everyone must remember to re-check with
`ValidHash` is the shape the contract tells us to replace with a parsed type.

### Target shape

A `BlobHash` newtype with a smart constructor at the HTTP boundary; the regex
becomes the constructor's single home. Store methods take `BlobHash` and never
re-check.

```go
// internal/domain/blob.go
var ErrInvalidHash = errors.New("invalid blob hash")
var hashRe = regexp.MustCompile(`^[0-9a-f]{8,128}$`)

type BlobHash struct{ v string }
func ParseBlobHash(raw string) (BlobHash, error) {
    if !hashRe.MatchString(raw) { return BlobHash{}, ErrInvalidHash }
    return BlobHash{v: raw}, nil
}
func (h BlobHash) String() string { return h.v }
```

- Handlers call `ParseBlobHash(r.PathValue("hash"))` once; on error →
  `400 invalid blob hash`.
- `WriteBlob`/`ReadBlob`/`CheckBlobs` take `BlobHash` (or `[]BlobHash`) and drop
  their `if !ValidHash` guards.
- `CheckBlobs` today treats a syntactically-invalid hash as "missing"
  (`blobs.go:103-106`) — preserve that behaviour by parsing at the boundary and
  deciding how unparseable inputs map to the response there, not inside the
  store.

### Acceptance criteria

- The hash regex appears exactly once, inside `ParseBlobHash`.
- No `ValidHash` / `if !ValidHash` re-check remains downstream of the boundary.
- Store blob methods accept `BlobHash`, not `string`.

### Outcome (applied)

- New file `internal/domain/blob.go`: the `BlobHash` value object with an
  **unexported** `v string` field, `ParseBlobHash` smart constructor, and
  `String()` accessor. The `^[0-9a-f]{8,128}$` regex moved here from `store` and
  is now the constructor's single home — it appears exactly once in the codebase
  (confirmed by grep). Invalid keys are rejected with `ErrInvalidHash`.
- `store/blobs.go`: `ValidHash` and the package-level `hashRe` are **deleted**.
  `WriteBlob`/`ReadBlob`/`CheckBlobs` and `blobPath` now take/handle
  `domain.BlobHash` and dropped every `if !ValidHash` guard — they trust the
  type (parse, don't validate). `CheckBlobs` returns `[]domain.BlobHash`.
- `BlobStore` port tightened: `WriteBlob(…, hash BlobHash, …)`,
  `ReadBlob(…, hash BlobHash)`, `CheckBlobs(…, hashes []BlobHash) ([]BlobHash, …)`.
  `store.go` gained a `BlobHash` alias; the compile-time port assertion still
  proves `*Store` satisfies `BlobStore`.
- `httpapi/api.go`: `handlePutBlob` and `handleGetBlob` call
  `domain.ParseBlobHash(r.PathValue("hash"))` once (→ `400 invalid blob hash` on
  error). `handleCheckBlobs` parses each requested key at the seam: unparseable
  keys map straight to `missing` (preserving the old
  "invalid-hash-is-missing" behaviour — now an explicit boundary decision, not a
  store side effect), and only well-formed keys reach `CheckBlobs`. The **`store`
  import is dropped** from `httpapi` — the shell now depends on `domain` only,
  resolving the F1 residual.
- New `internal/domain/blob_test.go`: table-driven unit test over valid (8/64/128
  hex) and invalid (empty, too short/long, uppercase, non-hex, path-traversal)
  keys — plain strings, no DB. Existing httpapi blob-lifecycle tests
  (`TestBlobLifecycleAndDedup`, `TestMissingBlobIs422`, size-limit) pass
  unchanged.
- `go build ./...`, `go vet ./...`, and `go test ./...` all pass.

---

## F6 — Session-expiry decision + effect buried in a store query

**Status: DONE** (see "Outcome" at the end of this finding).

**Severity:** medium. **Violates:** §2 ladder L2, "deciding never fetches".

### Current state

`internal/store/accounts.go:97-115` — `UserForSession`:

```go
// ...SELECT u.id, u.username, sess.expires_at ...
if nowMS() > expires {
    _ = s.DeleteSession(ctx, raw)   // fires a delete effect
    return nil, nil
}
return &u, nil
```

### Why this is a violation

One infra method **fetches**, **decides** validity (`nowMS() > expires`), **and
fires a delete effect** — three concerns fused. "Is this session still live?" is
a business decision about a `Session` entity and should be a named method
testable with plain values; the delete should be an orchestrated effect, not a
side effect hidden inside a read.

### Target shape

- A `Session` value in `internal/domain` with `func (s Session) IsExpired(now
  time.Time) bool`.
- The store returns the raw session row (with `expires_at`); a use case (or the
  session-store adapter) asks `IsExpired`, and if expired, performs the delete
  as an explicit step. The "now" is passed in so the rule is deterministic in
  tests.

```go
// internal/domain/session.go
type Session struct {
    User      User
    ExpiresAt time.Time
}
func (s Session) IsExpired(now time.Time) bool { return now.After(s.ExpiresAt) }
```

### Acceptance criteria

- `IsExpired` is unit-tested with plain `time.Time` values, no DB.
- The read path no longer both decides expiry and deletes as a hidden side
  effect; expiry-driven deletion is an explicit orchestrated step.

### Outcome (applied)

- New file `internal/domain/session.go`: the `Session` value (`User` +
  `ExpiresAt time.Time`) with `IsExpired(now time.Time) bool`. `now` is injected
  so the rule is deterministic. Boundary chosen as `now.After(ExpiresAt)` — i.e.
  a session exactly at its expiry instant is still live (matches the old
  `nowMS() > expires` strict comparison).
- `internal/store/accounts.go`: `UserForSession` (fetch + decide + hidden
  delete, three concerns fused) is **replaced** by `FindSession`, which only
  loads the row and returns `*Session` (nil if unknown). It no longer reads the
  clock or fires a delete — "deciding never fetches".
- `SessionStore` port: `UserForSession(...) (*User, …)` → `FindSession(...)
  (*Session, …)`. `store.go` gained a `Session` alias; the compile-time port
  assertion still proves `*Store` satisfies `SessionStore`.
- `internal/web/web.go`: `currentUser` now orchestrates the three steps
  explicitly — fetch via `FindSession` (plumbing), ask `sess.IsExpired(time.Now())`
  (decision), and on expiry call `DeleteSession` (effect) before returning nil.
  The cleanup is a visible step in the shell, not a side effect of a read.
- New `internal/domain/session_test.go`: table test over before/at/after expiry
  with plain `time.Time` values — no DB, no mocks. Existing web tests pass
  unchanged.
- `go build ./...`, `go vet ./...`, and `go test ./...` all pass.

---

## F7 — Vault-ownership decision embedded in infrastructure

**Status: DONE** (see "Outcome" at the end of this finding).

**Severity:** low/medium. **Violates:** §2 ladder L4 (use case orchestrates;
store only fetches).

### Current state

`internal/store/oplog.go:17-48` — `EnsureVaultAccess` fetches the owner and
renders the verdict:

```go
if owner != userID {
    return ErrVaultForbidden
}
```

### Why this is a violation

The ownership rule needs fetched data (ladder L4), and L4 says a **use case**
orchestrates fetch → ask domain → persist while the store only fetches. Here the
store fetches *and* decides *and* performs the claim (`INSERT ... ON CONFLICT`).
It is the least-bad of these findings because the verdict is named
(`ErrVaultForbidden`), but the claim-or-verify policy is entangled with SQL.

### Target shape

Once the domain layer and ports exist (F1), model vault ownership as a small
policy the use case calls:

- A `VaultClaim` decision, e.g. `func DecideVaultAccess(existingOwner *int64,
  requester int64) (claim bool, err error)` — pure, returns whether to insert a
  new claim or (on mismatch) `ErrVaultForbidden`.
- A use case orchestrates: `Load owner via port → DecideVaultAccess → (maybe)
  persist claim via port → re-read to confirm`.

This is the largest-effort finding; it is acceptable to defer it until F1 is in
place. Document it as a known L4 debt if not done in the same pass.

### Acceptance criteria

- The `owner != userID` verdict is expressed by a pure, unit-tested function.
- The store method no longer both decides ownership and mutates; orchestration
  moves to a use case that calls narrow ports.

### Outcome (applied)

- New file `internal/domain/vault.go`: `DecideVaultAccess(existingOwner *int64,
  requester int64) (claim bool, err error)` — a pure L3 verdict. `nil` owner →
  claim; owner == requester → granted; owner != requester → `ErrVaultForbidden`.
  It decides, it never fetches.
- New package `internal/usecase` with `usecase.VaultAccess` (fields
  `Owners domain.VaultOwnerReader`, `Claimer domain.VaultClaimer`). Its
  `EnsureVaultAccess` orchestrates L4: fetch owner → `DecideVaultAccess` →
  (maybe) `ClaimVault` → re-read → `DecideVaultAccess` again to confirm we won
  any race. The use-case body holds **zero** business decisions — every verdict
  is a call down into the domain. It satisfies `domain.VaultAccess`, so the
  httpapi shell is unchanged.
- `internal/store/oplog.go`: the fat `EnsureVaultAccess` (fetch + decide +
  claim, three concerns fused with SQL) is **replaced** by two narrow methods —
  `VaultOwner` (read-only, returns `*int64`, nil if unclaimed) and `ClaimVault`
  (the `INSERT … ON CONFLICT DO NOTHING`). Neither decides ownership. Race
  semantics are preserved: the claim is still conflict-safe and the use case's
  confirm re-read still rejects a lost race.
- Ports: added `VaultOwnerReader` and `VaultClaimer`; kept `VaultAccess` as the
  shell-facing capability (now implemented by the use case, not the store).
  `store.go`'s compile-time assertions swapped `VaultAccess` for the two new
  ports.
- `cmd/server/main.go` and the httpapi test harness wire
  `usecase.VaultAccess{Owners: st, Claimer: st}` into `API.Vaults`.
- New `internal/domain/vault_test.go` unit-tests the pure verdict (all three
  branches) with plain values. New `internal/usecase/vault_test.go` tests the
  orchestration — first-touch claim, owner re-access, foreign-account forbidden,
  and a **lost-race-caught-by-confirm** case — using a < 30-line in-memory fake
  of both ports, **no SQLite** (the §4.5 payoff F1 promised). The existing
  end-to-end `TestVaultOwnershipIsolation` passes unchanged.
- `go build ./...`, `go vet ./...`, and `go test ./...` all pass.

---

## F8 — Minor placement / correctness nits

**Status: DONE** (see "Outcome" at the end of this finding).

**Severity:** low. **Violates:** §3, general hygiene.

1. `internal/store/accounts.go:141-143` — `if name == "" { name = "token" }`:
   trivial business default living inside the infra token-mint method. Move the
   default to the boundary or a named domain default.
2. `internal/store/accounts.go:79,144` — `randomToken(32)` / `randomToken(24)`
   and `tokenDisplayPrefix = "vsk_"` (`accounts.go:135`): unnamed magic sizes /
   format policy inside persistence methods. Promote token-format policy
   (byte lengths, display prefix, `min(len, 12)` prefix slice at
   `accounts.go:149`) to named domain constants.
3. `internal/web/web.go:180` — `if err == store.ErrUserExists` uses `==`, not
   `errors.Is`. Brittle if the error is ever wrapped. Switch to `errors.Is`
   (and once F2 lands, branch on the typed domain error).
4. `internal/web/web.go:183` — `msg = err.Error()` echoes a raw store/domain
   error string straight into the UI flash. The UI (§3: "UI keeps only
   cosmetics") should map known typed errors to copy, never surface internal
   error text.

### Acceptance criteria

- No unnamed size/format literals remain in the token path.
- Error comparisons use `errors.Is` / typed errors.
- The web layer maps known errors to fixed copy; it does not print
  `err.Error()`.

### Outcome (applied)

- **Nits 1 & 2 (token-format policy):** new file `internal/domain/token.go`
  holds the credential format as named constants —
  `APITokenDisplayPrefix = "vsk_"`, `APITokenRandomBytes = 24`,
  `APITokenPrefixLen = 12`, `SessionTokenRandomBytes = 32`, and
  `DefaultTokenName = "token"`. `store.CreateAPIToken` now references those
  constants instead of the literals `24`/`"vsk_"`/`12`, and `CreateSession` uses
  `SessionTokenRandomBytes` instead of `32`. A grep confirms no unnamed
  size/format literal remains in the token path.
- The default-name rule moved to a value object: `domain.TokenName` with
  `NewTokenName` (trims, substitutes `DefaultTokenName` when empty — a default,
  not an error, so it has no failure mode). The `TokenAdmin.CreateAPIToken` port
  takes `TokenName`; `web.handleCreateToken` constructs it at the boundary; the
  store dropped its `strings.TrimSpace` + `if name == ""` block and just persists
  `name.String()`. `store.go` gained a `TokenName` alias.
- **Nits 3 & 4 (already resolved in F2):** `web.handleRegister` uses
  `errors.Is(err, domain.ErrUserExists)` and maps known errors to fixed copy; it
  no longer echoes `err.Error()`. A grep of `web.go` finds no `== Err…`
  comparison and no `err.Error()` echo — the remaining `err == nil` checks are
  idiomatic.
- New `internal/domain/token_test.go` unit-tests `NewTokenName` (plain, trimmed,
  empty→default, whitespace→default) with plain values. The web token-flow test
  (`TestRegisterCreateTokenFlow`, which asserts the `vsk_` prefix) passes
  unchanged.
- `go build ./...`, `go vet ./...`, and `go test ./...` all pass.

---

## Correct-by-contract (do not change)

These already follow the contract and are called out so a future pass doesn't
"fix" them:

- `internal/web/web.go:35,249` — `fmtTime` / `humanBytes` are pure cosmetics in
  the UI layer (§3: UI keeps formatting/localization).
- `internal/config/config.go` — thresholds are named and injected with
  validation at the boundary (§3).
- `internal/store/blobs.go:32-36` — `blobPath` hashes the opaque vaultId into
  the path so it can never escape the blob root (safe by construction).

## Global acceptance / done-check for the whole refactor (§4.5)

For every conditional touched, confirm:

1. If it's a business decision, it is **not** in a
   shell/controller/effect-runner/repository.
2. It sits at the smallest sufficient ladder level (value → entity → policy →
   use case).
3. The rule has a name and exactly one home; no duplicated thresholds.
4. No public path can put an object into an invalid state.
5. The rule is testable with plain values — no mocks, no DB, no async, no
   framework.
6. A one-line business change ("raise the limit", "lengthen the min password")
   touches exactly one file.
