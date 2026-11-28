-- Read-path fields for gateway messages (§12.2, T29).
--
-- The message row previously carried only what the atomic accept transaction needs
-- (dedup key, sender, subject, raw blob id). Serving a mailbox from the API needs the
-- flags and the derived content the client renders, and those have to live on the row
-- so an owner-scoped query can filter and paginate them instead of scanning blobs.
--
-- snippet/otp_codes/attachments are derived from the raw MIME at accept time. They
-- are stored rather than recomputed per request because recomputing means parsing the
-- blob on every list call, and the derivation is exactly what the accept already did.
--
-- is_starred has no writer yet: the v1 gateway surface only exposes is_read, and
-- inventing a setter would be beyond this task. The column exists so the v2 read path
-- can report the field the contract requires, and so a later task sets a value rather
-- than migrating a schema.

ALTER TABLE gw_messages ADD COLUMN snippet TEXT NOT NULL DEFAULT '';
ALTER TABLE gw_messages ADD COLUMN otp_codes TEXT NOT NULL DEFAULT '[]';
ALTER TABLE gw_messages ADD COLUMN attachments_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE gw_messages ADD COLUMN body_text TEXT NOT NULL DEFAULT '';
ALTER TABLE gw_messages ADD COLUMN body_html TEXT NOT NULL DEFAULT '';
ALTER TABLE gw_messages ADD COLUMN is_read INTEGER NOT NULL DEFAULT 0;
ALTER TABLE gw_messages ADD COLUMN is_starred INTEGER NOT NULL DEFAULT 0;
ALTER TABLE gw_messages ADD COLUMN to_addr TEXT NOT NULL DEFAULT '';

-- The list path is always (mailbox, newest first) and cursor-paginated by id, so the
-- index matches the ORDER BY rather than sorting at read time.
CREATE INDEX idx_gw_messages_mailbox_id ON gw_messages (mailbox_id, id DESC);
