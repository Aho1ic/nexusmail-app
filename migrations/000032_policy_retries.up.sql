-- Actions of a policy that failed in a way that may pass: what is left to do for one message, and nothing of it. An action
-- that succeeded is never here, so a retry cannot do it again. target is the chat of a Telegram action, one row for each,
-- and '' for the others. attempts counts the tries made; next_at is when the next one is due. started_at is set while one
-- runs: found set at start, the server went down in the middle of it, and nobody knows whether a forward went out. The
-- message or the policy going takes its rows along. Times are UTC Unix milliseconds.
CREATE TABLE policy_retries (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    message_id INTEGER NOT NULL,
    policy_id INTEGER NOT NULL,
    action_id TEXT NOT NULL,
    target TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL,
    next_at INTEGER NOT NULL,
    started_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    FOREIGN KEY (message_id) REFERENCES temp_messages(id) ON DELETE CASCADE,
    FOREIGN KEY (policy_id) REFERENCES mail_policies(id) ON DELETE CASCADE,
    UNIQUE (message_id, policy_id, action_id, target)
);
CREATE INDEX idx_policy_retries_due ON policy_retries(next_at, id);
CREATE INDEX idx_policy_retries_policy ON policy_retries(policy_id);
