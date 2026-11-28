-- Reverse of 000016_gateway_source_quota.up.sql.
--
-- Dropping this table loses only the per-day paid counters. It cannot refund or double-charge
-- anything: the mailboxes that were created stay, and the accounting rows in gw_quota_ledger
-- (which record what happened) are untouched. A rollback therefore leaves the deployment
-- unable to enforce the paid daily allowance until it is re-applied — which is the safe
-- direction, since the pre-T57 state was no paid enforcement at all.
DROP TABLE IF EXISTS gw_source_quota;
