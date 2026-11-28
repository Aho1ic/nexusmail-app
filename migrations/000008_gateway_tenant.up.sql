-- Unified multi-tenant gateway tables for the embedded / self-hosted backend.
--
-- These mirror the hosted PostgreSQL schema so one GatewayTenantStore contract
-- test covers both databases. Every row carries an explicit owner; the embedded
-- instance uses the single 'local-owner', while a self-hosted node could serve
-- more than one. Isolation on SQLite is an explicit owner predicate in every
-- query (SQLite has no row-level security). The existing single-user temp_*
-- tables are left untouched; data migration into this schema is a later task.

CREATE TABLE gw_tenants (
    owner_id      TEXT PRIMARY KEY,
    deployment    TEXT NOT NULL,
    created_at_ms INTEGER NOT NULL
);

CREATE TABLE gw_mailboxes (
    id                          INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_id                    TEXT NOT NULL REFERENCES gw_tenants (owner_id) ON DELETE CASCADE,
    domain_id                   INTEGER NOT NULL,
    address                     TEXT NOT NULL,
    status                      TEXT NOT NULL DEFAULT 'receiving',
    accepted_message_count      INTEGER NOT NULL DEFAULT 0,
    max_messages                INTEGER NOT NULL DEFAULT 3,
    created_at_ms               INTEGER NOT NULL,
    accept_until_ms             INTEGER NOT NULL,
    read_until_ms               INTEGER NOT NULL,
    offline_read_lease_until_ms INTEGER NOT NULL,
    policy_version              TEXT NOT NULL,
    entitlement_source          TEXT NOT NULL,
    revision                    INTEGER NOT NULL DEFAULT 1,
    UNIQUE (id, owner_id),
    UNIQUE (address)
);
CREATE INDEX idx_gw_mailboxes_owner ON gw_mailboxes (owner_id);

CREATE TABLE gw_messages (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_id       TEXT NOT NULL,
    mailbox_id     INTEGER NOT NULL,
    dedup_key      TEXT NOT NULL,
    from_addr      TEXT NOT NULL,
    subject        TEXT NOT NULL,
    received_at_ms INTEGER NOT NULL,
    revision       INTEGER NOT NULL DEFAULT 1,
    FOREIGN KEY (mailbox_id, owner_id) REFERENCES gw_mailboxes (id, owner_id) ON DELETE CASCADE,
    UNIQUE (mailbox_id, dedup_key)
);
CREATE INDEX idx_gw_messages_owner ON gw_messages (owner_id);

CREATE TABLE gw_free_quota (
    owner_id TEXT NOT NULL REFERENCES gw_tenants (owner_id) ON DELETE CASCADE,
    day      TEXT NOT NULL,
    used     INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (owner_id, day)
);
