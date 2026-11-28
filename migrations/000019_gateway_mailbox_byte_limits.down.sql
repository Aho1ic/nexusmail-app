-- Reverse of 000019_gateway_mailbox_byte_limits.up.sql. Dropping the columns returns enforcement to
-- the global parser constants (2 MiB / 4 MiB), which is a *looser* per-message ceiling than the free
-- default this migration writes, not a stricter one: no mailbox gains content it did not have, and
-- no stored message is affected.
ALTER TABLE gw_mailboxes DROP COLUMN max_attachment_bytes;
ALTER TABLE gw_mailboxes DROP COLUMN max_message_bytes;
