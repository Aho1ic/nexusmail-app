package ports

import (
	"context"
	"io"
	"time"

	"nexusmail/internal/domain"
)

type MessageFilter struct {
	AccountID *int64
	// AccountIDs are the accounts the view may have at all, nil for every one: a request made with a token for some of
	// them. AccountID narrows within it.
	AccountIDs []int64
	MailboxID  *int64
	Folder     string
	IsRead     *bool
	IsStarred  *bool
	// HasAttachments narrows to mail with (or without) attachments. Like
	// IsStarred it is a scope: the unread count and mark-read honour it.
	HasAttachments *bool
	Query          string
	// Since and Until bound when a message was received, in milliseconds, both
	// included. A scope like HasAttachments.
	Since *int64
	Until *int64
	// Sender narrows to one mailbox address (case-insensitive). Used by the
	// sender-stack pane so a stack can list mail past the loaded page.
	Sender string
	Cursor string
	Limit  int
}

type MessagePage struct {
	Items      []domain.Message `json:"items"`
	NextCursor string           `json:"next_cursor,omitempty"`
	// UnreadTotal counts every unread message the view contains, not just the
	// ones on this page. The client cannot derive it from Items: a page holds at
	// most 100 rows while the view may hold years of unread mail.
	UnreadTotal int `json:"unread_total"`
}

// MessageInput is the batch ingest shape the supervisor passes to a syncMailbox
// pass. The message is fully constructed by the caller; the repository only
// decides insert vs update based on (account_id, dedupe_key), persists the
// mailbox mapping, and returns the row id it ended up using.
type MessageInput struct {
	Message      *domain.Message
	MailboxID    int64
	UID          uint32
	Flags        []string
	InternalDate time.Time
}

// RemoteFlagState is one message as the provider currently sees it, used to
// reconcile local rows against the server rather than only appending new mail.
type RemoteFlagState struct {
	UID       uint32
	IsRead    bool
	IsStarred bool
	Flags     []string
}

type MessageLocation struct {
	MessageID int64
	Account   domain.Account
	Mailbox   domain.Mailbox
	UID       uint32
}

type MessagePatch struct {
	IsRead    *bool
	IsStarred *bool
}

// The interfaces below slice persistence by subject area. Repository is their sum
// and is what main.go wires, but no consumer should take Repository just because
// it is available: each package declares the narrowest interface it actually uses
// (see the *Store interfaces in the service packages), which is what makes a
// hand-written fake in a test a few methods rather than sixty.

// AccountRepo persists accounts and their connection status.
type AccountRepo interface {
	CreateAccount(context.Context, *domain.Account) error
	GetAccount(context.Context, int64) (domain.Account, error)
	ListAccounts(context.Context) ([]domain.Account, error)
	UpdateAccountStatus(context.Context, int64, string, *string) error
	// UpdateAccountSecret replaces the encrypted credential blob. The refresh
	// token an OAuth provider rotates on every exchange is stored this way, so
	// the next process start reuses the current token rather than the consumed one.
	UpdateAccountSecret(context.Context, int64, []byte) error
	// DeleteAccount removes an account and, through the schema's cascades, its
	// mailboxes, messages and drafts.
	DeleteAccount(context.Context, int64) error
}

// MailboxRepo persists the mailbox catalog and each mailbox's sync cursor.
type MailboxRepo interface {
	UpsertMailbox(context.Context, *domain.Mailbox) error
	ListMailboxes(context.Context, int64) ([]domain.Mailbox, error)
	GetMailbox(context.Context, int64) (domain.Mailbox, error)
	GetMailboxByRole(context.Context, int64, string) (domain.Mailbox, error)
	UpdateMailboxCursor(context.Context, int64, uint32, uint32, *uint32, *uint64) error
	ResetMailbox(context.Context, int64, uint32) error
	// DeleteMailbox removes a mailbox the provider no longer has, and the messages
	// that were in no other. Drafts whose copy was there stay, without a remote copy.
	DeleteMailbox(context.Context, int64) error
	// ListMailboxUIDs returns the UIDs stored locally for one mailbox, ascending.
	// Reconciliation is driven from this list so its cost scales with what the app
	// actually holds rather than with the size of the remote mailbox.
	ListMailboxUIDs(context.Context, int64) ([]uint32, error)
	DeleteMailboxUIDs(context.Context, int64, []uint32) (int, error)
}

