-- Reverse of 000020_gateway_command_receipts.up.sql.
--
-- Dropping this table loses the applied-once guard, so a command still in flight on the control plane's
-- queue would be applied a second time after the rollback — the grant balance would grow twice for one
-- administrator action. The balance itself is not touched here: a rollback cannot refund a grant that was
-- already spent, and pretending otherwise would remove credit a user was told they had.
--
-- This is stated rather than silently tolerated because the safe direction depends on the deployment:
-- drain the control plane's pending commands before rolling this back.
DROP TABLE IF EXISTS gw_command_receipts;