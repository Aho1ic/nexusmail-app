-- Which mailboxes a personal API token is for: space-separated ids of accounts and of temporary mailboxes, empty for
-- all. Ids are never used twice (AUTOINCREMENT), so a mailbox made later cannot come under an old token.
ALTER TABLE api_tokens ADD COLUMN account_ids TEXT NOT NULL DEFAULT '';
ALTER TABLE api_tokens ADD COLUMN temp_mailbox_ids TEXT NOT NULL DEFAULT '';
