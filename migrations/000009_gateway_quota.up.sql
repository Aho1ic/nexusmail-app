-- Quota, idempotency and manual-grant balance for the embedded / self-hosted
-- backend, mirroring the hosted PostgreSQL schema. SQLite serialises writes, so
-- atomicity relies on the single-writer transaction rather than row-level locks.

CREATE TABLE gw_idempotency (
    owner_id      TEXT NOT NULL,
    idem_key      TEXT NOT NULL,
    mailbox_id    INTEGER NOT NULL,
    created_at_ms INTEGER NOT NULL,
    PRIMARY KEY (owner_id, idem_key),
    FOREIGN KEY (mailbox_id, owner_id) REFERENCES gw_mailboxes (id, owner_id) ON DELETE CASCADE
);

CREATE TABLE gw_grant_balance (
    owner_id      TEXT PRIMARY KEY REFERENCES gw_tenants (owner_id) ON DELETE CASCADE,
    remaining     INTEGER NOT NULL DEFAULT 0 CHECK (remaining >= 0),
    updated_at_ms INTEGER NOT NULL
);
