-- Migration 000006 rollback: drop triggers, FTS virtual tables, and temp tables in dependency reverse order.

DROP TRIGGER IF EXISTS temp_messages_fts_au;
DROP TRIGGER IF EXISTS temp_messages_fts_ad;
DROP TRIGGER IF EXISTS temp_messages_fts_ai;
DROP TABLE IF EXISTS temp_message_fts;

DROP TRIGGER IF EXISTS temp_system_logs_fts_ad;
DROP TRIGGER IF EXISTS temp_system_logs_fts_ai;
DROP TABLE IF EXISTS temp_system_log_fts;

DROP TABLE IF EXISTS public_shares;
DROP TABLE IF EXISTS temp_messages;
DROP TABLE IF EXISTS temp_mailboxes;
DROP TABLE IF EXISTS temp_domains;

DROP TABLE IF EXISTS mail_policies;
DROP TABLE IF EXISTS temp_system_logs;
