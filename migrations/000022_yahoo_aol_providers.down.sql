-- nexusmail:foreign_keys=off
--
-- Narrow accounts.provider back to the six values of 000004.
--
-- Same rebuild and same directive as the up migration. This fails on a database
-- that holds a yahoo or aol account, which is the honest outcome: the narrower
-- CHECK cannot describe those rows, and deleting them (with their mail, through
-- the cascade this directive exists to avoid) would be worse. Remove those
-- accounts first if the constraint really has to be narrowed.

CREATE TABLE accounts_old (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    email TEXT NOT NULL COLLATE NOCASE,
    display_name TEXT NOT NULL DEFAULT '',
    provider TEXT NOT NULL CHECK (provider IN ('qq', '163', '126', 'gmail', 'outlook', 'icloud')),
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

INSERT INTO accounts_old (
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

ALTER TABLE accounts_old RENAME TO accounts;
