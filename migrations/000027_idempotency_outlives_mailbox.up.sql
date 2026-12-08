-- A create's idempotency record outlives its mailbox (2026-12-01 R51). Mirrors PostgreSQL migration 000020.
--
-- SQLite cannot change a foreign key in place, so the table is rebuilt. Nothing references gw_idempotency, so the
-- rebuild needs no foreign_keys=off header. The mailbox reference is a single-column key that is cleared when the
-- mailbox goes (a composite one would also clear owner_id); mailbox ids come from AUTOINCREMENT and are never reused.
CREATE TABLE gw_idempotency_new (
    owner_id           TEXT NOT NULL REFERENCES gw_tenants (owner_id) ON DELETE CASCADE,
    idem_key           TEXT NOT NULL,
    mailbox_id         INTEGER REFERENCES gw_mailboxes (id) ON DELETE SET NULL,
    domain_id          INTEGER NOT NULL,
    entitlement_source TEXT NOT NULL,
    created_at_ms      INTEGER NOT NULL,
    PRIMARY KEY (owner_id, idem_key)
);
INSERT INTO gw_idempotency_new (owner_id, idem_key, mailbox_id, domain_id, entitlement_source, created_at_ms)
SELECT i.owner_id, i.idem_key, i.mailbox_id, m.domain_id, m.entitlement_source, i.created_at_ms
FROM gw_idempotency i JOIN gw_mailboxes m ON m.id = i.mailbox_id AND m.owner_id = i.owner_id;
DROP TABLE gw_idempotency;
ALTER TABLE gw_idempotency_new RENAME TO gw_idempotency;
CREATE INDEX idx_gw_idempotency_detached ON gw_idempotency (created_at_ms) WHERE mailbox_id IS NULL;
