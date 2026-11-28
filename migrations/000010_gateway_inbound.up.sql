-- Inbound receipts, daily quota ledger, mailbox reservations and aggregate
-- capacity counters for the embedded / self-hosted gateway (§9.3–9.4, §13.2).
--
-- Mirrors the hosted PostgreSQL schema so the shared GatewayTenantStore contract
-- covers both. The receipt table is what makes a redelivered delivery_id an
-- idempotent answer instead of a fourth message; the quota ledger records each
-- real consumption per (owner, day, source) so the daily free limit and any
-- grant draw are auditable rather than inferred.

CREATE TABLE gw_inbound_receipts (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_id        TEXT NOT NULL,
    delivery_id     TEXT NOT NULL,
    mailbox_id      INTEGER NOT NULL,
    message_id      INTEGER NOT NULL DEFAULT 0,
    recipient_digest TEXT NOT NULL,
    body_digest     TEXT NOT NULL,
    outcome         TEXT NOT NULL CHECK (outcome IN ('accepted', 'rejected')),
    received_at_ms  INTEGER NOT NULL,
    FOREIGN KEY (mailbox_id, owner_id) REFERENCES gw_mailboxes (id, owner_id) ON DELETE CASCADE,
    UNIQUE (owner_id, delivery_id)
);

-- Append-only accounting of consumed quota units. A row is written in the same
-- transaction as the mailbox it paid for, so a committed creation is always
-- backed by a ledger entry; append-only keeps it usable as an audit source.
CREATE TABLE gw_quota_ledger (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_id     TEXT NOT NULL REFERENCES gw_tenants (owner_id) ON DELETE CASCADE,
    day          TEXT NOT NULL,
    source       TEXT NOT NULL,
    units        INTEGER NOT NULL CHECK (units >= 0),
    operation_id TEXT NOT NULL,
    policy_version TEXT NOT NULL,
    occurred_at_ms INTEGER NOT NULL,
    UNIQUE (operation_id)
);
CREATE INDEX idx_gw_quota_ledger_owner_day ON gw_quota_ledger (owner_id, day);

-- Reservation lifecycle: the bytes a mailbox holds against its capacity scope.
-- Rows are inserted at creation and soft-released when the read window ends, so
-- the release is auditable and repeated cleanups cannot double-release.
CREATE TABLE gw_capacity_reservations (
    mailbox_id  INTEGER NOT NULL,
    owner_id    TEXT NOT NULL,
    scope       TEXT NOT NULL,
    bytes       INTEGER NOT NULL CHECK (bytes >= 0),
    released_at_ms INTEGER,
    created_at_ms  INTEGER NOT NULL,
    PRIMARY KEY (mailbox_id),
    FOREIGN KEY (mailbox_id, owner_id) REFERENCES gw_mailboxes (id, owner_id) ON DELETE CASCADE
);

-- Aggregate counters per capacity scope, maintained by conditional row updates
-- so the check and the claim in a create are a single statement pair.
CREATE TABLE gw_capacity_counters (
    scope        TEXT PRIMARY KEY,
    active_count INTEGER NOT NULL DEFAULT 0 CHECK (active_count >= 0),
    active_bytes INTEGER NOT NULL DEFAULT 0 CHECK (active_bytes >= 0),
    version      INTEGER NOT NULL DEFAULT 1,
    updated_at_ms INTEGER NOT NULL DEFAULT 0
);

-- Durable outbox: written in the same transaction as the state change it
-- announces, carrying no content (no body, no OTP, no addresses), so a broadcast
-- can only follow a committed accept and a crashed worker replays from the table.
CREATE TABLE gw_event_outbox (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_id          TEXT NOT NULL REFERENCES gw_tenants (owner_id) ON DELETE CASCADE,
    kind              TEXT NOT NULL,
    resource_id       INTEGER NOT NULL,
    resource_revision INTEGER NOT NULL,
    occurred_at_ms    INTEGER NOT NULL,
    dispatched_at_ms  INTEGER,
    attempt           INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_gw_event_outbox_pending ON gw_event_outbox (dispatched_at_ms, id);

-- Staging blob reference per message. Written in the same transaction as the
-- message, so an accepted message always names its bytes; a rolled-back accept
-- leaves the blob unreferenced for the cleanup pass to reclaim.
ALTER TABLE gw_messages ADD COLUMN raw_blob_id INTEGER NOT NULL DEFAULT 0;
CREATE INDEX idx_gw_messages_raw_blob ON gw_messages (raw_blob_id);