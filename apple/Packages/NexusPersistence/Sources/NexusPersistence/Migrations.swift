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
        ),
        // A mailbox read over POP3 ('pop3'). The server has one maildrop and no flags, so what the device keeps is
        // the mailbox itself, not a cache of it (`POP3MailSession`): `pop3_messages` maps each UIDL to a UID for good
        // (a row stays after the message leaves the server or the device, so no UID or download repeats), and holds
        // the header, the flags and the local folder. `pop3_pending_deletes` are DELEs not yet committed by a QUIT.
        Migration(
            version: 23,
            name: "pop3_receiving",
            upSQL: [
                """
                CREATE TABLE IF NOT EXISTS pop3_messages (
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    uidl TEXT NOT NULL,
                    uid INTEGER NOT NULL,
                    folder TEXT NOT NULL DEFAULT 'INBOX',
                    size INTEGER NOT NULL DEFAULT 0,
                    first_seen_ms INTEGER NOT NULL,
                    moved_ms INTEGER NOT NULL DEFAULT 0,
                    header_json TEXT NOT NULL DEFAULT '',
                    is_read INTEGER NOT NULL DEFAULT 0,
                    is_starred INTEGER NOT NULL DEFAULT 0,
                    is_answered INTEGER NOT NULL DEFAULT 0,
                    raw_stored INTEGER NOT NULL DEFAULT 0,
                    server_gone_ms INTEGER NOT NULL DEFAULT 0,
                    purged INTEGER NOT NULL DEFAULT 0,
                    PRIMARY KEY (account_id, uidl),
                    UNIQUE (account_id, uid)
                );
                """,
                "CREATE INDEX IF NOT EXISTS pop3_messages_folder ON pop3_messages(account_id, folder, purged, uid);",
                """
                CREATE TABLE IF NOT EXISTS pop3_state (
                    account_id TEXT PRIMARY KEY REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    top_uid INTEGER NOT NULL,
                    bottom_uid INTEGER NOT NULL,
                    first_sync_done INTEGER NOT NULL DEFAULT 0
                );
                """,
                """
                CREATE TABLE IF NOT EXISTS pop3_pending_deletes (
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    uidl TEXT NOT NULL,
                    requested_ms INTEGER NOT NULL,
                    PRIMARY KEY (account_id, uidl)
                );
                """
            ]
        ),
        // A POP3 message's Message-ID, angle brackets included, so the copy of a sent message that comes back to the
        // inbox ("Bcc yourself") is known for the one already in Sent. The sending device files its own copy with the
        // UIDL "sent <Message-ID>", which no server gives (a UIDL has no spaces).
        Migration(
            version: 24,
            name: "pop3_message_ids",
            upSQL: [
                "ALTER TABLE pop3_messages ADD COLUMN message_id TEXT NOT NULL DEFAULT '';",
                "CREATE INDEX IF NOT EXISTS pop3_messages_message_id ON pop3_messages(account_id, message_id);"
            ]
        ),
        // When each of a POP3 message's read mark, star, folder and removal from the device last changed here (0:
        // never), so the devices sharing the account through iCloud Keychain can each keep the latest
        // (`POP3SharedState`).
        Migration(
            version: 25,
            name: "pop3_change_times",
            upSQL: [
                "ALTER TABLE pop3_messages ADD COLUMN read_ms INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE pop3_messages ADD COLUMN starred_ms INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE pop3_messages ADD COLUMN folder_ms INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE pop3_messages ADD COLUMN purged_ms INTEGER NOT NULL DEFAULT 0;"
            ]
        ),
        // When a POP3 message was first known to be answered here (0: not answered, or answered before this column),
        // so a reply sent from one device takes the message out of "待回复" on the others. The mark only turns on.
        // And "download all old mail": whether the person asked for it (until it is done or stopped), and what the
        // last batch counted on the server, so the account page shows progress without logging in.
        Migration(
            version: 26,
            name: "pop3_answers_and_full_download",
            upSQL: [
                "ALTER TABLE pop3_messages ADD COLUMN answered_ms INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE pop3_state ADD COLUMN download_wanted INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE pop3_state ADD COLUMN download_total INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE pop3_state ADD COLUMN download_done INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE pop3_state ADD COLUMN download_large INTEGER NOT NULL DEFAULT 0;"
            ]
        ),
        // The inbox category the engine read from the header ('' primary, 'subscription', 'notification'). NULL for
        // rows cached before it, or from an engine that does not say: the list estimates those from is_bulk and the
        // sender (`PersonalMailCategorySQL.expression`) until the next header refresh fills the column.
        Migration(
            version: 27,
            name: "message_categories",
            upSQL: [
                "ALTER TABLE messages ADD COLUMN category TEXT;"
            ]
        ),
        // "AI 批注": what the assistant made of a message (`MailAnnotation` as JSON), on this device only. It goes with
        // its message and its mailbox. `hidden` is the person's "隐藏这封的批注". And how many messages the person's own
        // service annotated each local day, for the daily limit; Apple's on-device model is not counted.
        Migration(
            version: 28,
            name: "mail_annotations",
            upSQL: [
                """
                CREATE TABLE mail_annotations (
                    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    priority TEXT NOT NULL,
                    body_json TEXT NOT NULL,
                    hidden INTEGER NOT NULL DEFAULT 0,
                    created_at_ms INTEGER NOT NULL
                );
                """,
                "CREATE INDEX idx_mail_annotations_priority ON mail_annotations(priority);",
                "CREATE TABLE mail_annotation_usage (day TEXT PRIMARY KEY, count INTEGER NOT NULL);"
            ]
        ),
        // "发票台账": invoices read from attachments on this device, one per invoice number. The message may leave the
        // cache and the invoice stays (the file is then gone); removing the mailbox removes its invoices. `edited` keeps
        // the person's corrections from a later reading, `hidden` is "不是发票". Which messages were looked at, so none
        // is downloaded twice; `version` lets a better reader look again.
        Migration(
            version: 29,
            name: "mail_invoices",
            upSQL: [
                """
                CREATE TABLE mail_invoices (
                    number TEXT PRIMARY KEY,
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    message_id TEXT REFERENCES messages(id) ON DELETE SET NULL,
                    message_date_ms INTEGER NOT NULL DEFAULT 0,
                    attachment_index INTEGER NOT NULL,
                    attachment_name TEXT NOT NULL,
                    entry TEXT NOT NULL DEFAULT '',
                    source TEXT NOT NULL,
                    issued TEXT NOT NULL DEFAULT '',
                    amount_cents INTEGER,
                    tax_cents INTEGER,
                    seller TEXT NOT NULL DEFAULT '',
                    seller_tax TEXT NOT NULL DEFAULT '',
                    buyer TEXT NOT NULL DEFAULT '',
                    buyer_tax TEXT NOT NULL DEFAULT '',
                    kind TEXT NOT NULL DEFAULT '',
                    edited INTEGER NOT NULL DEFAULT 0,
                    hidden INTEGER NOT NULL DEFAULT 0,
                    created_at_ms INTEGER NOT NULL
                );
                """,
                "CREATE INDEX idx_mail_invoices_issued ON mail_invoices(issued);",
                """
                CREATE TABLE mail_invoice_scans (
                    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
                    version INTEGER NOT NULL,
                    found INTEGER NOT NULL,
                    scanned_at_ms INTEGER NOT NULL
                );
                """
            ]
        ),
        // How an account sends, apart from how it reads: '' over its SMTP server, 'graph' over Microsoft Graph. An
        // Outlook or Microsoft 365 mailbox read over IMAP sends over Graph when Microsoft turned SMTP off for it.
        // A mailbox read over Graph sends over Graph whatever this says.
        Migration(
            version: 30,
            name: "mail_accounts_sending",
            upSQL: ["ALTER TABLE mail_accounts ADD COLUMN sending TEXT NOT NULL DEFAULT '';"]
        ),
        // The history range ("历史邮件"): how far back this device fetches each mailbox's headers in the background
        // ('' is the default, 30 days; then 180d, 365d, all) and whether that was paused; for each folder, the date
        // paging has reached and whether it reached the start of the folder; and which rows that fetch brought in,
        // so they are never taken for mail that just arrived. Per device: this database is not synced.
        Migration(
            version: 31,
            name: "history_range",
            upSQL: [
                "ALTER TABLE mail_accounts ADD COLUMN history_range TEXT NOT NULL DEFAULT '';",
                "ALTER TABLE mail_accounts ADD COLUMN history_paused INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE folders ADD COLUMN history_reached_ms INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE folders ADD COLUMN history_start INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE messages ADD COLUMN backfilled INTEGER NOT NULL DEFAULT 0;",
            ]
        ),
        // The local archive ("本地归档"): mail imported from .eml files into an account with no server
        // (`mail_accounts.receiving = 'archive'`). Each message is its original, a file named for its SHA-256, listed
        // here by the folder and UID its cached row has. The digest is unique in the account: the same file imported
        // twice is one message.
        Migration(
            version: 32,
            name: "archive_messages",
            upSQL: [
                """
                CREATE TABLE archive_messages (
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    folder TEXT NOT NULL,
                    uid INTEGER NOT NULL,
                    sha256 TEXT NOT NULL,
                    size INTEGER NOT NULL,
                    imported_at_ms INTEGER NOT NULL,
                    PRIMARY KEY (account_id, folder, uid),
                    UNIQUE (account_id, sha256)
                );
                """
            ]
        ),
        // A mailbox on an on-premises Exchange server read over EWS ('ews', experimental). As for Graph (21, 22), an
        // EWS item id is opaque: `ews_messages` gives each item seen in a folder a UID of its own, and `ews_folders`
        // keeps the folder's highest and lowest UID ever given, so no UID names a second message (`EWSMailSession`).
        Migration(
            version: 33,
            name: "ews_receiving",
            upSQL: [
                """
                CREATE TABLE ews_messages (
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    folder TEXT NOT NULL,
                    uid INTEGER NOT NULL,
                    ews_id TEXT NOT NULL,
                    received_ms INTEGER NOT NULL DEFAULT 0,
                    gone INTEGER NOT NULL DEFAULT 0,
                    PRIMARY KEY (account_id, folder, uid),
                    UNIQUE (account_id, folder, ews_id)
                );
                """,
                """
                CREATE TABLE ews_folders (
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    folder TEXT NOT NULL,
                    top_uid INTEGER NOT NULL,
                    bottom_uid INTEGER NOT NULL,
                    newest_ms INTEGER NOT NULL DEFAULT 0,
                    PRIMARY KEY (account_id, folder)
                );
                """
            ]
        ),
        // What this device put in Spotlight ("在系统搜索中显示邮件"), so each update sends only what changed and
        // takes back what left. Not tied to `messages`: a message deleted here must still be found to be taken out.
        Migration(
            version: 34,
            name: "spotlight_entries",
            upSQL: [
                """
                CREATE TABLE spotlight_entries (
                    message_id TEXT PRIMARY KEY,
                    account_id TEXT NOT NULL,
                    fingerprint TEXT NOT NULL
                );
                """
            ]
        ),
        // A reply to a meeting invitation ("接受", "暂定", "拒绝") carries its iCalendar REPLY to the outbox, so the
        // calendar part goes with the message however long it waits there; '' for every other draft.
        Migration(
            version: 35,
            name: "draft_calendar_reply",
            upSQL: [
                "ALTER TABLE drafts ADD COLUMN calendar_reply TEXT NOT NULL DEFAULT '';"
            ]
        ),
        // The meeting invitations in mail whose body is on this device, for "日程": what of the calendar object says which
        // meeting it is, when, and who is asked (no description, place or link), and the engine's reasons to doubt the
        // sender (JSON, '' when none). They go with their message. `mail_meetings` is what each organizer last said about
        // a meeting, or about one changed occurrence of a series, and stays when its message goes: deleting the mail that
        // called a meeting off must not bring back the invitation before it. `answered` is the word on it the person is
        // known to have answered, '' for none. Only on this device, never synced.
        Migration(
            version: 36,
            name: "mail_invitations",
            upSQL: [
                """
                CREATE TABLE mail_invitations (
                    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
                    ics TEXT NOT NULL,
                    phishing TEXT NOT NULL DEFAULT ''
                );
                """,
                """
                CREATE TABLE mail_meetings (
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    uid TEXT NOT NULL,
                    organizer TEXT NOT NULL,
                    occurrence TEXT NOT NULL,
                    authority INTEGER NOT NULL,
                    sequence INTEGER NOT NULL,
                    stamp_ms INTEGER NOT NULL,
                    cancelled INTEGER NOT NULL,
                    ics TEXT NOT NULL,
                    message_id TEXT NOT NULL,
                    answered TEXT NOT NULL DEFAULT '',
                    PRIMARY KEY (account_id, uid, organizer, occurrence)
                );
                """
            ]
        ),
        // A snooze outlives the cached row of its message: when the app moves the message, or its folder is read again
        // from the start, it waits here until the copy in `folder_id` is cached (`MailReminderLinks`). A table of its
        // own, so that `mail_snoozes` stays what earlier versions read: a snooze without a message in there would empty
        // their inboxes (NOT IN over a NULL). `sender` and `subject` are what the notification says; `tries` counts how
        // often the server was asked. `returned_at_ms` is set when the time came for mail outside the inbox, which stays
        // listed until it is read.
        Migration(
            version: 37,
            name: "snoozes_outlive_a_move",
            upSQL: [
                "ALTER TABLE mail_snoozes ADD COLUMN returned_at_ms INTEGER;",
                """
                CREATE TABLE mail_snoozes_waiting (
                    id TEXT NOT NULL PRIMARY KEY,
                    account_id TEXT NOT NULL REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    folder_id TEXT REFERENCES folders(id) ON DELETE SET NULL,
                    header_message_id TEXT NOT NULL,
                    accepts_inbox INTEGER NOT NULL DEFAULT 1,
                    sender TEXT NOT NULL,
                    subject TEXT NOT NULL,
                    until_ms INTEGER NOT NULL,
                    created_at_ms INTEGER NOT NULL,
                    returned_at_ms INTEGER,
                    tries INTEGER NOT NULL DEFAULT 0
                );
                """
            ]
        ),
        // The Message-ID of the message a to-do came from, so it can open the copy a move left elsewhere. While it
        // waits for that copy, `waiting_folder_id` is where the message went and `waiting_tries` is not NULL.
        Migration(
            version: 38,
            name: "todo_message_ids",
            upSQL: [
                "ALTER TABLE mail_todos ADD COLUMN header_message_id TEXT NOT NULL DEFAULT '';",
                "ALTER TABLE mail_todos ADD COLUMN waiting_folder_id TEXT REFERENCES folders(id) ON DELETE SET NULL;",
                "ALTER TABLE mail_todos ADD COLUMN waiting_tries INTEGER;",
                """
                UPDATE mail_todos SET header_message_id =
                    COALESCE((SELECT m.header_message_id FROM messages m WHERE m.id = mail_todos.message_id), '');
                """
            ]
        ),
        // Whether the header says a message is an automatic reply (out of office), which does not answer a follow-up.
        // NULL for rows cached before it, or from an engine that does not say: then the subject is what tells
        // (`AutomaticReplySQL`).
        Migration(
            version: 39,
            name: "message_automatic_replies",
            upSQL: [
                "ALTER TABLE messages ADD COLUMN auto_reply INTEGER;"
            ]
        ),
        // Read and star changes shown here that the provider has not confirmed, so that closing the app does not lose
        // them. `previous` is what the provider has, for a change it refuses. Rows go with their message.
        Migration(
            version: 40,
            name: "pending_flags",
            upSQL: [
                """
                CREATE TABLE pending_flags (
                    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
                    flag TEXT NOT NULL,
                    value INTEGER NOT NULL,
                    previous INTEGER NOT NULL,
                    created_at_ms INTEGER NOT NULL,
                    PRIMARY KEY (message_id, flag)
                );
                """
            ]
        ),
        // A to-do the person wrote themselves belongs to no mailbox, so `account_id` may be NULL; SQLite takes a column's
        // NOT NULL away only with a new table. `from_addr` and `subject` are the message's as they were when the to-do was
        // taken from it: the list says whose it is after the message has left the cache. `offer` is what it was called then,
        // which tells it from the message's other to-dos after the person has given it words of their own.
        Migration(
            version: 41,
            name: "todos_of_ones_own",
            upSQL: [
                """
                CREATE TABLE mail_todos_new (
                    id TEXT PRIMARY KEY,
                    account_id TEXT REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    message_id TEXT REFERENCES messages(id) ON DELETE SET NULL,
                    header_message_id TEXT NOT NULL DEFAULT '',
                    waiting_folder_id TEXT REFERENCES folders(id) ON DELETE SET NULL,
                    waiting_tries INTEGER,
                    from_addr TEXT NOT NULL DEFAULT '',
                    subject TEXT NOT NULL DEFAULT '',
                    offer TEXT NOT NULL DEFAULT '',
                    title TEXT NOT NULL,
                    due_at_ms INTEGER,
                    done_at_ms INTEGER,
                    created_at_ms INTEGER NOT NULL
                );
                """,
                """
                INSERT INTO mail_todos_new (
                    id, account_id, message_id, header_message_id, waiting_folder_id, waiting_tries, from_addr, subject, offer,
                    title, due_at_ms, done_at_ms, created_at_ms)
                SELECT t.id, t.account_id, t.message_id, t.header_message_id, t.waiting_folder_id, t.waiting_tries,
                       COALESCE(m.from_addr, ''), COALESCE(m.subject, ''), t.title, t.title, t.due_at_ms, t.done_at_ms, t.created_at_ms
                FROM mail_todos t LEFT JOIN messages m ON m.id = t.message_id;
                """,
                "DROP TABLE mail_todos;",
                "ALTER TABLE mail_todos_new RENAME TO mail_todos;",
                "CREATE INDEX idx_mail_todos_message ON mail_todos(message_id);"
            ]
        ),
        // How this device's way of receiving a mailbox has been doing: when a sync last went through, since when and how
        // often the server has refused it, when the app last changed the way by itself, and the ways that did not open the
        // mailbox either, each with the time to try it again (JSON). It lasts longer than a launch, which is short on the
        // iPhone. No row: nothing known yet. A mailbox in order when this comes is one whose way works, and is not given up
        // for two refusals in a minute.
        //
        // The index is for taking mail out of the cache by the thousand: without it SQLite reads all invoices for each
        // message, to let go of those that name it.
        Migration(
            version: 42,
            name: "receiving_state",
            upSQL: [
                """
                CREATE TABLE mail_receiving_state (
                    account_id TEXT PRIMARY KEY REFERENCES mail_accounts(id) ON DELETE CASCADE,
                    ok_ms INTEGER NOT NULL DEFAULT 0,
                    refused_ms INTEGER NOT NULL DEFAULT 0,
                    last_ms INTEGER NOT NULL DEFAULT 0,
                    refusals INTEGER NOT NULL DEFAULT 0,
                    switched_ms INTEGER NOT NULL DEFAULT 0,
                    tried TEXT NOT NULL DEFAULT ''
                );
                """,
                """
                INSERT INTO mail_receiving_state (account_id, ok_ms)
                SELECT id, CAST(strftime('%s', 'now') AS INTEGER) * 1000 FROM mail_accounts WHERE health = 'healthy' AND receiving != 'archive';
                """,
                "CREATE INDEX IF NOT EXISTS idx_mail_invoices_message ON mail_invoices(message_id);"
            ]
        ),
        // "备注": what the person wrote for themselves about a mail. Not tied to `messages`, whose rows go with every move and
        // renumbering: a note finds its mail by the Message-ID, and by sender, subject and time where there is none, and never
        // goes because a row did. `id` is the same on every device. A deleted note stays with its id and time and nothing else
        // (`text` ''), so that other devices hear of it. One without an account waits for its mailbox, which was removed from
        // this device at `left_at_ms`, and goes if that does not come back in time: not when the clock first says so, which is
        // written down in `overdue_at_ms`, but when it still does some days later.
        //
        // `mail_notes_item` is the item in iCloud Keychain this device tells the others its notes in: one row, or none before the
        // first. Kept with the notes, because a database that is lost, or restored from a backup, must not take an item that
        // knows more than it does for its own and write over it.
        Migration(
            version: 43,
            name: "mail_notes",
            upSQL: [
                """
                CREATE TABLE mail_notes (
                    id TEXT PRIMARY KEY,
                    account_id TEXT REFERENCES mail_accounts(id) ON DELETE SET NULL,
                    mailbox TEXT NOT NULL,
                    header_message_id TEXT NOT NULL DEFAULT '',
                    from_addr TEXT NOT NULL,
                    subject TEXT NOT NULL,
                    received_at_ms INTEGER NOT NULL,
                    text TEXT NOT NULL,
                    created_at_ms INTEGER NOT NULL,
                    updated_at_ms INTEGER NOT NULL,
                    left_at_ms INTEGER,
                    overdue_at_ms INTEGER
                );
                """,
                "CREATE TABLE mail_notes_item (device TEXT NOT NULL, written_at_ms INTEGER NOT NULL);"
            ]
        ),
        // Finding the mail several mailboxes have reads every Message-ID with its mailbox: from this index alone, without the
        // messages. It serves every look for one id too, so it takes the place of the index from migration 16.
        Migration(
            version: 44,
            name: "message_copies_index",
            upSQL: [
                "CREATE INDEX idx_messages_copies ON messages(header_message_id, account_id);",
                "DROP INDEX IF EXISTS idx_messages_header_message_id;"
            ]
        ),
        // "不用回": mail the person has put away as needing no answer. Known by the mail itself, as `mail_notes` is, so it stays with
        // it through moves, renumbering and other ways of receiving, and `id` is the same on every device. One that was taken back
        // stays with its id and time and nothing else (`is_set` 0), so that other devices hear of it. Without an account it waits
        // for its mailbox as a note does.
        //
        // `mail_snooze_returns`: when mail came back from "稍后提醒", for "今日" to have it at that time of the day. The snooze
        // itself goes when it ends. Rows go with their message, and after their day.
        Migration(
            version: 45,
            name: "mail_no_replies",
            upSQL: [
                """
                CREATE TABLE mail_no_replies (
                    id TEXT PRIMARY KEY,
                    account_id TEXT REFERENCES mail_accounts(id) ON DELETE SET NULL,
                    mailbox TEXT NOT NULL,
                    header_message_id TEXT NOT NULL DEFAULT '',
                    from_addr TEXT NOT NULL,
                    subject TEXT NOT NULL,
                    received_at_ms INTEGER NOT NULL,
                    is_set INTEGER NOT NULL,
                    updated_at_ms INTEGER NOT NULL,
                    left_at_ms INTEGER,
                    overdue_at_ms INTEGER
                );
                """,
                "CREATE INDEX idx_mail_no_replies_received ON mail_no_replies(received_at_ms) WHERE is_set != 0;",
                """
                CREATE TABLE mail_snooze_returns (
                    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
                    until_ms INTEGER NOT NULL
                );
                """
            ]
        ),
        // To-dos that several devices keep as one. The words, the date and the tick of each have the time the person last gave
        // them; a deleted one leaves its id and the time of that, apart from the others, where no version before this looks.
        // `mailbox` is the mailbox's name on every device (provider and address), written down once it is known.
        // `mail_todos_item` is to the to-dos what `mail_notes_item` is to the notes, and `mail_no_replies_item` to `mail_no_replies`.
        //
        // Of those there are, nobody knows when they were changed. What there is a sign of gets the time that is known, the
        // rest the earliest there can be: neither beats a change made since on another device, and what was done with one on
        // one device beats another that was only added.
        Migration(
            version: 46,
            name: "todo_changes",
            upSQL: [
                "ALTER TABLE mail_todos ADD COLUMN mailbox TEXT NOT NULL DEFAULT '';",
                "ALTER TABLE mail_todos ADD COLUMN title_changed_ms INTEGER NOT NULL DEFAULT 1;",
                "ALTER TABLE mail_todos ADD COLUMN due_changed_ms INTEGER NOT NULL DEFAULT 1;",
                "ALTER TABLE mail_todos ADD COLUMN done_changed_ms INTEGER NOT NULL DEFAULT 1;",
                """
                UPDATE mail_todos SET
                    title_changed_ms = CASE WHEN title = offer THEN 1
                        ELSE MAX(1, MIN(created_at_ms, CAST(strftime('%s', 'now') AS INTEGER) * 1000)) END,
                    due_changed_ms = MAX(1, MIN(created_at_ms, CAST(strftime('%s', 'now') AS INTEGER) * 1000)),
                    done_changed_ms = CASE WHEN done_at_ms IS NULL THEN 1
                        ELSE MAX(1, MIN(done_at_ms, CAST(strftime('%s', 'now') AS INTEGER) * 1000)) END;
                """,
                "CREATE TABLE mail_todos_deleted (id TEXT PRIMARY KEY, deleted_at_ms INTEGER NOT NULL);",
                "CREATE TABLE mail_todos_item (device TEXT NOT NULL, written_at_ms INTEGER NOT NULL);",
                "CREATE TABLE mail_no_replies_item (device TEXT NOT NULL, written_at_ms INTEGER NOT NULL);"
            ]
        ),
        // Every new mail reads the lists and their counts again. Without these each of it went through all the mail there is, a
        // tenth of a second and more with 30,000 messages: the newest by date, and a folder's mail with what is unread, from
        // the index alone.
        Migration(
            version: 47,
            name: "message_list_indexes",
            upSQL: [
                "CREATE INDEX idx_messages_received ON messages(received_at_ms DESC, id DESC);",
                "CREATE INDEX idx_messages_folder_read ON messages(folder_id, account_id, is_read, id);"
            ]
        ),
        // The way of receiving a mailbox the app gave up when it last changed it by itself (`switched_ms`): "imap", "graph",
        // "pop3" or "ews". Empty for a change made before this was written down.
        Migration(
            version: 48,
            name: "receiving_switched_from",
            upSQL: ["ALTER TABLE mail_receiving_state ADD COLUMN switched_from TEXT NOT NULL DEFAULT '';"]
        ),
        // The fonts, colours and paragraphs of a signature (`PersonalRichBody`), beside its words.
        Migration(
            version: 49,
            name: "signature_formatting",
            upSQL: ["ALTER TABLE mail_accounts ADD COLUMN signature_rich TEXT NOT NULL DEFAULT '';"]
        ),
        // The time set aside for a to-do and about how long it takes, and what else the person wrote down about it (JSON,
        // `MailTodoMore`): notes, steps, a list, whether it matters and how often it comes back. Each with when that was last said.
        Migration(
            version: 50,
            name: "todo_plans_and_details",
            upSQL: [
                "ALTER TABLE mail_todos ADD COLUMN planned_at_ms INTEGER;",
                "ALTER TABLE mail_todos ADD COLUMN minutes INTEGER;",
                "ALTER TABLE mail_todos ADD COLUMN plan_changed_ms INTEGER NOT NULL DEFAULT 0;",
                "ALTER TABLE mail_todos ADD COLUMN details TEXT NOT NULL DEFAULT '';",
                "ALTER TABLE mail_todos ADD COLUMN details_changed_ms INTEGER NOT NULL DEFAULT 0;"
            ]
        ),
        // How many of `recipients`, which has To before Cc, were written to directly: a mail to several people is less likely to
        // wait for this one's answer. 0 where the header has not been read since.
        Migration(
            version: 51,
            name: "message_direct_recipients",
            upSQL: ["ALTER TABLE messages ADD COLUMN to_count INTEGER NOT NULL DEFAULT 0;"]
        )
    ]

    /// Runs what this database has not had yet, whatever it has had since: a version that comes with a later update than a higher
    /// one (two branches, each with its own number) still runs.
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
