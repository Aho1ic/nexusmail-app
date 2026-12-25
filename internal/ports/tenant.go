package ports

import (
	"context"

	"nexusmail/internal/domain"
)

// GatewayTenantStore is the unified, owner-scoped persistence contract shared by
// the SQLite (embedded / self-hosted) and PostgreSQL (official hosted) backends.
// A single contract test exercises both so the two cannot drift. Every read and
// write is scoped to an owner: a store must never return another owner's rows,
// which the PostgreSQL backend enforces with row-level security and the SQLite
// backend with an explicit owner predicate.
type GatewayTenantStore interface {
	// EnsureTenant creates the owner's tenant row if absent. Idempotent.
	EnsureTenant(ctx context.Context, ownerID, deployment string, nowMs int64) error
	// CreateTenantMailbox inserts a mailbox for m.OwnerID and returns it with its id.
	CreateTenantMailbox(ctx context.Context, m domain.TenantMailbox) (domain.TenantMailbox, error)
	// GetTenantMailbox returns the owner's mailbox or ErrNotFound. A mailbox owned
	// by a different owner is reported as not found, never returned.
	GetTenantMailbox(ctx context.Context, ownerID string, id int64) (domain.TenantMailbox, error)
	// ListTenantMailboxes returns the owner's mailboxes, newest first.
	ListTenantMailboxes(ctx context.Context, ownerID string) ([]domain.TenantMailbox, error)
	// CreateMailboxWithEntitlement atomically consumes the requested entitlement
	// (free daily quota within the day limit, or a manual-grant balance) and
	// creates the mailbox, recording the idempotency key and the daily quota-ledger
	// row in the same transaction. A replayed key returns the original mailbox with
	// Created=false and consumes nothing again, even across a UTC day boundary.
	// When req.Capacity is set the creation is additionally gated on that scope's
	// aggregate capacity and reserves the mailbox's content budget; ErrUnavailable
	// when the scope is full. ErrExhausted when the free quota or grant balance is
	// spent.
	CreateMailboxWithEntitlement(ctx context.Context, req domain.CreateMailboxRequest) (domain.CreateMailboxResult, error)
	// SetGrantBalance sets an owner's manual-grant balance. Used by the grants
	// service (T34) and by tests to seed a balance.
	SetGrantBalance(ctx context.Context, ownerID string, remaining int, nowMs int64) error
	// SpendableGrants lists the owner's grants a manual_grant create could spend at nowMs, in the order they
	// would be spent (earliest expiry first). A grant that has not started, expired, was revoked or is used up
	// is absent, so the list never offers a unit the create path would refuse.
	SpendableGrants(ctx context.Context, ownerID string, nowMs int64) ([]domain.SpendableGrant, error)
	// LookupIdempotentMailbox returns the mailbox a create recorded under an idempotency
	// key, so a client that lost the response to a create can ask what happened to its key
	// instead of replaying it blindly. An unknown key is ErrNotFound, and the lookup is
	// owner-scoped: another owner's key is ErrNotFound, never a row.
	LookupIdempotentMailbox(ctx context.Context, ownerID, idempotencyKey string) (domain.TenantMailbox, error)
	// InboundReceipt returns the recorded receipt for an ingress delivery_id, or
	// ErrNotFound. It is how a redelivery is answered idempotently instead of being
	// counted a second time (§9.4).
	InboundReceipt(ctx context.Context, ownerID, deliveryID string) (domain.InboundReceipt, error)
	// CommitInboundDelivery atomically inserts the message, advances the mailbox
	// counter (closing reception at the third message), records the receipt and
	// writes the outbox event. It returns Accepted=false without an error when the
	// mailbox can no longer receive, so a legitimate late delivery is a decision,
	// not a failure. A replayed delivery_id returns Replayed=true and inserts
	// nothing.
	CommitInboundDelivery(ctx context.Context, delivery domain.InboundDelivery) (domain.InboundResult, error)
	// ResolveRecipient maps a globally unique recipient address to the mailbox that
	// owns it, for the trusted ingress path. It is the one lookup that is not
	// owner-scoped, because the ingress learns the owner from the address; it
	// returns routing fields only and must never expose message content. An
	// unknown or unowned address is ErrNotFound.
	ResolveRecipient(ctx context.Context, address string) (domain.TenantMailbox, error)
	// QuotaLedger returns the owner's daily quota consumption for a UTC day,
	// per entitlement source. Sources with no row for the day are absent rather
	// than reported as zero.
	QuotaLedger(ctx context.Context, ownerID, day string) ([]domain.QuotaLedgerRow, error)
	// Capacity returns the aggregate active-content counters for a scope, creating
	// the zero row when absent.
	Capacity(ctx context.Context, scope string) (domain.MailboxCapacity, error)
	// ReleaseMailboxReservation returns a mailbox's reserved bytes to its capacity
	// scope. An empty scope means the scope the reservation recorded when it was made.
	// scope. Called once the read window ends; it never deletes content.
	ReleaseMailboxReservation(ctx context.Context, ownerID, scope string, mailboxID int64, nowMs int64) error
	// ExpireMailboxes closes mailboxes whose read window has passed and returns the
	// ones transitioned, in bounded batches. It is driven by the authoritative
	// database time passed in, never by the cleaning process's wall clock, so a
	// delayed sweep cannot extend a deadline (§9.2).
	ExpireMailboxes(ctx context.Context, nowMs int64, limit int) ([]domain.TenantMailbox, error)
	// PurgeExpiredMailboxes physically deletes mailboxes that have been past their
	// read window for longer than graceMs, returning the deleted ids. Content is
	// removed here; the read path already refuses it long before (§9.7).
	// Each deleted address is retired in the tombstone table in the same transaction,
	// so an address can never be re-issued to a new owner under a late delivery.
	PurgeExpiredMailboxes(ctx context.Context, nowMs, graceMs int64, limit int) ([]int64, error)
	// AddressRetired reports whether an address was ever issued and then retired. The
	// create path consults it so an address is never handed out a second time. It
	// takes the digest, not the address, so the record stays non-reversible.
	AddressRetired(ctx context.Context, addressDigest string) (bool, error)
	// ListTenantMessages returns one page of a mailbox's messages, newest first.
	// Owner is mandatory: a mailbox owned by someone else is reported as not found,
	// and the cursor is validated against the same owner so a cursor cannot be moved
	// between tenants.
	ListTenantMessages(ctx context.Context, ownerID string, mailboxID int64, cursor string, limit int) (domain.TenantMessagePage, error)
	// GetTenantMessage returns one message the owner is allowed to read. A message
	// belonging to another owner is ErrNotFound, never a filtered row.
	GetTenantMessage(ctx context.Context, ownerID string, mailboxID, messageID int64) (domain.TenantMessage, error)
	// SetTenantMessageFlags updates the mutable flags under an optimistic lock.
	// revision must equal the stored revision; a mismatch is ErrConflict so a client
	// cannot silently overwrite a concurrent change.
	SetTenantMessageFlags(ctx context.Context, ownerID string, mailboxID, messageID int64, revision int, patch MessageFlagsPatch) (domain.TenantMessage, error)
	// DeleteTenantMessage removes one message, owner-scoped.
	DeleteTenantMessage(ctx context.Context, ownerID string, mailboxID, messageID int64) error
	// GetTenantMessageByID returns a message by id alone, still owner-scoped. The
	// alternative — requiring the caller to supply the mailbox — would not strengthen
	// anything (the owner predicate is the authorization) and would force a client to
	// carry a mailbox id it does not otherwise need.
	GetTenantMessageByID(ctx context.Context, ownerID string, messageID int64) (domain.TenantMessage, error)
	// DeleteTenantMailbox removes a mailbox and cascades to its messages, receipts and
	// reservation. It is owner-scoped: a foreign id deletes nothing.
	DeleteTenantMailbox(ctx context.Context, ownerID string, mailboxID int64) error
	// ExtendTenantMailbox moves accept_until/read_until forward by the requested
	// duration and returns the updated mailbox. It is capability-gated by the caller,
	// not here: this method must not be the place a policy is enforced, or the
	// enforcement would be invisible to the handler that owns it.
	ExtendTenantMailbox(ctx context.Context, ownerID string, mailboxID, durationMs int64) (domain.TenantMailbox, error)
	// Ping reports whether the backend is reachable. It is what a readiness probe
	// consults, so it must perform a real round trip rather than report a cached state:
	// a probe that answers from memory keeps a broken container in rotation.
	Ping(context.Context) error
}

