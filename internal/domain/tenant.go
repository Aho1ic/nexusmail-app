package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"strings"
)

// TenantMailbox is a temporary mailbox in the unified multi-tenant gateway store.
// Unlike the embedded single-user TempMailbox, every row is explicitly owned, so
// the same schema serves the official hosted deployment (many owners) and a
// self-hosted node (one owner) without a separate single-user shape.
type TenantMailbox struct {
	ID                      int64  `json:"id"`
	OwnerID                 string `json:"owner_id"`
	DomainID                int64  `json:"domain_id"`
	Address                 string `json:"address"`
	Status                  string `json:"status"` // receiving | closed | expired
	AcceptedMessageCount    int    `json:"accepted_message_count"`
	MaxMessages             int    `json:"max_messages"`
	CreatedAtMs             int64  `json:"created_at_ms"`
	AcceptUntilMs           int64  `json:"accept_until_ms"`
	ReadUntilMs             int64  `json:"read_until_ms"`
	OfflineReadLeaseUntilMs int64  `json:"offline_read_lease_until_ms"`
	PolicyVersion           string `json:"policy_version"`
	EntitlementSource       string `json:"entitlement_source"`
	Revision                int    `json:"revision"`
	// ReservedBytes is the content budget held for this mailbox from creation
	// until its read window ends (§9.1 "创建时预留该箱最大内容预算"). It is
	// released — not the mailbox itself — when reception closes, so a mailbox
	// that is still readable keeps its reservation.
	ReservedBytes int64 `json:"reserved_bytes"`
	// AllowExtension is whether this mailbox may be extended, frozen at creation (§11.7,
	// DEC-24). It is part of the mailbox's promise snapshot rather than a live plans lookup,
	// so a later plan change cannot rewrite what an existing mailbox was told. The zero value
	// is "cannot extend": an incomplete write refuses an extension instead of granting one the
	// owner never approved — which is exactly what the previous source-label check did for
	// paid mailboxes, since it refused only `free_daily`.
	AllowExtension bool `json:"allow_extension"`
	// MaxMessageBytes and MaxAttachmentBytes are this mailbox's byte ceilings, frozen at creation
	// (§9.1, DEC-32). They are here for the same reason AllowExtension is: the mailbox's promise is a
	// snapshot, so a message arriving later is judged by what was promised when the mailbox was made
	// rather than by a plan an operator may have changed since.
	//
	// Zero is treated as "fall back to the deployment default", never as unlimited — an unwritten
	// ceiling must not become a way to bypass the bound.
	MaxMessageBytes    int64 `json:"max_message_bytes"`
	MaxAttachmentBytes int64 `json:"max_attachment_bytes"`
}

// TenantMessage is an inbound message in the unified gateway store. DedupKey makes
// a (mailbox, message) pair idempotent so a redelivered inbound does not double
// count toward the mailbox's accepted total.
//
// The derived fields (Snippet, OTPCodes, Attachments, BodyText, BodyHTML) are
// populated at accept time from the raw MIME and stored on the row, so an
// owner-scoped list query filters and paginates without touching a blob.
type TenantMessage struct {
	ID              int64  `json:"id"`
	OwnerID         string `json:"owner_id"`
	MailboxID       int64  `json:"mailbox_id"`
	DedupKey        string `json:"dedup_key"`
	FromAddr        string `json:"from_addr"`
	ToAddr          string `json:"to_addr"`
	Subject         string `json:"subject"`
	Snippet         string `json:"snippet"`
	OTPCodes        string `json:"otp_codes"` // JSON array
	AttachmentsJSON string `json:"attachments_json"`
	BodyText        string `json:"body_text"`
	BodyHTML        string `json:"body_html"`
	IsRead          bool   `json:"is_read"`
	IsStarred       bool   `json:"is_starred"`
	RawBlobID       int64  `json:"-"`
	ReceivedAtMs    int64  `json:"received_at_ms"`
	Revision        int    `json:"revision"`
}

// TenantMessagePage is one page of a mailbox's messages. NextCursor is empty on the
// last page; the cursor encodes the last id so pagination is stable while new
// messages arrive at the front.
type TenantMessagePage struct {
	Items      []TenantMessage `json:"items"`
	NextCursor string          `json:"next_cursor,omitempty"`
}

