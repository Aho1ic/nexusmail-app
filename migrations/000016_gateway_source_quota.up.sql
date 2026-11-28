-- Per-source daily creation allowance (§11.7, DEC-24).
--
-- The free allowance already had its own table (gw_free_quota, keyed owner+day). The
-- subscription source needs the same accounting but must not share the free counter:
-- §11.7 is explicit that free_daily / manual_grant / subscription are separate allowances
-- with separate limits and are never summed. Reusing gw_free_quota would have made
-- "10 paid creations" and "1 free creation" one number, so a paid user could consume the
-- free allowance and a free user could appear to have spent a paid unit.
--
-- Keyed (owner, day, source) rather than adding a column to gw_free_quota, so the two
-- counters cannot be confused by a query that forgets which source it is asking about.
-- `day` is the caller-supplied UTC day, matching the free path: the authoritative clock is
-- the database's in the hosted deployment, and a delayed sweep must not extend a day.
CREATE TABLE gw_source_quota (
    owner_id  TEXT NOT NULL,
    day       TEXT NOT NULL,
    source    TEXT NOT NULL,
    used      INTEGER NOT NULL DEFAULT 0 CHECK (used >= 0),
    PRIMARY KEY (owner_id, day, source),
    FOREIGN KEY (owner_id) REFERENCES gw_tenants (owner_id) ON DELETE CASCADE
);