// OutboxDispatcher is the durable half of the gateway's event delivery (§9.4).
//
// It is a separate port from GatewayTenantStore because its scope is different in
// kind: ClaimOutboxEvents deliberately crosses owners. The broadcast written by an
// accepting transaction belongs to whichever tenant received the mail, and a worker
// that drains the queue must find rows it does not own. Keeping it out of the tenant
// store is what makes that exception visible instead of one more owner-scoped method
// whose scope silently stops applying.
//
// It is intentionally not part of GatewayTenantStore: a backend could serve tenants
// correctly and still have no dispatcher, and forcing every implementor to grow these
// methods would have made the boundary read as an afterthought.
type OutboxDispatcher interface {
	OutboxMark
	// ClaimOutboxEvents leases up to limit due, undelivered events for dispatching, and
	// skips rows whose attempt count has reached maxAttempts so an event that cannot be
	// delivered is not retried forever. A claimed event is hidden from other workers
	// until its lease elapses, so a crashed worker's rows are retried rather than lost.
	ClaimOutboxEvents(ctx context.Context, nowMs, leaseMs int64, limit, maxAttempts int) ([]domain.OutboxDispatch, error)
	// UndispatchedOutboxCount reports the undelivered depth across every tenant, so a
	// backlog is observable rather than inferred from clients reporting missing events.
	UndispatchedOutboxCount(ctx context.Context) (int, error)
}