// EntitlementKind is the source a mailbox creation is charged against.
type EntitlementKind string

const (
	EntitlementFreeDaily    EntitlementKind = "free_daily"
	EntitlementManualGrant  EntitlementKind = "manual_grant"
	EntitlementSubscription EntitlementKind = "subscription"
	// EntitlementMigrated marks a mailbox that already existed under a previous
	// schema and is being carried over. It consumes nothing: the creation happened
	// under the source's rules, and charging the free tier for it would stop the owner
	// from creating a mailbox on the day they migrate.
	//
	// It is a distinct kind rather than "free_daily with limit 0" because a limit of
	// zero does not mean "no charge" — the daily counter's first write always lands.
	EntitlementMigrated EntitlementKind = "migrated"
)

// UnmeteredFreeLimit is the FreeLimit of a create on a deployment that does not meter free mailboxes. The create is
// still counted, so free_used stays true, but no count a day can reach refuses it. It is a number because a zero
// FreeLimit means no allowance, and this one because PostgreSQL holds the counter in a 32-bit INTEGER.
const UnmeteredFreeLimit = math.MaxInt32

// CreateMailboxRequest drives one atomic creation: consume the entitlement, create
// the mailbox and record the idempotency key in a single transaction. Mailbox is
// the template whose owner/address/lifecycle fields the caller fills.
type CreateMailboxRequest struct {
	Mailbox   TenantMailbox
	Source    EntitlementKind
	Day       string // UTC day used for per-source daily accounting
	FreeLimit int    // daily free limit; applies when Source is free_daily
	// SubscriptionLimit is the subscription tier's daily allowance (DEC-24: 10 successful
	// creations). It applies when Source is subscription and is counted the same way the
	// free allowance is — per owner, per UTC day — but against its own counter, because
	// §11.7 requires the sources to stay separate. A zero value means no paid allowance is
	// configured, which refuses the create rather than treating the source as unlimited
	// (the pre-T57 behaviour was the latter on SQLite and a 400 on PostgreSQL).
	SubscriptionLimit int
	IdempotencyKey    string // empty means no idempotency record
	NowMs             int64
	// Deployment is the principal's deployment ("official" / "self_hosted"), recorded on the
	// owner's tenant row when the create provisions it. It comes from the principal rather than
	// being a constant here: the same store serves both deployments, and a tenant row that named
	// the wrong one would misreport which invariants applied to it.
	Deployment string
	// Capacity, when set, makes the create also claim a slot (and the mailbox's
	// reserved bytes) in the queried aggregate capacity row. A nil value means the
	// caller has no capacity material and the create is unconstrained — the
	// embedded single-user instance relies on that, the hosted gateway does not.
	Capacity *CapacityCheck
	// MaxReceiving is how many receiving mailboxes the owner may hold at once, counted in the
	// same transaction as the create (§9.1: one per official account). Zero leaves it unchecked,
	// which only the self-hosted deployment and the migration tool do; the official create
	// path always sets it.
	MaxReceiving int
}

// ReplaysAs reports whether the mailbox an idempotency key already produced answers this request: the same domain
// and the same entitlement source. A key reused for other terms is a conflict, not the earlier mailbox (§9.3,
// 2026-12-01 R52). The address is not compared: unless the caller named one, it is drawn anew on every attempt.
func (r CreateMailboxRequest) ReplaysAs(m TenantMailbox) bool {
	return r.ReplaysTerms(m.DomainID, m.EntitlementSource)
}

// ReplaysTerms is ReplaysAs on the terms an idempotency record keeps for itself, which outlive the mailbox.
func (r CreateMailboxRequest) ReplaysTerms(domainID int64, entitlementSource string) bool {
	return domainID == r.Mailbox.DomainID && entitlementSource == r.Mailbox.EntitlementSource
}

// IdempotencyRetentionMs is how long a create's idempotency record outlives its mailbox at the least (§9.3: at
// least 7 days). A record is pruned once its mailbox is gone and it is this old, so a create retried after the
// mailbox expired or was deleted is answered as gone instead of allocating a second mailbox (2026-12-01 R51).
const IdempotencyRetentionMs int64 = 7 * 24 * 60 * 60 * 1000

