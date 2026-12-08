-- Reverse of 000024_drafts_remote_uid_epoch.up.sql. Restoring the narrower index fails
-- if two drafts already share a mailbox and UID across epochs; release the older
-- binding first in that case.
DROP INDEX IF EXISTS idx_drafts_remote_uid;
CREATE UNIQUE INDEX idx_drafts_remote_uid ON drafts(remote_mailbox_id, remote_uid)
    WHERE remote_mailbox_id IS NOT NULL AND remote_uid IS NOT NULL;
