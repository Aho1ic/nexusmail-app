-- Conservative recovery guard for the free-quota and grant ledger (§17.4, T49).
--
-- The ledger ("this owner has consumed N units today") is one of the few tables that is backed up, because losing it
-- would mean handing out grants that were already spent. A restore therefore has a specific hazard: the restored
-- counters are older than reality, so every unit consumed between the backup and the incident comes back and the
-- deployment grants more than the allowance it is paying for.
--
-- The rule is deliberately operator-driven rather than time-based. `epoch` is advanced by an operator who has just
-- restored a lagging backup, declaring "the ledger behind this point may be too low". While a deployment's stored
-- epoch is greater than the epoch it has acknowledged, granting is refused. There is no automatic decay: a mode that
-- clears itself on a timer would silently resume over-granting exactly when nobody was watching, which is the failure
-- it exists to prevent.
--
-- Single-row table: the guard is a property of the ledger, not of an owner, so `id = 1` is enforced by a CHECK rather
-- than left to convention.
--
-- Both epochs are columns rather than one being process state, because a refusal decision must survive a restart. A
-- deployment that came back up and forgot it was in conservative mode would resume over-granting at exactly the wrong
-- moment — just after the restore that caused it.

CREATE TABLE gw_ledger_guard (
    id                 INTEGER PRIMARY KEY CHECK (id = 1),
    epoch              INTEGER NOT NULL,
    acknowledged_epoch INTEGER NOT NULL,
    updated_at_ms      INTEGER NOT NULL
);

-- Seeded so a fresh deployment is not conservative: the stored epoch equals the acknowledged one.
INSERT INTO gw_ledger_guard (id, epoch, acknowledged_epoch, updated_at_ms) VALUES (1, 1, 1, 0);

-- An acknowledgement that got ahead of the epoch it names would silently disable the guard, so the database refuses it.
-- (Enforced in code as well; this is the durable half.)