// ErrIdempotentMailboxGone is the message of the refusal for a key whose mailbox no longer exists.
const ErrIdempotentMailboxGone = "idempotency_key_mailbox_gone: the mailbox this Idempotency-Key created has expired or been deleted"

// ErrIdempotencyKeyReused is the message of the conflict for a key reused with other terms.
const ErrIdempotencyKeyReused = "idempotency_key_reused: this Idempotency-Key was used for a different domain or entitlement source"

// CapacityCheck is the atomic global-capacity gate for one mailbox creation.
// CountLimit and ByteLimit are the policy ceilings for the queried scope; both
// are enforced against the same row the reservation is written to, so two
// concurrent creates cannot each observe "one slot left" (§9.1).
type CapacityCheck struct {
	Scope      string
	CountLimit int
	ByteLimit  int64
	Reserve    int64
	NowMs      int64
}

// CreateMailboxResult reports the mailbox and whether this call created it. A
// replayed idempotency key returns Created=false and consumes no entitlement.
type CreateMailboxResult struct {
	Mailbox TenantMailbox
	Created bool
	// QuotaUsed is the day's counter of the entitlement source this create consumed: the free counter for a free
	// create, the subscription counter for a paid one, and 0 for a source with no daily counter.
	QuotaUsed int
	// FreeUsed is the day's free-quota counter after this operation, whatever source the create consumed (R96): a
	// paid create reports the free allowance as it stands, not the subscription counter. A replay reports it too.
	FreeUsed int
}

// InboundReceipt is the durable record of one inbound delivery decision. It is
// keyed on the ingress-assigned delivery_id and carries the recipient/body digest
// taken at receipt time, so a redelivery can be answered idempotently and a
// delivery_id reused with different content is a detectable integrity conflict
// rather than a replay (§9.4).
type InboundReceipt struct {
	ID           int64        `json:"id"`
	OwnerID      string       `json:"owner_id"`
	DeliveryID   string       `json:"delivery_id"`
	MailboxID    int64        `json:"mailbox_id"`
	MessageID    int64        `json:"message_id,omitempty"`
	RecipientDig string       `json:"recipient_digest"`
	BodyDigest   string       `json:"body_digest"`
	Outcome      ReceiptState `json:"outcome"` // accepted | rejected
	ReceivedAtMs int64        `json:"received_at_ms"`
}

// ReceiptState is the terminal outcome recorded for a delivery.
type ReceiptState string

const (
	ReceiptAccepted ReceiptState = "accepted"
	ReceiptRejected ReceiptState = "rejected"
)

// InboundDelivery is a parsed, already-durable inbound message awaiting the
// atomic three-message commit: it must insert the message, bump the mailbox
// counter, close reception when the third message lands, and record both the
// quota-free receipt and the outbox event in one transaction (§9.4).
type InboundDelivery struct {
	OwnerID      string
	MailboxID    int64
	DeliveryID   string
	BodyDigest   string
	RecipientDig string
	// DedupKey is the content-derived dedup key (recipient + body digest under a
	// dedicated secret). It is the second deduplication dimension §9.4 asks for:
	// the same content re-presented under a different delivery id is recognised as
	// one message rather than spending a second slot. Empty disables it, in which
	// case the delivery id is the only dedup key.
	DedupKey         string
	MaxMessages      int
	ClosedReadOnlyMs int64 // read-only window after the third message closes reception
	ReceivedAtMs     int64
	FromAddr         string
	ToAddr           string
	Subject          string
	// Snippet, OTPCodes and AttachmentsJSON are the derived content the read path
	// serves. They are computed once at accept time, in the same transaction that
	// stores the message, so a list query never has to parse a blob.
	Snippet         string
	OTPCodes        []string
	BodyText        string
	BodyHTML        string
	AttachmentsJSON string
	// ContentBytes is the decoded content size this delivery occupies against the
	// mailbox reservation.
	ContentBytes int64
	// RawBlobID is the durable staging blob reference: the parsed message is
	// written to storage and confirmed durable before the mailbox row is locked,
	// and the id is recorded in the same transaction that accepts the message. A
	// transaction that rolls back leaves an unreferenced blob that the cleanup pass
	// reclaims, never a referenced message without its bytes.
	RawBlobID int64
}

