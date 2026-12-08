CREATE TABLE gw_idempotency_old (
    owner_id      TEXT NOT NULL,
    idem_key      TEXT NOT NULL,
    mailbox_id    INTEGER NOT NULL,
    created_at_ms INTEGER NOT NULL,
    PRIMARY KEY (owner_id, idem_key),
    FOREIGN KEY (mailbox_id, owner_id) REFERENCES gw_mailboxes (id, owner_id) ON DELETE CASCADE
);
INSERT INTO gw_idempotency_old (owner_id, idem_key, mailbox_id, created_at_ms)
SELECT owner_id, idem_key, mailbox_id, created_at_ms FROM gw_idempotency WHERE mailbox_id IS NOT NULL;
DROP TABLE gw_idempotency;
ALTER TABLE gw_idempotency_old RENAME TO gw_idempotency;
