DROP INDEX IF EXISTS idx_gw_messages_mailbox_id;
ALTER TABLE gw_messages DROP COLUMN snippet;
ALTER TABLE gw_messages DROP COLUMN otp_codes;
ALTER TABLE gw_messages DROP COLUMN attachments_json;
ALTER TABLE gw_messages DROP COLUMN body_text;
ALTER TABLE gw_messages DROP COLUMN body_html;
ALTER TABLE gw_messages DROP COLUMN is_read;
ALTER TABLE gw_messages DROP COLUMN is_starred;
ALTER TABLE gw_messages DROP COLUMN to_addr;