// MessageRepo persists messages, their bodies and their attachments.
type MessageRepo interface {
	// BatchCreateOrUpdateMessages ingests a batch of fetched messages under a
	// single writeMu and a single transaction. The result slices are parallel
	// to items: resultIDs[i] is the row id used for items[i], and
	// created[i] reports whether the dedupe_key was new.
	BatchCreateOrUpdateMessages(context.Context, []MessageInput) ([]int64, []bool, error)
	// BatchUpsertAttachments writes a batch of attachments in a single
	// transaction. Conflicts on (message_id, part_id) update the existing row.
	BatchUpsertAttachments(context.Context, []domain.Attachment) error
	ReconcileMailboxFlags(context.Context, int64, []RemoteFlagState) (int, error)
	MessageLocation(context.Context, int64) (MessageLocation, error)
	MessageLocations(context.Context, []int64) ([]MessageLocation, error)
	MoveMessageLocation(context.Context, int64, int64, int64, *uint32) error
	SetMessageBodyState(context.Context, int64, string) error
	BatchSetMessageBodyState(context.Context, []int64, string) error
	UpdateMessageBody(context.Context, int64, string, string, string, *int64) error
	GetAttachment(context.Context, int64, int64) (domain.Attachment, error)
	UpdateAttachmentBlob(context.Context, int64, int64) error
	ListBodyCandidateIDs(context.Context, int64, int64, int) ([]int64, error)
	ListMessages(context.Context, MessageFilter) (MessagePage, error)
	UnreadMessageIDs(context.Context, MessageFilter, int) ([]int64, error)
	GetMessage(context.Context, int64) (domain.Message, []domain.Attachment, error)
	UpdateMessage(context.Context, int64, MessagePatch) (domain.Message, error)
	UpdateMessages(context.Context, []int64, MessagePatch) error
	CreateSentMessage(context.Context, *domain.Message, int64) error
}

// DraftRepo persists drafts, their attachments and their remote mirror state.
type DraftRepo interface {
	CreateDraft(context.Context, *domain.Draft) error
	ListDrafts(context.Context, string) ([]domain.Draft, error)
	GetDraft(context.Context, int64) (domain.Draft, []domain.DraftAttachment, error)
	UpdateDraft(context.Context, *domain.Draft, int64) error
	ReconcileRemoteDraft(context.Context, *domain.Draft) (domain.Draft, bool, error)
	UpdateDraftRemote(context.Context, int64, int64, uint32, uint32, int64, string, *string) error
	// RecordDraftPush records where a push put the draft's copy, and calls the
	// draft synced only if it is unchanged since the push read it (its
	// updated_at); otherwise it stays dirty for the next push.
	RecordDraftPush(ctx context.Context, id, readUpdatedAt, mailboxID int64, uidValidity, uid uint32, remoteUpdatedAt int64) error
	DeleteDraft(context.Context, int64) error
	// DeleteSyncedDraft removes a draft whose remote copy is gone, and reports
	// whether it did: only while the draft is unsent, unchanged since its last push
	// and still recorded at that mailbox, UIDVALIDITY and UID.
	DeleteSyncedDraft(ctx context.Context, id, mailboxID int64, uidValidity, uid uint32) (bool, error)
	AddDraftAttachment(context.Context, *domain.DraftAttachment) error
	DeleteDraftAttachment(context.Context, int64, int64) error
}

// OutboxRepo drives the send state machine.
type OutboxRepo interface {
	ClaimSendableDraft(context.Context, int64) (domain.Draft, []domain.DraftAttachment, error)
	ListDueDraftIDs(context.Context, int64) ([]int64, error)
	RecoverSendingDrafts(context.Context) error
	SetDraftDelivery(context.Context, int64, string, int, *int64, *int, *string, *int64) error
	// QueueDraftDelivery is the race-safe path into the outbox: it only
	// transitions from draft/failed/unknown, and because queueing is the user
	// asking to send (again), it restarts the retry budget — attempt_count back
	// to 0, no pending next_attempt_at. A row the worker owns does not match.
	// The second number is the revision the user saw, 0 when the caller does not say.
	QueueDraftDelivery(context.Context, int64, int64) error
}

// BlobRepo is the index over content-addressed blobs, including what the LRU
// eviction pass needs to make its decision.
type BlobRepo interface {
	CreateBlob(context.Context, *domain.BlobObject) error
	GetBlob(context.Context, int64) (domain.BlobObject, error)
	DeleteBlob(context.Context, int64) error
	CachedBlobs(context.Context) ([]domain.BlobObject, error)
	CachedBlobBytes(context.Context) (int64, error)
}

