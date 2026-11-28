-- Reverse of 000018_gateway_message_content_bytes.up.sql. Dropping the column loses an
-- observation about stored messages, never a message itself.
ALTER TABLE gw_messages DROP COLUMN content_bytes;
