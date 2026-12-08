package internalapi

import "encoding/json"

// The command wire contract between the control plane and the gateway (§11.7, §13.5).
//
// §13.5 is explicit that a grant is "Control command + Gateway 应用回执" and that the two services must
// not pretend to be one distributed transaction: the command id is the idempotency key, and the status
// moves pending -> applied/failed only on a receipt. That protocol needs a shape both sides agree on,
// and the shape belongs here rather than in either service's domain package for the same reason the
// credential format does: two independent declarations of one wire protocol drift, and the drift shows
// up as a field the receiver silently reads as zero.
//
// Before this file existed, the protocol was unimplemented on both sides. `GrantService.ApplyReceipt`
// had no caller, no gateway route accepted a command, and a grant therefore stayed `pending` forever —
// the control plane could record that an administrator had given someone credit and the data plane
// would never come to know, so the gift was never usable.

// CommandKindGrantMailboxCredit tells the gateway that an owner has N mailbox-credit units available.
//
// The value is the wire value and is stored verbatim in `control_commands.kind`. It is named once here
// so a rename cannot make the issuer and the applier disagree about what a row means.
const CommandKindGrantMailboxCredit = "grant.mailbox_credit"

// CommandKindRevokeGrant tells the gateway that a manual grant was revoked: its unspent units stop paying for new
// mailboxes (2026-12-01 R38).
const CommandKindRevokeGrant = "grant.revoke"

// RevokeGrantPayload is the body of a grant revocation. The owner is also the command's target.
type RevokeGrantPayload struct {
	GrantID     string `json:"grant_id"`
	UserID      string `json:"user_id"`
	RevokedAtMs int64  `json:"revoked_at_ms"`
}

// CommandKindPurgeOwner tells the gateway that an account was deleted: its content is removed and it may
// not create new mailboxes (§10.3).
const CommandKindPurgeOwner = "owner.purge"

// PurgeOwnerPayload is the body of an owner purge. The owner is also the command's target; the two must
// agree, or the gateway refuses the command rather than choosing one.
type PurgeOwnerPayload struct {
	UserID        string `json:"user_id"`
	RequestedAtMs int64  `json:"requested_at_ms"`
}

// CommandKindEndSessions tells the gateway that sessions of an account ended at Control: signed out, the device
// revoked, retired by the device ceiling, or replaced. The gateway ends what those sessions registered — their
// Live Activities (with a neutral end push only) and their event sockets — and refuses their access tokens for the
// rest of those tokens' lifetime. The account's other sessions are untouched (review round 2, S02/S05).
const CommandKindEndSessions = "session.end"

// EndSessionsPayload is the body of a session end. The owner is also the command's target.
type EndSessionsPayload struct {
	UserID string `json:"user_id"`
	// SessionIDs are the refresh lineages that ended, the `sid` their access tokens carry.
	SessionIDs []string `json:"session_ids"`
	// Reason is a stable machine word (logout, device_revoked, device_replaced), for the receipt only.
	Reason        string `json:"reason"`
	RequestedAtMs int64  `json:"requested_at_ms"`
}

// Command statuses (§13.5). They are the stored values, not display strings.
const (
	CommandStatusPending = "pending"
	CommandStatusApplied = "applied"
	CommandStatusFailed  = "failed"
)

// MaxPendingCommands bounds how many commands one poll returns.
//
// It is declared in the wire contract rather than in either service because both must agree on it: the
// control plane refuses to return more and the gateway refuses to accept more, and a client that expected a
// larger batch would treat a legitimate response as a protocol error. The bound exists so a gateway that has
// been down for a week drains in several passes rather than being handed its entire backlog in one
// response. There is deliberately no query parameter for it — see the handler's own documentation on why a
// filter here would let a caller sweep the command table.
const MaxPendingCommands = 200

// PendingCommand is one command awaiting a receipt.
//
// It carries what the gateway needs to apply the command and nothing about anyone else: the payload
// names the target owner, and the credential — not the payload — is what authorizes the read.
type PendingCommand struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Payload is the kind-specific body, decoded according to Kind.
	Payload json.RawMessage `json:"payload"`
	// TargetUserID is the business user id the command applies to. It is the same value the store is
	// scoped by, so the gateway never has to translate between an account id and an owner id.
	TargetUserID string `json:"target_user_id"`
	// Attempts is how many receipts have been recorded for this command. It lets an applier notice a
	// command that keeps failing instead of retrying it forever in silence.
	Attempts    int   `json:"attempts"`
	CreatedAtMs int64 `json:"created_at_ms"`
}

// PendingCommandsResponse is the gateway's poll result.
//
// `Commands` is never null in a response: an empty deployment returns an empty array, which is a
// different statement from a missing field and is the one a client can branch on without guessing.
type PendingCommandsResponse struct {
	Commands     []PendingCommand `json:"commands"`
	ServerTimeMs int64            `json:"server_time_ms"`
}

