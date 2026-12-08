-- Back to the pooled balance: the units still unspent are summed per owner, without their windows.
CREATE TABLE gw_grant_balance (
    owner_id      TEXT PRIMARY KEY REFERENCES gw_tenants (owner_id) ON DELETE CASCADE,
    remaining     INTEGER NOT NULL DEFAULT 0 CHECK (remaining >= 0),
    updated_at_ms INTEGER NOT NULL
);
INSERT INTO gw_grant_balance (owner_id, remaining, updated_at_ms)
SELECT owner_id, SUM(remaining), MAX(updated_at_ms) FROM gw_grants
WHERE revoked_at_ms IS NULL GROUP BY owner_id HAVING SUM(remaining) > 0;
DROP TABLE gw_grants;
