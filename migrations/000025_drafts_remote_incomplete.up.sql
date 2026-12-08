-- A draft imported from the provider's Drafts folder keeps recipients, subject and
-- text only. One whose copy there has attachments, or a body too large to fetch
-- inline, is marked so the web client shows it without saving, syncing or sending
-- a version with that content missing (2026-12-01 R02). The import is incremental,
-- so drafts imported before this column stay unmarked; for them the protection is
-- the client's: opening a draft no longer saves it unless the person edits it.
ALTER TABLE drafts ADD COLUMN remote_incomplete INTEGER NOT NULL DEFAULT 0 CHECK (remote_incomplete IN (0, 1));
