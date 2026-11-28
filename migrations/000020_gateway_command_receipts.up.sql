-- Receipts for control-plane commands the gateway has applied (§11.7, §13.5).
--
-- §13.5 describes the grant protocol as a command plus an application receipt and is explicit that it is
-- not a distributed transaction. What makes "applied once" true without a transaction spanning two
-- databases is this table: the command id is the primary key, so the insert that records the effect is
-- itself the guard. A redelivered command — which happens whenever the gateway crashes after applying and
-- before acknowledging — conflicts on the primary key and the applier can then answer "already applied"
-- instead of increasing the balance twice.
--
-- The row is written in the same transaction as the balance change it records. A receipt that existed
-- without the change would make the control plane believe a grant was applied while the gateway's balance
-- stayed untouched, which is the one failure this design exists to prevent.
--
-- This table is deliberately not owner-scoped and carries no RLS policy mirroring the tenant tables: the
-- commands a worker drains belong to whichever owner Control addressed, and the whole point of
-- `ports.CommandApplier` being separate from the tenant store is that this exception is visible. It holds
-- no tenant content — a command id, an owner id, a count and a policy name.
CREATE TABLE gw_command_receipts (
    -- The idempotency key, issued by Control. Primary key, because uniqueness *is* the guard.
    command_id     TEXT PRIMARY KEY,
    kind           TEXT NOT NULL,
    owner_id       TEXT NOT NULL,
    -- The grant this command delivered, for audit; not a foreign key, because manual_grants lives in the
    -- other deployment's database and a cross-database foreign key cannot exist.
    grant_id       TEXT NOT NULL,
    units          INTEGER NOT NULL CHECK (units > 0),
    policy_version TEXT NOT NULL,
    applied_at_ms  BIGINT NOT NULL
);
CREATE INDEX idx_gw_command_receipts_owner ON gw_command_receipts (owner_id);