// GrantMailboxCreditPayload is the body of a grant command.
//
// The fields are exactly §11.7's grant fields, because the gateway applies the grant rather than
// re-deriving it: the policy version the granted boxes will keep, the window in which the units are
// spendable and the reason an administrator gave all have to travel with the command, or the applier
// would have to invent them.
type GrantMailboxCreditPayload struct {
	// CommandID is echoed so a receipt can name the command it applies to even if it were somehow
	// separated from the id in the path.
	CommandID     string `json:"command_id"`
	GrantID       string `json:"grant_id"`
	UserID        string `json:"user_id"`
	Type          string `json:"type"`
	Units         int    `json:"units"`
	PolicyVersion string `json:"policy_version"`
	StartsAtMs    int64  `json:"starts_at_ms"`
	ExpiresAtMs   int64  `json:"expires_at_ms"`
	Reason        string `json:"reason"`
}

// CommandReceiptRequest is the gateway's acknowledgement of one command.
type CommandReceiptRequest struct {
	// Status is applied or failed. A receipt that said `pending` would be a no-op dressed as a result,
	// so the control plane refuses it.
	Status string `json:"status"`
	// Receipt is the applier's own record of what it did. It is stored verbatim so an operator reading
	// the admin UI sees the gateway's statement rather than a summary the control plane composed.
	Receipt json.RawMessage `json:"receipt,omitempty"`
	// Error explains a failure. It is only set with Status=failed.
	Error string `json:"error,omitempty"`
}

// CommandReceiptResponse reports the command's state after the receipt was recorded.
type CommandReceiptResponse struct {
	CommandID   string `json:"command_id"`
	Status      string `json:"status"`
	AppliedAtMs int64  `json:"applied_at_ms,omitempty"`
	// AlreadyRecorded is true when the command had already left `pending`, so a redelivered receipt is
	// answered with the existing state instead of being counted twice.
	AlreadyRecorded bool  `json:"already_recorded"`
	ServerTimeMs    int64 `json:"server_time_ms"`
}

// The versioned-configuration surface (§17.3).
//
// §17.3's sequence is "schema 校验 → dry-run/影响估算 → 签名版本 → staging → 小比例灰度 → 健康观察 → 正式发布 →
// 各节点 ACK", and it is the last two steps that need a wire: a node asks which version it should run, verifies
// the signature over the document it receives, applies it, and tells the control plane it did.
//
// The three shapes live here, beside the command shapes and for the same reason: the two deployments must agree
// on a path, a payload and a signature input, and a disagreement about any of them looks like a credential or a
// verification failure rather than a version mismatch. Nothing in this file states how a signature is computed —
// that is the deployment's signing choice, and the control plane's own implementation is what a node must match.
const (
	// ConfigRouteBasePath is where a node fetches the version it should run.
	ConfigRouteBasePath = "/internal/v1/config"
	// ConfigAckRouteBasePath is where a node reports the version it applied.
	ConfigAckRouteBasePath = "/internal/v1/config/acks"
	// CodeVersionNotFound is the error code of a fetch for a kind with no published version. A node reads it to
	// tell "nothing has been published" from a 404 the router answered because the route is not mounted there.
	CodeVersionNotFound = "version_not_found"
)

// CurrentConfigResponse is the version a node should be running.
type CurrentConfigResponse struct {
	Kind    string `json:"kind"`
	Version int64  `json:"version"`
	// Body is the document exactly as it was signed, carried as raw bytes so a node verifies the same bytes the
	// control plane signed. Re-encoding it anywhere along the way would break the signature.
	Body      json.RawMessage `json:"body"`
	Signature string          `json:"signature"`
	// SchemaVersion names the schema the document was validated against, so a node can tell an old document from
	// one that fails the current rules.
	SchemaVersion int   `json:"schema_version"`
	PublishedAtMs int64 `json:"published_at_ms"`
	ServerTimeMs  int64 `json:"server_time_ms"`
}

// ConfigAckRequest is a node reporting the version it applied.
type ConfigAckRequest struct {
	Kind    string `json:"kind"`
	Version int64  `json:"version"`
	// NodeID identifies the reporter. It is per-node rather than per-deployment because §17.3's rollout watches
	// each node's health separately, and "the fleet acknowledged" hides the one node that did not.
	NodeID string `json:"node_id"`
}

// ConfigAckResponse is the control plane's record of who has acknowledged.
type ConfigAckResponse struct {
	Kind         string   `json:"kind"`
	Version      int64    `json:"version"`
	Acknowledged []string `json:"acknowledged"`
	// Expected is the node set the rollout is waiting on. An empty list means the control plane was not told
	// which nodes to expect, in which case completeness cannot be assessed and the response says so by omission
	// rather than by an empty acknowledged list.
	Expected     []string `json:"expected,omitempty"`
	ServerTimeMs int64    `json:"server_time_ms"`
}
