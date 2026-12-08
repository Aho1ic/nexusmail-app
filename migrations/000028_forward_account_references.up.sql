-- A forward action names its sending account by id inside actions_json, where no foreign key reaches. Deleting the
-- account left the id behind, and the accounts rebuilds (000004, 000022) could hand that id to the next account added,
-- which the rule then sent through (2026-12-01 R42). Two kinds of reference are removed here; the rule keeps its other
-- actions, and the editor asks for an account:
--   - the account no longer exists;
--   - the account was created after the rule was last saved, so the rule cannot have meant it.
UPDATE mail_policies SET
    actions_json = (
        SELECT json_group_array(json(CASE
            WHEN json_extract(value, '$.type') = 'forward'
                AND json_extract(value, '$.config.account_id') IS NOT NULL
                AND NOT EXISTS (
                    SELECT 1 FROM accounts
                    WHERE accounts.id = json_extract(value, '$.config.account_id')
                        AND accounts.created_at <= mail_policies.updated_at
                )
            THEN json_remove(value, '$.config.account_id') ELSE value END))
        FROM json_each(mail_policies.actions_json)
    ),
    revision = revision + 1
WHERE id IN (
    SELECT p.id
    FROM mail_policies p, json_each(CASE WHEN json_valid(p.actions_json) THEN p.actions_json ELSE '[]' END) action
    WHERE CASE WHEN action.type = 'object' THEN
        json_extract(action.value, '$.type') = 'forward'
        AND json_extract(action.value, '$.config.account_id') IS NOT NULL
        AND NOT EXISTS (
            SELECT 1 FROM accounts
            WHERE accounts.id = json_extract(action.value, '$.config.account_id') AND accounts.created_at <= p.updated_at
        )
    END
);
