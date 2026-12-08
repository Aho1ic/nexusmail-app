package domain

// CommandKindGrantMailboxCredit is the command kind that funds an owner's mailbox-credit balance.
//
// The value is what Control writes into `control_commands.kind` and what the gateway's receipt records, so
// it is named once here rather than spelled out at each end: two literals that must match are a rename away
// from a command the applier silently does not recognise. It is the same string as
// `internalapi.CommandKindGrantMailboxCredit`, which is the wire declaration; a test pins the two together.
const CommandKindGrantMailboxCredit = "grant.mailbox_credit"

// CommandKindPurgeOwner tells the gateway that an account was deleted at Control: its mailboxes and
// messages are removed and the owner may not create new ones (§10.3: "接受删除请求后立即停止新建/收信…清理 B
// 内容"). It is the same string as `internalapi.CommandKindPurgeOwner`; a test pins the two together.
const CommandKindPurgeOwner = "owner.purge"

// CommandKindEndSessions tells the gateway that some of an owner's sessions ended at Control (signed out, device
// revoked or replaced), so what they registered ends with them. It is the same string as
// `internalapi.CommandKindEndSessions`; a test pins the two together.
const CommandKindEndSessions = "session.end"

// CommandKindRevokeGrant tells the gateway that Control revoked a manual grant: its unspent units stop being
// spendable (2026-12-01 R38). It is the same string as `internalapi.CommandKindRevokeGrant`; a test pins the two
// together.
const CommandKindRevokeGrant = "grant.revoke"

// GrantNoExpiryMs is the expiry recorded for a grant delivered without one.
const GrantNoExpiryMs int64 = 1<<63 - 1

// OwnerPurgeResult is the gateway's record of a purge.
type OwnerPurgeResult struct {
	// Mailboxes is how many mailboxes the purge removed; zero on a replay.
	Mailboxes   int
	AppliedAtMs int64
}

// Commands the control plane hands to the gateway, and the records of their application (§13.5).
//
// §13.5 describes the grant protocol as "Control command + Gateway 应用回执" and is explicit that this
// is not a distributed transaction: the command id is the idempotency key, the status moves
// pending -> applied/failed only on a receipt, and a redelivery of the same id must not apply twice.
// These types are the gateway's half of that protocol — what it is asked to apply, and what it records
// so that "apply once" is a property of the store rather than of the worker's bookkeeping.

// GrantCommand is one mailbox-credit grant the control plane has issued.
//
// The owner is named by the command rather than derived from a request: the gateway applies a grant
// because Control issued it, not because a caller asked. `OwnerID` is the control plane's business user
// id, which is the same value the tenant store is keyed by — one id space, so no translation layer can
// disagree with the other side about who a grant belongs to.
type GrantCommand struct {
	// CommandID is the idempotency key across the two services. It is supplied by the control plane and
	// stored on the receipt, so a redelivery of the same command finds its own record.
	CommandID string
	// GrantID names the control plane's grant record, kept for auditability: an operator reading the
	// gateway's receipts can see which grant a balance increase came from.
	GrantID string
	OwnerID string
	// Units is the number of mailbox creations the grant pays for.
	Units int
	// PolicyVersion is the policy the granted mailboxes keep. It is stored with the receipt so the
	// gateway's record says what the units were granted under, even though the pooled balance it feeds
	// carries no per-unit terms of its own.
	PolicyVersion string
	StartsAtMs    int64
	ExpiresAtMs   int64
	Reason        string
}

// GrantCommandResult reports what applying a command did.
type GrantCommandResult struct {
	// Applied is false when this command id had already been applied, so the balance was not increased
	// a second time. A redelivery is answered with Applied=false rather than an error: the command is
	// satisfied, and reporting a failure would make the control plane retry a delivery that worked.
	Applied bool
	// Remaining is the owner's units spendable at the call — from grants that started, have not expired and
	// were not revoked — so the receipt states the observed result rather than a number the applier computed
	// and did not check.
	Remaining int
	// AppliedAtMs is when the effect was first recorded. On a redelivery it is the original time, which
	// is what makes the receipt for a replay say the same thing the first one did.
	AppliedAtMs int64
}
