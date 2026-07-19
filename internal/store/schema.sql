-- Schema for the Vault Sync server (docs/server-api-spec.md).
-- The server stores only ciphertext + the minimum routing metadata; it never
-- decrypts and never merges.

CREATE TABLE IF NOT EXISTS users (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    username      TEXT    NOT NULL UNIQUE,
    password_hash TEXT    NOT NULL,
    created_at    INTEGER NOT NULL,
    is_admin      INTEGER NOT NULL DEFAULT 0   -- admin panel access (server promote)
);

-- Web-UI login sessions (cookie value is stored hashed).
CREATE TABLE IF NOT EXISTS sessions (
    token_hash TEXT    PRIMARY KEY,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);

-- Bearer API tokens minted from the dashboard. Only the hash is stored; the
-- plaintext is shown once at creation time.
CREATE TABLE IF NOT EXISTS api_tokens (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name         TEXT    NOT NULL,
    token_hash   TEXT    NOT NULL UNIQUE,
    prefix       TEXT    NOT NULL,            -- leading chars, for display only
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER
);
CREATE INDEX IF NOT EXISTS idx_tokens_user ON api_tokens(user_id);

-- A logical vault, claimed by the first authenticated account that touches it.
CREATE TABLE IF NOT EXISTS vaults (
    vault_id   TEXT    PRIMARY KEY,
    owner_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    head_seq   INTEGER NOT NULL DEFAULT 0,    -- highest assigned seq (D3)
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_vaults_owner ON vaults(owner_id);

-- The append-only oplog (D1). seq is server-assigned and strictly increasing
-- per vault; ciphertext decrypts (client-side) to an Operation.
CREATE TABLE IF NOT EXISTS ops (
    vault_id     TEXT    NOT NULL REFERENCES vaults(vault_id) ON DELETE CASCADE,
    seq          INTEGER NOT NULL,
    client_op_id TEXT    NOT NULL,            -- idempotency key (D6)
    device_id    TEXT    NOT NULL DEFAULT '',
    ts           INTEGER NOT NULL,            -- server receive time (ms)
    ciphertext   TEXT    NOT NULL,            -- base64 AES-GCM
    blob_refs    TEXT    NOT NULL,            -- JSON array of blinded hashes
    PRIMARY KEY (vault_id, seq)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_ops_clientopid ON ops(vault_id, client_op_id);

-- Content-addressed blob metadata (D2). Bytes live on the filesystem; this row
-- tracks existence + size for blobs:check and quota accounting.
CREATE TABLE IF NOT EXISTS blobs (
    vault_id   TEXT    NOT NULL REFERENCES vaults(vault_id) ON DELETE CASCADE,
    hash       TEXT    NOT NULL,
    size       INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (vault_id, hash)
);
