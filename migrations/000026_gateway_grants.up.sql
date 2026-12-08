-- Manual grants are kept per grant, not as one pooled balance (2026-12-01 R38). Mirrors PostgreSQL migration
-- 000019 of the hosted gateway.
--
-- The pooled gw_grant_balance knew only a count, so a grant that expired or that Control revoked could still be
-- spent. Each row here is one grant with its own window and revocation, and a creation spends from the grant
-- that expires first among those usable at that moment. A revocation that arrives before its grant is a row with
-- no units, so the grant's later delivery cannot bring it back.
CREATE TABLE gw_grants (
    owner_id       TEXT NOT NULL REFERENCES gw_tenants (owner_id) ON DELETE CASCADE,
    grant_id       TEXT NOT NULL,
    units          INTEGER NOT NULL CHECK (units >= 0),
    remaining      INTEGER NOT NULL CHECK (remaining >= 0 AND remaining <= units),
    starts_at_ms   INTEGER NOT NULL,
    expires_at_ms  INTEGER NOT NULL,
    revoked_at_ms  INTEGER,
    policy_version TEXT NOT NULL DEFAULT '',
    created_at_ms  INTEGER NOT NULL,
    updated_at_ms  INTEGER NOT NULL,
    PRIMARY KEY (owner_id, grant_id)
);
CREATE INDEX idx_gw_grants_spendable ON gw_grants (owner_id, expires_at_ms)
    WHERE remaining > 0 AND revoked_at_ms IS NULL;

-- An unspent pooled balance carries over as one grant with no window.
INSERT INTO gw_grants (owner_id, grant_id, units, remaining, starts_at_ms, expires_at_ms, policy_version,
                       created_at_ms, updated_at_ms)
SELECT owner_id, 'carried-balance', remaining, remaining, 0, 9223372036854775807, '', updated_at_ms, updated_at_ms
FROM gw_grant_balance WHERE remaining > 0;

DROP TABLE gw_grant_balance;
