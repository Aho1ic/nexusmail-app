-- Reserved content budget on the mailbox row (§9.1). Recorded on the mailbox so
-- the read path can state what the box was allowed to hold without re-deriving it
-- from the reservation table, and so a mailbox released at window end keeps the
-- number that produced the reservation.

ALTER TABLE gw_mailboxes ADD COLUMN reserved_bytes INTEGER NOT NULL DEFAULT 0;
