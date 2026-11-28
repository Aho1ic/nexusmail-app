-- SQLite supports DROP COLUMN (3.35+); the runner restores foreign_keys around
-- migrations, so a rollback here is a real schema change rather than a no-op.
ALTER TABLE gw_mailboxes DROP COLUMN reserved_bytes;