// SessionRepo persists browser sessions by token hash.
type SessionRepo interface {
	CreateSession(context.Context, []byte, []byte, int64, int64) error
	ValidateSession(context.Context, []byte, int64) ([]byte, bool, error)
	// TouchSession slides the idle deadline forward on activity, clamped to the
	// session's absolute cap so renewal cannot extend a session indefinitely.
	TouchSession(context.Context, []byte, int64) error
	DeleteSession(context.Context, []byte) error
	DeleteExpiredSessions(context.Context, int64) error
}

// OAuthClientRepo persists the deployment's OAuth application per provider. There
// is at most one row per provider, so the write is an upsert on the provider name.
type OAuthClientRepo interface {
	UpsertOAuthClient(context.Context, *domain.OAuthClient) error
	ListOAuthClients(context.Context) ([]domain.OAuthClient, error)
	DeleteOAuthClient(context.Context, string) error
}

// Repository is every subject area plus the connection lifecycle. Only the
// process assembly in main.go and the components that genuinely span most of the
// schema (the IMAP supervisor) should depend on this breadth.
type Repository interface {
	AccountRepo
	MailboxRepo
	MessageRepo
	DraftRepo
	OutboxRepo
	BlobRepo
	SessionRepo
	OAuthClientRepo
	Ping(context.Context) error
	Close() error
}

// StoreStats says how much there is, and nothing of what it is.
type StoreStats struct {
	// Schema is the newest migration applied.
	Schema    int
	Bytes     int64
	Blobs     int
	BlobBytes int64
	Counts    []StoreCount
}

// StoreCount is how many of one thing there are.
type StoreCount struct {
	Name  string
	Count int64
}

type BlobStore interface {
	Put(context.Context, io.Reader, string) (domain.BlobObject, error)
	Open(context.Context, domain.BlobObject) (io.ReadCloser, error)
	Remove(context.Context, domain.BlobObject) error
	Evict(context.Context) error
}

type Publisher interface {
	Publish(event Event)
}

type Event struct {
	Type       string `json:"type"`
	Sequence   uint64 `json:"sequence"`
	OccurredAt int64  `json:"occurred_at"`
	Data       any    `json:"data"`
}

// Tenant event names. They are the names the *client* receives, and they live next to the
// envelope because two producers emit them: the in-process broadcast that follows a committed
// accept, and the durable outbox row a dispatcher replays after a crash. If the two spelled a
// name differently, a replayed event would be delivered and then filtered out by the client's
// allowlist — an outage that looks like a delivery outage while the server believes it
// succeeded.
const (
	// EventNameMailReceived announces a committed inbound message.
	EventNameMailReceived = "TEMP_MAIL_RECEIVED"
	// EventNameMailboxUpdated announces that one of the owner's mailboxes was created, closed or
	// extended, so the owner's other devices re-read the list instead of waiting for a reload.
	EventNameMailboxUpdated = "TEMP_MAILBOX_UPDATED"
)

// MailboxUpdatedEvent builds the event a mailbox change announces: the mailbox id and the kind of
// change ("created", "deleted", "extended"), nothing else, for the same reason as InboundEvent.
func MailboxUpdatedEvent(mailboxID int64, change string, occurredAtMs int64) Event {
	return Event{
		Type:       EventNameMailboxUpdated,
		OccurredAt: occurredAtMs,
		Data: map[string]any{
			"mailbox_id": mailboxID,
			"change":     change,
		},
	}
}

// InboundEvent builds the event a committed inbound message announces.
//
// It is the single constructor for both delivery paths, so the live broadcast and a replayed
// one cannot drift. They did once: the outbox recorded only the mailbox, so a recovered event
// arrived without the message id a live one carried and a client would have had to guess which
// message it was being told about.
//
// The payload is deliberately two identifiers and nothing else (§9.4, §16): an event with no
// content cannot leak an OTP, an address or a subject through a log, a queue or a stale
// subscriber.
func InboundEvent(mailboxID, messageID, occurredAtMs int64) Event {
	return Event{
		Type:       EventNameMailReceived,
		OccurredAt: occurredAtMs,
		Data: map[string]any{
			"mailbox_id": mailboxID,
			"message_id": messageID,
		},
	}
}