// OutboxMark records that one event has actually been published.
//
// It is split out of OutboxDispatcher because two callers need it and only one of them
// should ever claim: the ingress marks the single event it just published in-process, while
// the dispatcher is the only party allowed to take rows nobody has delivered. Narrowing the
// receiver's view to this one method means a composition mistake cannot hand the ingress the
// ability to sweep the queue.
type OutboxMark interface {
	// MarkOutboxDispatched records that an event's owner has been notified. It is
	// conditional on the row still being undelivered, so a duplicate mark from a
	// retried dispatch cannot move a completed row's timestamp.
	MarkOutboxDispatched(ctx context.Context, id int64, nowMs int64) error
}

// MessageFlagsPatch carries the client-settable message flags. A nil field means
// "unchanged", so a patch that omits is_read cannot clear it by accident.
type MessageFlagsPatch struct {
	IsRead    *bool
	IsStarred *bool
}

// CommandApplier applies a control-plane command to the gateway's own state and records that it did
// (§11.7, §13.5).
//
// It is a separate port from GatewayTenantStore because its scope is different in kind, exactly as
// OutboxDispatcher is: applying a grant touches the owner's balance and inserts a record keyed by a
// command id issued in another database, and a worker that drains the command queue must find rows
// addressed to owners other than any request's. Keeping it out of the tenant store is what makes that
// exception visible rather than one more owner-scoped method whose scope silently stopped applying.
//
// ApplyGrantCommand must be idempotent on CommandID. A second call with the same id returns
// Applied=false and changes nothing: §13.5 requires the command id to be the idempotency key across the
// two services, and the reason it must be the *store* that enforces this rather than the worker is that
// a worker can crash between applying and acknowledging, in which case the command is redelivered and
// nothing but the record can tell the second delivery from the first.
type CommandApplier interface {
	ApplyGrantCommand(ctx context.Context, command domain.GrantCommand) (domain.GrantCommandResult, error)
}

// GrantRevoker stops a delivered grant from being spent (2026-12-01 R38). It is idempotent, and a revocation
// that arrives before its grant is kept, so the grant's later delivery stays revoked.
type GrantRevoker interface {
	RevokeGrantCommand(ctx context.Context, ownerID, grantID string, revokedAtMs int64) error
}

// AppliedConfig is one kind of control-plane configuration this node has verified and applied (§17.3).
//
// It is declared here rather than in the SQLite store because the node's half of §17.3 is a port: the client that
// fetches and verifies a version must not depend on which database the node happens to use, and a test of that
// client should be able to supply a signed document without building a store.
type AppliedConfig struct {
	Kind    string
	Version int64
	// Body is the document exactly as it was signed. It is carried as bytes rather than decoded because the
	// signature covers these bytes: decoding and re-encoding would change key order and whitespace, and the
	// stored copy would no longer verify against its own signature.
	Body      []byte
	Signature string
	// AppliedAtMs is when this node accepted the version.
	AppliedAtMs int64
	// AckedVersion and AckedAtMs are what this node last told the control plane. A version applied but not yet
	// acknowledged is the state a retrying worker produces, and forgetting it would leave a rollout waiting on a
	// node that is already up to date.
	AckedVersion int64
	AckedAtMs    int64
}

// ConfigApplier is the node's own record of the configuration it verified (§17.3).
type ConfigApplier interface {
	// SaveAppliedConfig records a version whose signature has been verified.
	SaveAppliedConfig(ctx context.Context, applied AppliedConfig) error
	// AppliedConfig returns the version in force for a kind, or ErrNotFound when none has been applied.
	AppliedConfig(ctx context.Context, kind string) (AppliedConfig, error)
	// RecordConfigAck records that this node told the control plane which version it runs.
	RecordConfigAck(ctx context.Context, kind string, version int64, nowMs int64) error
	// UnacknowledgedConfig returns the versions applied but not yet acknowledged.
	UnacknowledgedConfig(ctx context.Context) ([]AppliedConfig, error)
}

// ReadLeaseRenewer extends a mailbox's offline read lease after an authenticated online
// read (DEC-22: "授权到期必须联网续验"). It is a separate seam rather than a method of
// GatewayTenantStore so a store that cannot renew is visible at composition: the
// transport then refuses on the stale lease rather than pretending to have renewed it.
type ReadLeaseRenewer interface {
	// RenewTenantReadLease raises the lease to leaseUntilMs, never lowering it and never
	// past the mailbox's read deadline, and returns the updated mailbox.
	RenewTenantReadLease(ctx context.Context, ownerID string, mailboxID, leaseUntilMs int64) (domain.TenantMailbox, error)
}

// OwnerPurger removes a deleted account's content from the data plane (§10.3). It is a separate seam
// because only a store that can be reached by Control — the official deployment — receives the
// command; a store that cannot purge reports the command failed rather than pretending to apply it.
type OwnerPurger interface {
	// PurgeOwner deletes every mailbox the owner holds (and with them their messages and receipts),
	// releases their capacity, retires their addresses, and marks the owner deleted so no new mailbox
	// is created for it. It is idempotent: a replay removes nothing further.
	PurgeOwner(ctx context.Context, ownerID string, nowMs int64) (domain.OwnerPurgeResult, error)
}