// InboundResult reports what the atomic commit decided for one delivery.
type InboundResult struct {
	Mailbox         TenantMailbox
	MessageID       int64
	Accepted        bool // false when the message was rejected (window closed / over the limit)
	Replayed        bool // true when an existing receipt answered this delivery_id
	ClosedReception bool // true when this message was the one that closed reception
	// OutboxEventID is the durable event row this commit appended, or 0 when none was
	// written. The caller uses it to mark the event delivered once it has actually
	// published, which is what keeps the fast in-process broadcast and the durable queue
	// from both announcing the same message: publishing then marking means a crash in
	// between costs one duplicate (which a client recovers from), while marking first
	// would cost a lost event.
	OutboxEventID int64
}

// SpendableGrant is one manual grant that can pay for a mailbox at the instant it was read: started, not expired,
// not revoked, with units left.
type SpendableGrant struct {
	GrantID     string
	Remaining   int
	ExpiresAtMs int64 // GrantNoExpiryMs for a grant delivered without an expiry
}

// QuotaLedgerRow is one (owner, day, source) row of the daily quota ledger.
type QuotaLedgerRow struct {
	OwnerID string
	Day     string
	Source  EntitlementKind
	Used    int // accounting value; 0 for sources that are not unit-metered
	// Charged is true when this row represents a real consumption, as opposed to a
	// ledger observation. It is what makes "0 用量" distinguishable from "未记录",
	// so a missing row and a zero row cannot be confused (§16, T38).
	Charged bool
}

// MailboxCapacity is the aggregate active-content picture for an owner or a
// domain, kept in a dedicated counter table so the check and the allocation are
// one row-level update rather than a scan over live content.
type MailboxCapacity struct {
	Scope       string `json:"scope"` // owner_id or "domain:<id>"
	ActiveCount int    `json:"active_count"`
	ActiveBytes int64  `json:"active_bytes"`
	Version     int64  `json:"version"`
}

// OutboxDispatch is one durable event awaiting delivery to its owner.
//
// It is the row form of what the ingress commits alongside an accepted message
// (§9.4): the broadcast is written in the accepting transaction, so an event that
// was committed always exists here even if the process died before anyone listened.
// The row is content-free by construction — an owner, a kind, a resource identity
// and a time — so a dispatcher can move it without ever holding message text.
type OutboxDispatch struct {
	ID      int64
	OwnerID string
	Kind    string
	// ResourceID is the resource whose state changed. For EventNameMailReceived that is
	// the mailbox.
	ResourceID int64
	// ResourceRevision is the resource's new revision. The table is deliberately generic —
	// one outbox serves every event kind — so what counts as a revision is the kind's
	// business, and for an append-only resource the newly appended item *is* the revision.
	// For EventNameMailReceived it is therefore the id of the message that arrived, which is
	// what lets a replayed event carry the same payload as the live one instead of a
	// reduced one.
	ResourceRevision int
	OccurredAtMs     int64
	// Attempt is how many delivery attempts have already been made, so the retry
	// ceiling is enforced from stored state rather than from a counter that a
	// restart would reset.
	Attempt int
}

// AddressTombstonePrefix domain-separates the tombstone digest from any other hash
// of the same address. A pipe is used rather than a NUL because the hosted backend
// computes the same digest in SQL, where a NUL character is not permitted in text —
// the two implementations must agree byte for byte or a retired address could be
// re-issued.
const AddressTombstonePrefix = "nexusmail-address-tombstone-v1|"

// AddressTombstoneDigest is the digest a retired address is recorded under
// (gw_address_tombstones). Both stores compute it the same way; the create path
// asks for it so a caller-chosen address is never issued twice (§9.7).
func AddressTombstoneDigest(address string) string {
	sum := sha256.Sum256([]byte(AddressTombstonePrefix + strings.ToLower(strings.TrimSpace(address))))
	return hex.EncodeToString(sum[:])
}
