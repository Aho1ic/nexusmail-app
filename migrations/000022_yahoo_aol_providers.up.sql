-- nexusmail:foreign_keys=off
--
-- Extend accounts.provider to admit yahoo and aol.
--
-- The same 12-step rebuild as 000004, for the same reason: SQLite cannot alter a
-- CHECK constraint. accounts is the parent of the mailboxes, messages and drafts
-- cascades, and with foreign keys on, the DROP TABLE below would empty them
-- (000004's header has the measurements). The directive on line 1 is what keeps
-- that from happening; do not remove it.
--
-- The column list, the other CHECKs and UNIQUE (provider, email) are copied
-- verbatim from 000004, the last migration that defined accounts. Ids carry over
-- unchanged so the children's account_id stays valid.

CREATE TABLE accounts_new (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    email TEXT NOT NULL COLLATE NOCASE,
    display_name TEXT NOT NULL DEFAULT '',
    provider TEXT NOT NULL CHECK (provider IN ('qq', '163', '126', 'gmail', 'outlook', 'icloud', 'yahoo', 'aol')),
    auth_type TEXT NOT NULL CHECK (auth_type IN ('password', 'oauth2')),
    username TEXT NOT NULL,
    imap_host TEXT NOT NULL,
    imap_port INTEGER NOT NULL DEFAULT 993 CHECK (imap_port BETWEEN 1 AND 65535),
    imap_tls_mode TEXT NOT NULL DEFAULT 'implicit' CHECK (imap_tls_mode IN ('implicit', 'starttls')),
    smtp_host TEXT NOT NULL,
    smtp_port INTEGER NOT NULL CHECK (smtp_port BETWEEN 1 AND 65535),
    smtp_tls_mode TEXT NOT NULL CHECK (smtp_tls_mode IN ('implicit', 'starttls')),
    secret_ciphertext BLOB NOT NULL,
    status TEXT NOT NULL DEFAULT 'disconnected' CHECK (status IN (
        'disconnected', 'connecting', 'syncing', 'connected', 'backoff', 'auth_error', 'error'
    )),
    last_error TEXT,
    last_connected_at INTEGER,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    UNIQUE (provider, email)
);

INSERT INTO accounts_new (
    id, email, display_name, provider, auth_type, username,
    imap_host, imap_port, imap_tls_mode, smtp_host, smtp_port, smtp_tls_mode,
    secret_ciphertext, status, last_error, last_connected_at, created_at, updated_at
)
SELECT
    id, email, display_name, provider, auth_type, username,
    imap_host, imap_port, imap_tls_mode, smtp_host, smtp_port, smtp_tls_mode,
    secret_ciphertext, status, last_error, last_connected_at, created_at, updated_at
FROM accounts;

DROP TABLE accounts;

ALTER TABLE accounts_new RENAME TO accounts;
