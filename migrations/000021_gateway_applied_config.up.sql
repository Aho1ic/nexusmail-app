-- The versions of the control plane's configuration this node has applied (§17.3, §13.5).
--
-- §17.3's sequence ends in "各节点 ACK": a version is published centrally and each node reports that it is
-- running it. §13.5 gives the reason a node must hold its own record rather than trusting what it was told —
-- "陈旧配置/签名无效应保守拒绝新分配" — so this table is the node's memory of what it accepted, the signature it
-- accepted it under, and when.
--
-- Three properties are the design:
--
--   - **Verified before stored.** A row exists only because the signature was checked over the version's exact
--     bytes. Verification happens in the client, not here, and this table is what makes the check durable: a
--     process that restarted has no in-memory copy, and re-fetching to find out would leave it running on an
--     unverified document for the duration of a network call.
--   - **The body is stored as the bytes that were signed**, not as parsed JSON. The signature covers those
--     bytes; re-marshalling parsed JSON would change key order and whitespace, and the stored copy would no
--     longer verify against its own signature — the defect the control plane's own storage had, found by
--     verifying against what the database returned.
--   - **A node reports a version; the control plane decides.** `acked_version` and `acked_at_ms` record what this
--     node last told the control plane, including a failure to reach it. A node that applied a version and could
--     not deliver its acknowledgement must not forget that it owes one, or a rollout would wait forever on a
--     node that is in fact up to date.
CREATE TABLE gw_applied_config (
    -- The configuration kind, e.g. "routes". A node holds one version per kind, which is the primary key.
    kind             TEXT PRIMARY KEY,
    version          BIGINT NOT NULL,
    -- The document exactly as signed. TEXT rather than a JSON column: the verification is over bytes.
    body             TEXT NOT NULL,
    signature        TEXT NOT NULL,
    applied_at_ms    BIGINT NOT NULL,
    -- What this node last told the control plane, and when. Zero means it has applied a version it has not yet
    -- acknowledged, which is the state a retrying worker produces.
    acked_version    BIGINT NOT NULL DEFAULT 0,
    acked_at_ms      BIGINT NOT NULL DEFAULT 0
);