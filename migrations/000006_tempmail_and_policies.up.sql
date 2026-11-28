-- Migration 000006: TempMail Gateway and policy engine tables with dedicated FTS5.

CREATE TABLE temp_domains (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    domain TEXT NOT NULL COLLATE NOCASE UNIQUE,          -- example.com or *.example.com
    base_domain TEXT NOT NULL COLLATE NOCASE,
    kind TEXT NOT NULL CHECK (kind IN ('exact', 'wildcard')),
    ingress TEXT NOT NULL DEFAULT 'direct' CHECK (ingress IN ('direct', 'cloudflare')),
    -- suspended is set by the health checker and can auto-recover; disabled is only set by the user.
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'active', 'suspended', 'disabled')),
    supports_single INTEGER NOT NULL DEFAULT 0 CHECK (supports_single IN (0, 1)),
    supports_wildcard INTEGER NOT NULL DEFAULT 0 CHECK (supports_wildcard IN (0, 1)),
    catch_all INTEGER NOT NULL DEFAULT 0 CHECK (catch_all IN (0, 1)),
    mx_hosts_json TEXT NOT NULL DEFAULT '[]',
    consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    last_checked_at INTEGER,
    next_check_at INTEGER,
    last_inbound_at INTEGER,
    last_error TEXT,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX idx_temp_domains_due ON temp_domains(status, next_check_at);

CREATE TABLE temp_mailboxes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    domain_id INTEGER NOT NULL,
    local_part TEXT NOT NULL COLLATE NOCASE,
    address TEXT NOT NULL COLLATE NOCASE UNIQUE,         -- full address for hot-path inbound matching
    source TEXT NOT NULL DEFAULT 'manual' CHECK (source IN ('manual', 'random', 'catch_all', 'api')),
    label TEXT NOT NULL DEFAULT '',
    expires_at INTEGER,                                  -- NULL = permanent/pinned mailbox
    extend_count INTEGER NOT NULL DEFAULT 0 CHECK (extend_count >= 0),
    last_message_at INTEGER,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    FOREIGN KEY (domain_id) REFERENCES temp_domains(id) ON DELETE RESTRICT
);
CREATE INDEX idx_temp_mailboxes_expiry ON temp_mailboxes(expires_at) WHERE expires_at IS NOT NULL;
CREATE INDEX idx_temp_mailboxes_domain ON temp_mailboxes(domain_id);

CREATE TABLE temp_messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    mailbox_id INTEGER NOT NULL,
    dedupe_key BLOB NOT NULL,                            -- sha256(raw) matching blob digest
    rfc_message_id TEXT,
    envelope_from TEXT NOT NULL DEFAULT '',
    sender TEXT NOT NULL DEFAULT '',
    from_json TEXT NOT NULL DEFAULT '[]',
    recipients TEXT NOT NULL DEFAULT '',
    subject TEXT NOT NULL DEFAULT '',
    snippet TEXT NOT NULL DEFAULT '',
    body_text TEXT NOT NULL DEFAULT '',
    body_html TEXT NOT NULL DEFAULT '',                  -- server-sanitized HTML
    otp_code TEXT,                                       -- computed on inbound ingest
    attachments_json TEXT NOT NULL DEFAULT '[]',         -- [{index, filename, content_type, size_bytes, content_id?}]
    has_attachments INTEGER NOT NULL DEFAULT 0 CHECK (has_attachments IN (0, 1)),
    raw_blob_id INTEGER NOT NULL,
    size_bytes INTEGER NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    ingress TEXT NOT NULL CHECK (ingress IN ('webhook', 'deliver', 'lmtp')),
    is_read INTEGER NOT NULL DEFAULT 0 CHECK (is_read IN (0, 1)),
    loop_detected INTEGER NOT NULL DEFAULT 0 CHECK (loop_detected IN (0, 1)),
    received_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    FOREIGN KEY (mailbox_id) REFERENCES temp_mailboxes(id) ON DELETE CASCADE,
    -- RESTRICT: raw is the single copy of inbound temp mail
    FOREIGN KEY (raw_blob_id) REFERENCES blob_objects(id) ON DELETE RESTRICT,
    UNIQUE (mailbox_id, dedupe_key)
);
CREATE INDEX idx_temp_messages_mailbox_feed ON temp_messages(mailbox_id, received_at DESC, id DESC);
CREATE INDEX idx_temp_messages_feed ON temp_messages(received_at DESC, id DESC);
CREATE INDEX idx_temp_messages_raw_blob ON temp_messages(raw_blob_id);

