DROP INDEX IF EXISTS idx_gw_messages_raw_blob;
DROP INDEX IF EXISTS idx_gw_event_outbox_pending;
DROP TABLE IF EXISTS gw_event_outbox;
DROP TABLE IF EXISTS gw_capacity_counters;
DROP TABLE IF EXISTS gw_capacity_reservations;
DROP INDEX IF EXISTS idx_gw_quota_ledger_owner_day;
DROP TABLE IF EXISTS gw_quota_ledger;
DROP TABLE IF EXISTS gw_inbound_receipts;
-- The up migration adds gw_messages.raw_blob_id; a rollback must remove it too, or
-- the SQLite and PostgreSQL schemas drift and a re-applied 000010 fails on a
-- duplicate column.
ALTER TABLE gw_messages DROP COLUMN raw_blob_id;
