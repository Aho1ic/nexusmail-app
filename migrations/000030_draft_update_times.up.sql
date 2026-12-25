-- Recording where a draft's remote copy is used to set updated_at to the time in seconds. Read as milliseconds that is
-- January 1970, and such drafts sorted last. The time of that push is the closest known.
UPDATE drafts SET updated_at = MAX(created_at, COALESCE(remote_updated_at, 0)) WHERE updated_at < 100000000000;
