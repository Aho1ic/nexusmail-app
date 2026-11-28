-- Reverse of 000014_gateway_ledger_guard.up.sql.
--
-- Dropping the guard table loses only the conservative-mode flag. The counters it protects (gw_free_quota,
-- gw_grant_balance) are untouched, so a rollback cannot refund a unit — which is the property that matters if this
-- migration is ever rolled back during an incident.

DROP TABLE IF EXISTS gw_ledger_guard;