-- Reverse of 000017_gateway_mailbox_allow_extension.up.sql. Dropping the column returns the
-- extend decision to the source-label check it replaced; no mailbox gains or loses its
-- recorded lifetime, and no content is touched.
ALTER TABLE gw_mailboxes DROP COLUMN allow_extension;
