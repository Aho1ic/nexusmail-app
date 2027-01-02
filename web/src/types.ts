export type Account = {
  id: number; email: string; display_name: string; provider: string; status: string;
  last_error?: string; last_connected_at?: number;
}
export type Mailbox = {
  id: number; account_id: number; remote_name: string; display_name: string;
  role: string; sync_mode: string; last_sync_at?: number;
}
export type Message = {
  id: number; account_id: number; direction: 'incoming' | 'outgoing'; subject: string;
  sender: string; recipients: string; from: string; to: string; cc: string; bcc: string;
  // JSON address array of the Reply-To header; absent on servers older than this field.
  reply_to?: string;
  snippet: string; body_text?: string; body_html?: string; body_state: string;
  received_at: number; sent_at?: number; is_read: boolean; is_starred: boolean;
  has_attachments: boolean;
}
// unread_total counts the whole view, not the loaded page, so the badge and the
// mark-all-read button stay honest when the view holds more unread mail than one
// page carries.
export type MessagePage = { items: Message[]; next_cursor?: string; unread_total: number }
export type Attachment = { id: number; message_id: number; filename: string; content_type: string; content_id?: string; size_bytes: number; fetch_state: string }
// otp_code is derived by the server on read, so it only ever appears on the detail
// payload and never on a feed row.
// sender_verified: the person's own provider found the mail to be from the address it names. Absent otherwise, and on
// older servers.
export type MessageDetails = { message: Message; attachments: Attachment[]; otp_code?: string; phishing?: PhishingSignal[]; sender_verified?: boolean }
// What a batch did: done names the messages that changed, failed those left as they were and the machine code why.
export type BatchResult = { done: number[]; failed: { id: number; code: string }[] }
export type MessagePatch = { is_read?: boolean; is_starred?: boolean; archive?: boolean; junk?: boolean; trash?: boolean; mailbox_id?: number }
// One sign that the message pretends to be from somebody else, found by the server from the message alone. Absent on
// servers older than this field.
export type PhishingSignal = { kind: string; level: string; brand?: string; shown?: string; actual?: string; href?: string }
// capped means more unread mail remained than one call may touch; partial means
// some accounts failed while the reported messages were still applied.
export type MarkReadResult = { updated: number; capped?: boolean; partial?: boolean }
// A file stored with a draft (the server's DraftAttachment), sent with it.
export type DraftAttachment = { id: number; draft_id: number; filename: string; content_type: string; size_bytes: number; position: number; created_at: number }
export type Draft = {
  id: number; account_id: number; revision: number; to: string; cc: string; bcc: string;
  subject: string; body_text: string; status: string; remote_sync_state: string; updated_at: number;
  attempt_count?: number; last_error?: string; conflict_of_id?: number;
  // Imported with content this client cannot keep (attachments, an oversized body):
  // shown read-only; the server refuses to save or send it (409 draft_incomplete).
  remote_incomplete?: boolean;
}
export type DraftInput = { account_id: number; source_message_id?: number; to: string[]; cc: string[]; bcc: string[]; subject: string; body_text: string }
export type EventEnvelope = { type: string; sequence: number; occurred_at: number; data: Record<string, unknown> }
// One OAuth provider's client credentials as the server reports them. The secret is
// never returned, so `configured` is the only way to know a secret exists at all,
// and `source` says which of the two places it came from: a page-stored row wins
// over the environment. `updated_at` only exists for the stored row.
export type SignInCodeStatus = { enabled: boolean; recovery_codes_left: number }
export type SignInCodeSetup = { secret: string; otpauth_url: string }

export type BackupSummary = { accounts: number; oauth_clients: number; domains: number; policies: number; push_targets: number }
export type BackupCount = { added: number; kept: number; left_out: number }
// What restoring a backup will do, or did. id is the account's number here, 0 before it was added.
export type BackupPlan = {
  created_at: number
  accounts: { backup_id: number; id: number; email: string; name: string; provider: string; added: boolean; sign_in_again: boolean }[]
  oauth_clients: BackupCount; domains: BackupCount; policies: BackupCount; push_targets: BackupCount
  has_preferences: boolean; preferences?: unknown
}

export type OAuthClientStatus = {
  provider: string; configured: boolean; source: 'database' | 'environment' | 'none';
  client_id: string; redirect_uri: string; env_client_id_key: string; env_client_secret_key: string;
  updated_at?: number;
}

export type TempDomain = {
  id: number; domain: string; base_domain: string; kind: 'exact' | 'wildcard';
  ingress: 'direct' | 'cloudflare'; status: 'pending' | 'active' | 'suspended' | 'disabled';
  supports_single: boolean; supports_wildcard: boolean; catch_all: boolean;
  mx_hosts_json: string; consecutive_failures: number;
  last_checked_at?: number; next_check_at?: number; last_inbound_at?: number;
  last_error?: string; created_at: number; updated_at: number;
}

export type TempMailbox = {
  id: number; domain_id: number; local_part: string; address: string;
  source: 'manual' | 'random' | 'catch_all' | 'api'; label: string;
  expires_at?: number | null; extend_count: number; last_message_at?: number;
  created_at: number; updated_at: number;
}

export type TempMailboxSummary = {
  mailbox: TempMailbox; message_count: number; unread_count: number;
  latest_otp?: string | null;
}

export type TempMailboxesResponse = {
  server_time: number; items: TempMailboxSummary[];
}

