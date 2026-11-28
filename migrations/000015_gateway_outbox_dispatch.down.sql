-- Reverse of 000015_gateway_outbox_dispatch.up.sql.
--
-- Rolling back loses the lease, so `next_attempt_at_ms IS NULL` is read as "due" and every
-- still-pending row becomes immediately claimable again. That direction is the safe one:
-- it can only cause an extra delivery attempt of an event carrying ids and no content,
-- never a lost one. The undelivered rows themselves stay, because a rollback of the
-- dispatcher's bookkeeping must not delete a fact the deployment still owes its clients.

DROP INDEX IF EXISTS idx_gw_event_outbox_due;
CREATE INDEX IF NOT EXISTS idx_gw_event_outbox_pending ON gw_event_outbox (dispatched_at_ms, id);

ALTER TABLE gw_event_outbox DROP COLUMN next_attempt_at_ms;