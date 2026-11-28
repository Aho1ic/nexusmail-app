-- Durable dispatch state for gw_event_outbox (§9.4, §13.5).
--
-- 000010 created the outbox and its `dispatched_at_ms`/`attempt` columns but nothing
-- drained it: a crash between the committed accept and the in-process broadcast left the
-- event permanently unannounced, which is exactly the case the outbox exists for. One
-- column is what the dispatcher was missing.
--
-- `next_attempt_at_ms` is the lease. A claim pushes it to now + lease, so a second worker
-- skips the row and a worker that dies mid-dispatch leaves it claimable once the lease
-- expires — the recovery path and the retry cadence in one value. Because it is a column
-- rather than process state, a restart resumes the schedule instead of immediately
-- re-delivering every leased row.
--
-- There is deliberately no last_error column. A delivery attempt on this path has exactly
-- one failure mode — the process died holding the claim — and that leaves no per-row
-- reason to record. The retry ceiling is expressed by `attempt`, which the claim already
-- maintains, so a row that exhausts its attempts is simply never handed out again.

ALTER TABLE gw_event_outbox ADD COLUMN next_attempt_at_ms INTEGER;

-- A pre-existing row predates the column, so it is due immediately rather than invisible.
UPDATE gw_event_outbox SET next_attempt_at_ms = occurred_at_ms WHERE next_attempt_at_ms IS NULL;

-- The claim selects the oldest due rows, so the index is on the deadline rather than the
-- dispatch time: `dispatched_at_ms` is NULL for every undelivered row and cannot order them.
DROP INDEX IF EXISTS idx_gw_event_outbox_pending;
CREATE INDEX idx_gw_event_outbox_due ON gw_event_outbox (next_attempt_at_ms, id);

-- The `kind` column holds the event name the client is delivered, so the durable row and
-- the in-process broadcast must spell it identically. They did not: the accept transaction
-- wrote the internal name `message.received` while the live path published
-- `TEMP_MAIL_RECEIVED`, and every client filters the stream against an allowlist of the
-- latter. A replayed event would therefore have been delivered and then silently dropped by
-- the client, which is indistinguishable from the outage this dispatcher exists to fix.
UPDATE gw_event_outbox SET kind = 'TEMP_MAIL_RECEIVED' WHERE kind = 'message.received';