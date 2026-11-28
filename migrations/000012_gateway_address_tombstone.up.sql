-- Minimal address tombstones (§9.7), mirroring the hosted PostgreSQL schema.
--
-- An address is never re-issued: gw_mailboxes.address is not UNIQUE in this schema,
-- so once a mailbox row is purged nothing would stop the same address being created
-- for a different owner, and a late message for the old owner would land in the new
-- one's mailbox. The record stores only a keyed digest, so it answers "was this ever
-- issued" without being reversible to the address.

CREATE TABLE gw_address_tombstones (
    address_digest TEXT PRIMARY KEY,
    owner_id       TEXT NOT NULL REFERENCES gw_tenants (owner_id) ON DELETE CASCADE,
    domain_id      INTEGER NOT NULL,
    retired_at_ms  INTEGER NOT NULL,
    expires_at_ms  INTEGER NOT NULL
);
CREATE INDEX idx_gw_address_tombstones_expiry ON gw_address_tombstones (expires_at_ms);
