-- A draft's remote copy is named by its mailbox, UIDVALIDITY and UID together. The
-- unique index left UIDVALIDITY out, so after a Drafts folder was rebuilt a new
-- message reusing an old UID could not be stored beside the draft still bound to the
-- old one, and the reconcile fallback matched the two as one draft (2026-12-01 R10).
DROP INDEX IF EXISTS idx_drafts_remote_uid;
CREATE UNIQUE INDEX idx_drafts_remote_uid ON drafts(remote_mailbox_id, remote_uid_validity, remote_uid)
    WHERE remote_mailbox_id IS NOT NULL AND remote_uid_validity IS NOT NULL AND remote_uid IS NOT NULL;
