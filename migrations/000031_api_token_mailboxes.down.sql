-- A token that was for some mailboxes only must not become one for all of them.
DELETE FROM api_tokens WHERE account_ids != '' OR temp_mailbox_ids != '';
ALTER TABLE api_tokens DROP COLUMN temp_mailbox_ids;
ALTER TABLE api_tokens DROP COLUMN account_ids;
