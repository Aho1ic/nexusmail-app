-- Device pairing for self-hosted node ↔ native client (§7.2).
--
-- A paired client never receives the instance master API key. The owner mints a
-- one-time invite; redeeming it binds the device's public key and issues a
-- short-lived access token plus a rotating refresh token, each scoped to a closed
-- set that excludes node administration. The server stores only hashes of the
-- pairing secret and the tokens, so a database read recovers none of them.

-- The node's long-lived signing identity, generated once. id is pinned to 1 so a
-- second insert is a no-op (INSERT OR IGNORE) rather than a second identity. The
-- private key is sealed under the master key before it reaches this table.
CREATE TABLE node_identity (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    public_key BLOB NOT NULL,
    private_key_ciphertext BLOB NOT NULL,
    created_at INTEGER NOT NULL
);

-- One-time pairing invitations. secret_hash is the SHA-256 of the pairing code;
-- the code itself is shown once to the owner and never stored. consumed_at and
-- revoked_at stay 0 while the invite is spendable; the service treats any
-- non-zero value, or an elapsed expires_at, as unspendable.
CREATE TABLE device_pair_invites (
    id TEXT PRIMARY KEY,
    secret_hash BLOB NOT NULL UNIQUE,
    scopes TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    consumed_at INTEGER NOT NULL DEFAULT 0,
    revoked_at INTEGER NOT NULL DEFAULT 0
);

-- Paired devices. refresh_token_hash is nullable: revoking a device sets
-- revoked_at and clears the hash so the refresh token can no longer rotate. The
-- partial unique index keeps refresh hashes unique among live tokens without
-- colliding every revoked row on NULL.
CREATE TABLE paired_devices (
    id TEXT PRIMARY KEY,
    device_name TEXT NOT NULL,
    public_key BLOB NOT NULL,
    scopes TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL,
    revoked_at INTEGER NOT NULL DEFAULT 0,
    refresh_token_hash BLOB,
    refresh_expires_at INTEGER NOT NULL DEFAULT 0,
    refresh_rotated_at INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX idx_paired_devices_refresh
    ON paired_devices (refresh_token_hash)
    WHERE refresh_token_hash IS NOT NULL;

-- Short-lived access tokens, the online revocation list. ON DELETE CASCADE keeps
-- them tied to a device that is hard-deleted; the service also deletes them
-- explicitly on revoke so a token stops validating before its own expires_at.
CREATE TABLE device_access_tokens (
    token_hash BLOB PRIMARY KEY,
    device_id TEXT NOT NULL REFERENCES paired_devices (id) ON DELETE CASCADE,
    scopes TEXT NOT NULL,
    issued_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
);
CREATE INDEX idx_device_access_tokens_device ON device_access_tokens (device_id);
CREATE INDEX idx_device_access_tokens_expiry ON device_access_tokens (expires_at);