CREATE VIRTUAL TABLE temp_message_fts USING fts5(
    subject, sender, recipients, body_text,
    content='temp_messages', content_rowid='id',
    tokenize="unicode61 remove_diacritics 2", prefix='2 1'
);
CREATE TRIGGER temp_messages_fts_ai AFTER INSERT ON temp_messages BEGIN
    INSERT INTO temp_message_fts(rowid, subject, sender, recipients, body_text)
    VALUES (new.id, new.subject, new.sender, new.recipients, new.body_text);
END;
CREATE TRIGGER temp_messages_fts_ad AFTER DELETE ON temp_messages BEGIN
    INSERT INTO temp_message_fts(temp_message_fts, rowid, subject, sender, recipients, body_text)
    VALUES ('delete', old.id, old.subject, old.sender, old.recipients, old.body_text);
END;
CREATE TRIGGER temp_messages_fts_au AFTER UPDATE OF subject, sender, recipients, body_text ON temp_messages BEGIN
    INSERT INTO temp_message_fts(temp_message_fts, rowid, subject, sender, recipients, body_text)
    VALUES ('delete', old.id, old.subject, old.sender, old.recipients, old.body_text);
    INSERT INTO temp_message_fts(rowid, subject, sender, recipients, body_text)
    VALUES (new.id, new.subject, new.sender, new.recipients, new.body_text);
END;

CREATE TABLE mail_policies (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    position INTEGER NOT NULL DEFAULT 0,
    condition_mode TEXT NOT NULL DEFAULT 'all' CHECK (condition_mode IN ('all', 'any')),
    conditions_json TEXT NOT NULL DEFAULT '[]',
    actions_json TEXT NOT NULL DEFAULT '[]',             -- contains no secrets
    secrets_ciphertext BLOB,                             -- sealed with cryptobox {action_id: {...secrets}}
    stop_on_match INTEGER NOT NULL DEFAULT 0 CHECK (stop_on_match IN (0, 1)),
    revision INTEGER NOT NULL DEFAULT 1,
    last_run_at INTEGER,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX idx_mail_policies_order ON mail_policies(enabled, position, id);

CREATE TABLE public_shares (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL CHECK (kind IN ('temp_message', 'temp_mailbox')),
    token_hash BLOB NOT NULL UNIQUE,                     -- sha256(token), plaintext only returned on create/rotate
    token_prefix TEXT NOT NULL,                          -- first 6 chars for display in list
    temp_message_id INTEGER,
    temp_mailbox_id INTEGER,
    expires_at INTEGER,                                  -- NULL = bound to target lifespan
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    FOREIGN KEY (temp_message_id) REFERENCES temp_messages(id) ON DELETE CASCADE,
    FOREIGN KEY (temp_mailbox_id) REFERENCES temp_mailboxes(id) ON DELETE CASCADE,
    CHECK ((kind = 'temp_message' AND temp_message_id IS NOT NULL AND temp_mailbox_id IS NULL)
        OR (kind = 'temp_mailbox' AND temp_mailbox_id IS NOT NULL AND temp_message_id IS NULL))
);
CREATE INDEX idx_public_shares_expiry ON public_shares(expires_at) WHERE expires_at IS NOT NULL;
CREATE INDEX idx_public_shares_message ON public_shares(temp_message_id);
CREATE INDEX idx_public_shares_mailbox ON public_shares(temp_mailbox_id);

CREATE TABLE temp_system_logs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    module TEXT NOT NULL CHECK (module IN ('inbound', 'mailbox', 'policy', 'domain', 'cleaner', 'share')),
    level TEXT NOT NULL CHECK (level IN ('info', 'warn', 'error')),
    action TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT '',                      -- ok / failed / skipped / rate_limited / dropped ...
    target TEXT NOT NULL DEFAULT '',                      -- address, domain, policy name; never body, OTP, attachment name, token
    message TEXT NOT NULL DEFAULT '',
    ref_type TEXT,
    ref_id INTEGER,
    created_at INTEGER NOT NULL
);
CREATE INDEX idx_temp_system_logs_feed ON temp_system_logs(created_at DESC, id DESC);
CREATE INDEX idx_temp_system_logs_module ON temp_system_logs(module, created_at DESC, id DESC);

CREATE VIRTUAL TABLE temp_system_log_fts USING fts5(
    action, target, message,
    content='temp_system_logs', content_rowid='id',
    tokenize="unicode61 remove_diacritics 2", prefix='2 1'
);
CREATE TRIGGER temp_system_logs_fts_ai AFTER INSERT ON temp_system_logs BEGIN
    INSERT INTO temp_system_log_fts(rowid, action, target, message) VALUES (new.id, new.action, new.target, new.message);
END;
CREATE TRIGGER temp_system_logs_fts_ad AFTER DELETE ON temp_system_logs BEGIN
    INSERT INTO temp_system_log_fts(temp_system_log_fts, rowid, action, target, message)
    VALUES ('delete', old.id, old.action, old.target, old.message);
END;
