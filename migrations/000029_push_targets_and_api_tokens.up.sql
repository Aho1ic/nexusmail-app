-- Outbound new-mail notifications and personal API tokens for the self-hosted server (roadmap 6-5).
--
-- push_targets: where a notification of new inbox mail goes (Bark, ntfy, Gotify or plain JSON). The address and the
-- token are sealed under the master key, because a Bark address carries the device key and ntfy and Gotify take a
-- token; url_hint is what the settings page shows instead (the host and the last characters of the path).
-- account_ids is a JSON array of account ids, empty for every account. failures counts consecutive failed
-- deliveries: at five the target is paused (enabled = 0) and last_error says why. revision changes on every edit,
-- so a delivery that started before an edit cannot pause the edited target. Times are UTC Unix milliseconds.
CREATE TABLE push_targets (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    format TEXT NOT NULL CHECK (format IN ('bark', 'ntfy', 'gotify', 'json')),
    url_ciphertext BLOB NOT NULL,
    url_hint TEXT NOT NULL,
    token_ciphertext BLOB,
    account_ids TEXT NOT NULL DEFAULT '[]',
    include_sender INTEGER NOT NULL DEFAULT 0,
    include_subject INTEGER NOT NULL DEFAULT 0,
    include_code INTEGER NOT NULL DEFAULT 0,
    include_link INTEGER NOT NULL DEFAULT 0,
    enabled INTEGER NOT NULL DEFAULT 1,
    failures INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    last_delivered_at INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);

-- api_tokens: bearer credentials for scripts, each limited to the scopes it was made with and to an expiry it
-- cannot outlive. Only the SHA-256 of the token is stored; the token is shown once. Revoking deletes the row, so no
-- lookup can forget a revoked flag. scopes is a space-separated list.
CREATE TABLE api_tokens (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    token_hash BLOB NOT NULL UNIQUE,
    scopes TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    last_used_at INTEGER NOT NULL DEFAULT 0
);
