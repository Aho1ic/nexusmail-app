import Foundation
import NexusCore

public struct Migration: Sendable {
    public let version: Int
    public let name: String
    public let upSQL: [String]
}

public struct MigrationRunner: Sendable {
    public static let allMigrations: [Migration] = [
        Migration(
            version: 1,
            name: "baseline_schema_and_fts",
            upSQL: [
                """
                CREATE TABLE IF NOT EXISTS profiles (
                    id TEXT PRIMARY KEY,
                    name TEXT NOT NULL,
                    kind TEXT NOT NULL,
                    created_at_ms INTEGER NOT NULL,
                    is_active INTEGER NOT NULL DEFAULT 1
                );
                """,
                """
                CREATE TABLE IF NOT EXISTS mail_accounts (
                    id TEXT PRIMARY KEY,
                    profile_id TEXT NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
                    provider TEXT NOT NULL,
                    credential_ref TEXT NOT NULL,
                    health TEXT NOT NULL DEFAULT 'healthy'
                );
                """,
                """
                CREATE TABLE IF NOT EXISTS folders (
                    id TEXT PRIMARY KEY,
                    profile_id TEXT NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    remote_folder TEXT NOT NULL,
                    uidvalidity INTEGER NOT NULL DEFAULT 0,
                    UNIQUE (account_id, remote_folder)
                );
                """,
                """
                CREATE TABLE IF NOT EXISTS messages (
                    id TEXT PRIMARY KEY,
                    profile_id TEXT NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    folder_id TEXT NOT NULL REFERENCES folders(id) ON DELETE CASCADE,
                    uid INTEGER NOT NULL,
                    from_addr TEXT NOT NULL,
                    subject TEXT NOT NULL,
                    snippet TEXT NOT NULL DEFAULT '',
                    received_at_ms INTEGER NOT NULL,
                    is_read INTEGER NOT NULL DEFAULT 0,
                    is_starred INTEGER NOT NULL DEFAULT 0,
                    revision INTEGER NOT NULL DEFAULT 1,
                    UNIQUE (folder_id, uid)
                );
                """,
                """
                CREATE TABLE IF NOT EXISTS drafts (
                    id TEXT PRIMARY KEY,
                    profile_id TEXT NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
                    account_id TEXT,
                    revision INTEGER NOT NULL DEFAULT 1,
                    base_revision INTEGER NOT NULL DEFAULT 0,
                    state TEXT NOT NULL DEFAULT 'draftSaved',
                    to_recipients TEXT NOT NULL DEFAULT '',
                    subject TEXT NOT NULL DEFAULT '',
                    body_text TEXT NOT NULL DEFAULT '',
                    updated_at_ms INTEGER NOT NULL
                );
                """,
                """
                CREATE TABLE IF NOT EXISTS attachments (
                    id TEXT PRIMARY KEY,
                    profile_id TEXT NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
                    draft_id TEXT REFERENCES drafts(id) ON DELETE CASCADE,
                    message_id TEXT REFERENCES messages(id) ON DELETE CASCADE,
                    filename TEXT NOT NULL,
                    size_bytes INTEGER NOT NULL,
                    hash TEXT NOT NULL,
                    durability TEXT NOT NULL DEFAULT 'durable',
                    file_path TEXT NOT NULL
                );
                """,
                """
                CREATE TABLE IF NOT EXISTS temp_mailboxes (
                    id TEXT PRIMARY KEY,
                    profile_id TEXT NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
                    address TEXT NOT NULL UNIQUE,
                    status TEXT NOT NULL,
                    accepted_count INTEGER NOT NULL DEFAULT 0,
                    max_messages INTEGER NOT NULL DEFAULT 3,
                    created_at_ms INTEGER NOT NULL,
                    accept_until_ms INTEGER NOT NULL,
                    read_until_ms INTEGER NOT NULL,
                    offline_read_lease_until_ms INTEGER NOT NULL,
                    policy_version TEXT NOT NULL DEFAULT 'free_daily_v1',
                    revision INTEGER NOT NULL DEFAULT 1
                );
                """,
                """
                CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
                    message_id UNINDEXED,
                    profile_id UNINDEXED,
                    subject,
                    snippet
                );
                """
            ]
        ),
        Migration(
            version: 2,
            name: "draft_envelope_and_send_outcome",
            upSQL: [
                "ALTER TABLE drafts ADD COLUMN cc_recipients TEXT NOT NULL DEFAULT '';",
                "ALTER TABLE drafts ADD COLUMN bcc_recipients TEXT NOT NULL DEFAULT '';",
                "ALTER TABLE drafts ADD COLUMN in_reply_to TEXT NOT NULL DEFAULT '';",
                "ALTER TABLE drafts ADD COLUMN references_json TEXT NOT NULL DEFAULT '[]';",
                "ALTER TABLE drafts ADD COLUMN outgoing_message_id TEXT NOT NULL DEFAULT '';",
                "ALTER TABLE drafts ADD COLUMN sent_archive_failed INTEGER NOT NULL DEFAULT 0;"
            ]
        ),
        Migration(
            version: 3,
            name: "draft_attachment_content_type",
            upSQL: [
                "ALTER TABLE attachments ADD COLUMN content_type TEXT NOT NULL DEFAULT 'application/octet-stream';",
                "CREATE INDEX IF NOT EXISTS attachments_draft ON attachments(draft_id) WHERE draft_id IS NOT NULL;"
            ]
        ),
        // Sync used to store the subject as the preview; a real preview is written once the body is fetched.
        Migration(
            version: 4,
            name: "message_preview_and_attachment_flag",
            upSQL: [
                "ALTER TABLE messages ADD COLUMN has_attachments INTEGER NOT NULL DEFAULT 0;",
                "UPDATE messages SET snippet = '' WHERE snippet = subject;"
            ]
        ),
        // A signature is local-only and goes with its account when the account is removed.
        Migration(
            version: 5,
            name: "account_signature",
            upSQL: [
                "ALTER TABLE mail_accounts ADD COLUMN signature TEXT NOT NULL DEFAULT '';"
            ]
        ),
        // Formatting and inline-image positions beside the plain body; a Content-ID marks an inline image.
        Migration(
            version: 6,
            name: "draft_rich_body_and_inline_images",
            upSQL: [
                "ALTER TABLE drafts ADD COLUMN body_rich TEXT NOT NULL DEFAULT '';",
                "ALTER TABLE attachments ADD COLUMN content_id TEXT NOT NULL DEFAULT '';"
            ]
        ),
        // The highest UID arrival rules have considered per folder; -1 until the folder's first sync sets it.
        Migration(
            version: 7,
            name: "folder_rules_mark",
            upSQL: [
                "ALTER TABLE folders ADD COLUMN rules_uid INTEGER NOT NULL DEFAULT -1;"
            ]
        ),
        // The name shown beside the address in From; local like the signature.
        Migration(
            version: 8,
            name: "account_display_name",
            upSQL: [
                "ALTER TABLE mail_accounts ADD COLUMN display_name TEXT NOT NULL DEFAULT '';"
            ]
        ),
        // The special-use role the server declared for a folder (RFC 6154), so a localized name such as "Gesendet" is
        // still the sent folder. Empty until the next sync lists the folder again.
        Migration(
            version: 9,
            name: "folder_special_use",
            upSQL: [
                "ALTER TABLE folders ADD COLUMN special_use TEXT NOT NULL DEFAULT '';"
            ]
        ),
        // The servers of a mailbox that is not a preset (provider "imap"), as MailServerSettings JSON. Empty for a
        // preset account, whose servers come from the preset.
        Migration(
            version: 10,
            name: "account_server_settings",
            upSQL: [
                "ALTER TABLE mail_accounts ADD COLUMN server_settings TEXT NOT NULL DEFAULT '';"
            ]
        ),
        // Folders the user makes on this device to file mail from any of their mailboxes. Local only: the mail stays
        // in its mailbox on the server, and an item goes when its message leaves the local cache.
        Migration(
            version: 11,
            name: "mail_collections",
            upSQL: [
                """
                CREATE TABLE mail_collections (
                    id TEXT PRIMARY KEY,
                    profile_id TEXT NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
                    name TEXT NOT NULL,
                    symbol TEXT NOT NULL DEFAULT 'folder.fill',
                    color TEXT NOT NULL DEFAULT '',
                    position INTEGER NOT NULL DEFAULT 0,
                    created_at_ms INTEGER NOT NULL
                );
                """,
                """
                CREATE TABLE mail_collection_items (
                    collection_id TEXT NOT NULL REFERENCES mail_collections(id) ON DELETE CASCADE,
                    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
                    added_at_ms INTEGER NOT NULL,
                    PRIMARY KEY (collection_id, message_id)
                );
                """,
                "CREATE INDEX idx_mail_collection_items_message ON mail_collection_items(message_id);"
            ]
        ),
        // Where each draft's copy sits in its account's Drafts mailbox, and the local revision that copy holds; plus
        // the copies still to remove there after a draft was sent or deleted here, kept until the server confirms.
        Migration(
            version: 12,
            name: "draft_remote_copies",
            upSQL: [
                """
                CREATE TABLE draft_remote (
                    draft_id TEXT PRIMARY KEY REFERENCES drafts(id) ON DELETE CASCADE,
                    account_id TEXT NOT NULL,
                    mailbox TEXT NOT NULL,
                    uid_validity INTEGER NOT NULL,
                    uid INTEGER NOT NULL,
                    synced_revision INTEGER NOT NULL
                );
                """,
                """
                CREATE TABLE draft_remote_removals (
                    message_id TEXT NOT NULL,
                    account_id TEXT NOT NULL,
                    PRIMARY KEY (message_id, account_id)
                );
                """
            ]
        ),
        // How far back each folder has been read page by page. "Load older" continues from here; the oldest cached
        // message may be a single old one that a server search or the starred view brought in.
        Migration(
            version: 13,
            name: "folder_paging_position",
            upSQL: [
                "ALTER TABLE folders ADD COLUMN paged_to_uid INTEGER NOT NULL DEFAULT 0;",
                "UPDATE folders SET paged_to_uid = COALESCE((SELECT MIN(uid) FROM messages WHERE folder_id = folders.id), 0);"
            ]
        ),
        // Things to do that the user took from a message. Local only; they go with their mailbox, and stay when the
        // message leaves the cache.
        Migration(
            version: 14,
            name: "mail_todos",
            upSQL: [
                """
                CREATE TABLE mail_todos (
                    id TEXT PRIMARY KEY,
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    message_id TEXT REFERENCES messages(id) ON DELETE SET NULL,
                    title TEXT NOT NULL,
                    due_at_ms INTEGER,
                    done_at_ms INTEGER,
                    created_at_ms INTEGER NOT NULL
                );
                """,
                "CREATE INDEX idx_mail_todos_message ON mail_todos(message_id);"
            ]
        ),
        // "稍后提醒": mail put away until a time, when it comes back to the inbox unread. Local only; a snooze goes with
        // its message when the message leaves the cache.
        Migration(
            version: 15,
            name: "mail_snoozes",
            upSQL: [
                """
                CREATE TABLE mail_snoozes (
                    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    until_ms INTEGER NOT NULL,
                    created_at_ms INTEGER NOT NULL
                );
                """,
                "CREATE INDEX idx_mail_snoozes_until ON mail_snoozes(until_ms);"
            ]
        ),
        // What "待回复" and reply tracking need from each header: its Message-ID and the one it answers, whether it
        // was addressed to the account (To, not a copy), answered (\Answered or sent from here), or list/machine mail.
        // Rows cached before this read as unknown (not addressed to the account) until the sync refreshes them.
        Migration(
            version: 16,
            name: "message_reply_headers",
            upSQL: [
                "ALTER TABLE messages ADD COLUMN header_message_id TEXT NOT NULL DEFAULT '';",
                "ALTER TABLE messages ADD COLUMN in_reply_to TEXT NOT NULL DEFAULT '';",
                "ALTER TABLE messages ADD COLUMN to_me INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE messages ADD COLUMN is_answered INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE messages ADD COLUMN is_bulk INTEGER NOT NULL DEFAULT 0;",
                "CREATE INDEX idx_messages_header_message_id ON messages(header_message_id);",
                "CREATE INDEX idx_messages_in_reply_to ON messages(in_reply_to);"
            ]
        ),
        // "没人回复就提醒我": a sent message to follow up on. The reminder is set when the provider accepts it and
        // stands until mail answering its Message-ID arrives. Local only, by the outbox record it was sent from.
        Migration(
            version: 17,
            name: "mail_followups",
            upSQL: [
                """
                CREATE TABLE mail_followups (
                    draft_id TEXT PRIMARY KEY,
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    message_id TEXT NOT NULL,
                    subject TEXT NOT NULL DEFAULT '',
                    recipients TEXT NOT NULL DEFAULT '',
                    days INTEGER NOT NULL,
                    sent_at_ms INTEGER,
                    remind_at_ms INTEGER
                );
                """,
                "CREATE INDEX idx_mail_followups_message ON mail_followups(message_id);"
            ]
        ),
        // "与 TA 的往来": who a message went to, so mail sent to a person can be found as well as mail from them. To and
        // Cc, lower-case bare addresses, stored as ",a,b," so a lookup is instr(recipients, ',' || address || ',')
        // (LIKE would read the _ that addresses often have as a wildcard). Rows cached before this read as unknown
        // ('') until the sync refreshes their headers.
        Migration(
            version: 18,
            name: "message_recipients",
            upSQL: [
                "ALTER TABLE messages ADD COLUMN recipients TEXT NOT NULL DEFAULT '';"
            ]
        ),
        // Aliases a mailbox sends from besides its own address, and which address a draft is from ('' is the
        // mailbox's own). An alias goes with its mailbox; at most one is the mailbox's default for new mail.
        Migration(
            version: 19,
            name: "mail_identities",
            upSQL: [
                """
                CREATE TABLE IF NOT EXISTS mail_identities (
                    id TEXT PRIMARY KEY,
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    address TEXT NOT NULL,
                    display_name TEXT NOT NULL DEFAULT '',
                    sort_order INTEGER NOT NULL DEFAULT 0,
                    is_default INTEGER NOT NULL DEFAULT 0,
                    created_at_ms INTEGER NOT NULL
                );
                """,
                "CREATE UNIQUE INDEX IF NOT EXISTS mail_identities_address ON mail_identities(account_id, lower(address));",
                "ALTER TABLE drafts ADD COLUMN from_address TEXT NOT NULL DEFAULT '';"
            ]
        ),
        // Where the folder stood at the last sync (UIDNEXT and the EXISTS count). When the count grows by less than
        // UIDNEXT did, mail left the folder elsewhere and the cache is checked past the newest page. 0 is unknown.
        Migration(
            version: 20,
            name: "folder_seen_position",
            upSQL: [
                "ALTER TABLE folders ADD COLUMN seen_uidnext INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE folders ADD COLUMN seen_messages INTEGER NOT NULL DEFAULT 0;"
            ]
        ),
        // An Outlook mailbox read over Microsoft Graph instead of IMAP ('graph'; '' is IMAP). Graph names a message by
        // an opaque id, the rest of the app by a UID: `graph_messages` gives each message seen in a folder a UID of its
        // own, newer mail above the folder's highest, older pages below its lowest (`GraphMailSession`).
        Migration(
            version: 21,
            name: "graph_receiving",
            upSQL: [
                "ALTER TABLE mail_accounts ADD COLUMN receiving TEXT NOT NULL DEFAULT '';",
                """
                CREATE TABLE IF NOT EXISTS graph_messages (
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    folder TEXT NOT NULL,
                    uid INTEGER NOT NULL,
                    graph_id TEXT NOT NULL,
                    received_ms INTEGER NOT NULL DEFAULT 0,
                    PRIMARY KEY (account_id, folder, uid),
                    UNIQUE (account_id, folder, graph_id)
                );
                """
            ]
        ),
        // A Graph message that leaves the folder keeps its row, marked `gone`, and `graph_folders` keeps the folder's
        // highest and lowest UID ever given, so no UID is ever given to a second message. Apart from 21, which a build
        // installed for testing already ran: its mappings seed the counters, so no UID it gave is given again.
        Migration(
            version: 22,
            name: "graph_uid_counters",
            upSQL: [
                "ALTER TABLE graph_messages ADD COLUMN gone INTEGER NOT NULL DEFAULT 0;",
                """
                CREATE TABLE IF NOT EXISTS graph_folders (
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    folder TEXT NOT NULL,
                    top_uid INTEGER NOT NULL,
                    bottom_uid INTEGER NOT NULL,
                    newest_ms INTEGER NOT NULL DEFAULT 0,
                    PRIMARY KEY (account_id, folder)
                );
                """,
                """
                INSERT OR IGNORE INTO graph_folders (account_id, folder, top_uid, bottom_uid, newest_ms)
                SELECT account_id, folder, MAX(uid), MIN(uid), MAX(received_ms) FROM graph_messages GROUP BY account_id, folder;
                """
            ]
        )
    ]

    public static func apply(db: SQLiteDatabase) throws {
        try db.execute(sql: """
            CREATE TABLE IF NOT EXISTS schema_migrations (
                version INTEGER PRIMARY KEY,
                name TEXT NOT NULL,
                applied_at_ms INTEGER NOT NULL
            );
        """)

        let appliedRows = try db.query(sql: "SELECT version FROM schema_migrations ORDER BY version ASC;")
        let appliedVersions = Set(appliedRows.compactMap { $0["version"] as? Int64 }.map { Int($0) })

        for migration in allMigrations {
            if appliedVersions.contains(migration.version) {
                continue
            }

            try db.transaction {
                for statement in migration.upSQL {
                    try db.execute(sql: statement)
                }
                let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
                try db.executeStatement(
                    sql: "INSERT INTO schema_migrations (version, name, applied_at_ms) VALUES (?, ?, ?);",
                    bindings: [Int64(migration.version), migration.name, nowMs]
                )
            }
        }
    }
}
