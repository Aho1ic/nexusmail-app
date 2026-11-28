-- The per-mailbox byte ceilings, frozen at creation (§9.1, DEC-32, T57).
--
-- The paid tier's whole value proposition is bytes (DEC-27: 单封 8 MiB / 单附件 4 MiB against the
-- free tier's 2 MiB / 1 MiB). But the receive path enforced bytes with two global constants in
-- internal/mail — `maxParsedMessageBytes` and `maxParsedPartBytes` — so a paid mailbox received
-- exactly what a free one did. The approved numbers were therefore unimplemented: a plan that
-- promised more memory was selling something the runtime did not deliver.
--
-- These columns live on the mailbox rather than being looked up from the plan at receive time for
-- the same reason `allow_extension` does (§11.7): the mailbox's promise is a *snapshot*. A message
-- arriving two days into a mailbox's life must be accepted or refused by what was promised when it
-- was created, not by a plan an operator may have edited since.
--
-- The defaults are the free tier's approved values, so a pre-existing row keeps the behaviour it
-- actually had. `0` is deliberately not used as "unlimited" here: an unset ceiling that meant
-- unlimited would be a way to bypass the bound by leaving a column unwritten.
ALTER TABLE gw_mailboxes ADD COLUMN max_message_bytes INTEGER NOT NULL DEFAULT 2097152;
ALTER TABLE gw_mailboxes ADD COLUMN max_attachment_bytes INTEGER NOT NULL DEFAULT 1048576;