// attachments_json is a JSON-encoded array; legacy empty values include "null"
// and "". Validate the decoded value before using it as TempAttachment[].
export type TempMessage = {
  id: number; mailbox_id: number; rfc_message_id?: string; envelope_from: string;
  sender: string; from: string; recipients: string; subject: string; snippet: string;
  body_text?: string; body_html?: string; otp_code?: string; attachments_json: string;
  has_attachments: boolean; size_bytes: number; ingress: 'webhook' | 'deliver' | 'lmtp';
  is_read: boolean; loop_detected: boolean; received_at: number; created_at: number;
  // The one link that signs in, confirms or sets a password, on the detail only.
  sign_in_link?: string; password_link?: string;
}

export type TempMessagePage = { items: TempMessage[]; next_cursor?: string }

export type TempAttachment = {
  index: number; filename: string; content_type: string; size_bytes: number;
  content_id?: string;
}

// Who receives a message when the user asks for a translation, and what is
// sent. endpoint_id binds consent to this endpoint: the translate call must
// echo it, and a changed endpoint has a different id.
export type TranslateDisclosure = {
  configured: boolean; endpoint?: string; host?: string; endpoint_id?: string;
  local: boolean; fields: string[]; max_chars: number;
}

export type GatewayConfig = {
  mx_host: string; server_ips: string[]; inbound_configured: boolean;
  lmtp_enabled: boolean; default_ttl_minutes: number; extend_step_minutes: number;
  max_lifetime_hours: number; webhook_url: string;
}

// The server embeds conditions_json / actions_json as raw JSON (json.RawMessage),
// so on the wire they are arrays, not stringified strings.
export type PolicyCondition = { field: string; operator: string; value: string }
export type PolicyAction = {
  id: string; type: 'webhook' | 'telegram' | 'forward';
  config: Record<string, unknown>;
}
// A webhook header marked secret is stored sealed: actions_json keeps its key with
// an empty value, and the value goes in (or comes from) header_secrets. An empty
// string clears that one secret; an omitted key keeps it. No response carries it.
export type WebhookHeader = { key: string; value: string; secret?: boolean }
export type PolicyActionSecrets = {
  webhook_secret?: string; bot_token?: string; header_secrets?: Record<string, string>;
}
export type MailPolicyInput = {
  name: string; enabled: boolean; condition_mode: 'all' | 'any';
  conditions_json: PolicyCondition[]; actions_json: PolicyAction[];
  stop_on_match: boolean; secrets?: Record<string, PolicyActionSecrets>;
}
export type MailPolicy = {
  id: number; name: string; enabled: boolean; position: number;
  condition_mode: 'all' | 'any'; conditions_json: PolicyCondition[]; actions_json: PolicyAction[];
  stop_on_match: boolean; revision: number; secret_configured: boolean;
  last_run_at?: number; created_at: number; updated_at: number;
}

// What the public share endpoint returns: only what an anonymous reader may see. The
// owner's private label is not part of the mailbox view, so nothing on the public
// page may read or show it.
export type PublicShareMailbox = { id?: number; address: string; expires_at?: number | null }
export type PublicShareView =
  | { kind: 'temp_message'; message?: TempMessage }
  | { kind: 'temp_mailbox'; mailbox?: PublicShareMailbox }

export type PublicShare = {
  id: number; kind: 'temp_message' | 'temp_mailbox'; token_prefix: string;
  temp_message_id?: number; temp_mailbox_id?: number; expires_at?: number | null;
  created_at: number; updated_at: number;
}

export type GatewayLog = {
  id: number; module: 'inbound' | 'mailbox' | 'policy' | 'domain' | 'cleaner' | 'share';
  level: 'info' | 'warn' | 'error'; action: string; status: string; target: string;
  message: string; ref_type?: string; ref_id?: number; created_at: number;
}

export type DNSRecord = {
  type: string; name: string; content: string; priority?: number; ttl: number;
}

export type DomainDNSInfo = {
  dns_records: DNSRecord[]; cf_worker_snippet?: string;
}

// Where notifications of new inbox mail go (Settings › 推送到手机). The address and the token are never returned:
// url_hint names the host, has_token says a token is stored. account_ids is empty for every account. enabled is
// false both when the owner turned the target off and when five failures in a row paused it; last_error is then
// the latest failure's reason code.
export type PushFormat = 'bark' | 'ntfy' | 'gotify' | 'json'
export type PushTarget = {
  id: string; name: string; format: PushFormat; url_hint: string; has_token: boolean; account_ids: number[];
  include_sender: boolean; include_subject: boolean; include_code: boolean; include_link: boolean;
  enabled: boolean; failures: number; last_error: string; last_delivered_at: number; created_at: number; updated_at: number;
}
export type PushTargetInput = Partial<{
  name: string; format: PushFormat; url: string; token: string; account_ids: number[];
  include_sender: boolean; include_subject: boolean; include_code: boolean; include_link: boolean; enabled: boolean;
}>
export type PushTargetList = { items: PushTarget[]; limit: number; allow_private: boolean; link_available: boolean }

// A personal API token as the settings page sees it; the token itself is returned once, by createAPIToken.
export type APITokenScope = 'mail.read' | 'mail.attachments' | 'mail.organize' | 'mail.drafts' | 'temp.read'
export type APIToken = {
  id: string; name: string; scopes: APITokenScope[]; created_at: number; expires_at: number; last_used_at: number; expired: boolean;
  // The mailboxes it is for, empty for all. Absent from a gateway that cannot limit a token.
  account_ids?: number[]; temp_mailbox_ids?: number[];
}
export type NewAPIToken = { name: string; scopes: APITokenScope[]; expires_in_days: number; account_ids?: number[]; temp_mailbox_ids?: number[] }
export type APITokenList = { items: APIToken[]; scopes: APITokenScope[]; expiry_days: number[] }
