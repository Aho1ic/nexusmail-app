package gatewayv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"nexusmail/internal/control/internalapi"
	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// ControlCommandClient applies the control plane's commands to this deployment's own state (§11.7, §13.5).
//
// §13.5 describes a grant as "Control command + Gateway 应用回执" and says outright that this is not a
// distributed transaction. Something therefore has to carry the command from one database to the other and
// carry the receipt back, and this is that something. Until it existed, `GrantService.ApplyReceipt` had no
// caller, no route delivered a command to the gateway, and an administrator's gift stayed `pending`
// forever: the control plane recorded credit that the data plane never learned about, so the account it
// was meant for could not spend it.
//
// Three properties decide the shape:
//
//   - The command id is the idempotency key, and it is enforced in the store rather than here. A worker can
//     die between applying a command and acknowledging it, so the redelivery has to be safe by
//     construction; `ports.CommandApplier`'s contract is where that lives and this file relies on it
//     instead of duplicating a ledger of what it has processed.
//   - A failure to apply is reported as `failed` with a reason, not retried forever in silence. §11.7
//     requires the admin UI to show pending *and* failed, so a command that cannot be applied must reach a
//     terminal state an operator can see. The control plane decides whether to reissue it.
//   - The credential is minted per request with a short TTL, exactly as the entitlement resolver's is, so a
//     leaked log line is not a permanent key and the two directions of the trust relationship stay
//     independent: reading entitlements and acknowledging commands are separate scopes.
type ControlCommandClient struct {
	endpoint string
	auth     *internalapi.Authenticator
	applier  ports.CommandApplier
	client   *http.Client
	now      func() time.Time
	// ender ends what a Control session registered here (session.end, and owner.purge after a purge). Nil when
	// the deployment holds no per-session state; a session.end is then acknowledged with nothing to end.
	ender SessionEnder
	// batch bounds one poll. It is smaller than any reasonable deployment's backlog, so a gateway that has
	// been down for a week drains in several passes instead of allocating the whole queue at once.
	batch int
}

// CommandClientConfig configures the client.
type CommandClientConfig struct {
	// BaseURL is the control plane's origin, e.g. "http://control:8080". The internal route path is
	// appended from `internalapi.RouteBasePath`, so the two deployments cannot disagree about where the
	// surface is.
	BaseURL string
	// Batch is how many commands one poll may return. Defaults to
	// `internalapi.MaxPendingCommands`, which is also the control plane's own bound.
	Batch int
}

// NewControlCommandClient builds the client.
//
// Every collaborator is required. A client without an applier could not apply anything, and one without an
// authenticator would either send an unauthenticated request or, worse, be made to accept one.
func NewControlCommandClient(
	cfg CommandClientConfig, auth *internalapi.Authenticator, applier ports.CommandApplier,
	client *http.Client, now func() time.Time,
) (*ControlCommandClient, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("the control command client requires a base URL")
	}
	parsed, err := url.Parse(base)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		// A base URL that is not an absolute origin would silently produce requests to a relative path,
		// which the http client turns into an error the worker reports as a transport failure rather than
		// a configuration one.
		return nil, errors.New("the control command client requires an absolute http or https base URL")
	}
	if auth == nil {
		return nil, errors.New("the control command client requires the internal authenticator")
	}
	if applier == nil {
		return nil, errors.New("the control command client requires a command applier")
	}
	if client == nil {
		// A bounded default: the poll is a small JSON read and a small write, and a worker that blocks on a
		// hung control plane must not hold its goroutine open beyond one interval.
		client = &http.Client{Timeout: 15 * time.Second}
	}
	if now == nil {
		now = time.Now
	}
	batch := cfg.Batch
	if batch <= 0 {
		batch = internalapi.MaxPendingCommands
	}
	if batch > internalapi.MaxPendingCommands {
		batch = internalapi.MaxPendingCommands
	}
	return &ControlCommandClient{
		endpoint: base + internalapi.RouteBasePath,
		auth:     auth,
		applier:  applier,
		client:   client,
		now:      now,
		batch:    batch,
	}, nil
}

// WithSessionEnder makes session.end and owner.purge end what the sessions registered here, and returns the client.
func (c *ControlCommandClient) WithSessionEnder(ender SessionEnder) *ControlCommandClient {
	c.ender = ender
	return c
}

// RunOnce polls the pending commands and applies each, reporting a receipt for every one.
//
// It returns how many commands it applied or acknowledged. A per-command failure is reported to the control
// plane as `failed` and does not abort the pass: one malformed command must not wedge the queue behind it,
// which is the failure mode a worker that returned on the first error would create.
func (c *ControlCommandClient) RunOnce(ctx context.Context) (int, error) {
	commands, err := c.pending(ctx)
	if err != nil {
		return 0, err
	}
	handled := 0
	for _, command := range commands {
		if err := c.apply(ctx, command); err != nil {
			// An error here means the *receipt* could not be delivered, not that the application failed:
			// an application failure is reported as a `failed` receipt, which is a successful call. So the
			// command stays pending on the control plane and will be offered again, which is the correct
			// recovery — the applier is idempotent, so a re-offer of a command that was applied is
			// answered rather than re-applied.
			return handled, fmt.Errorf("apply command %s: %w", command.ID, err)
		}
		handled++
	}
	return handled, nil
}

// pending fetches the commands awaiting a receipt.
func (c *ControlCommandClient) pending(ctx context.Context) ([]internalapi.PendingCommand, error) {
	credential, err := c.auth.Issue("gateway", []string{internalapi.ScopeCommandReceipt}, time.Minute, "")
	if err != nil {
		return nil, fmt.Errorf("issue internal credential: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(internalapi.HeaderName, credential)
	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("control command poll: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// The body is drained and discarded: it is an internal error envelope, and logging bodies on a
		// periodic path is how secrets reach log stores.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("control command poll returned %d", resp.StatusCode)
	}
	var payload internalapi.PendingCommandsResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode control commands: %w", err)
	}
	if len(payload.Commands) > c.batch {
		// The control plane is expected to honour the bound; a response larger than it is refused rather
		// than truncated, because silently dropping the tail would leave commands pending with nothing
		// saying why.
		return nil, fmt.Errorf("control returned %d commands, more than the %d requested", len(payload.Commands), c.batch)
	}
	return payload.Commands, nil
}

// statusRetryLater is perform's answer for a command that could not be applied for a reason that may pass
// (the store was unreachable, a deadlock victim, a timeout). No receipt is sent, so the command stays
// pending on the control plane and is offered again at the next poll; a `failed` receipt is final there.
const statusRetryLater = ""

// apply performs one command and reports the receipt.
func (c *ControlCommandClient) apply(ctx context.Context, command internalapi.PendingCommand) error {
	status, receipt, errText := c.perform(ctx, command)
	if status == statusRetryLater {
		slog.Warn("a control command will be retried at the next poll", "command_id", command.ID, "kind", command.Kind)
		return nil
	}
	return c.receipt(ctx, command.ID, status, receipt, errText)
}

// perform applies one command and returns what the receipt should say.
//
// An unrecognised kind is a `failed` receipt rather than a skipped command: a command this build cannot
// apply is a deployment mismatch an operator needs to see, and leaving it pending would leave the admin UI
// showing a delivery that is neither working nor broken.
func (c *ControlCommandClient) perform(ctx context.Context, command internalapi.PendingCommand) (string, json.RawMessage, string) {
	switch command.Kind {
	case domain.CommandKindGrantMailboxCredit:
		return c.applyGrant(ctx, command)
	case domain.CommandKindRevokeGrant:
		return c.applyRevokeGrant(ctx, command)
	case domain.CommandKindPurgeOwner:
		return c.applyPurge(ctx, command)
	case domain.CommandKindEndSessions:
		return c.applyEndSessions(command)
	default:
		return internalapi.CommandStatusFailed, nil,
			fmt.Sprintf("this gateway build does not apply the command kind %q", command.Kind)
	}
}

// applyGrant decodes a grant command and applies it to the owner's balance.
func (c *ControlCommandClient) applyGrant(ctx context.Context, command internalapi.PendingCommand) (string, json.RawMessage, string) {
	var payload internalapi.GrantMailboxCreditPayload
	if err := json.Unmarshal(command.Payload, &payload); err != nil {
		return internalapi.CommandStatusFailed, nil, "the grant payload is not decodable"
	}
	if payload.UserID != "" && command.TargetUserID != "" && payload.UserID != command.TargetUserID {
		// The payload naming one owner while the command's target names another is an inconsistency that
		// could only come from a bug or tampering. Refusing to guess which is authoritative is the only
		// safe answer: applying it to either could credit the wrong account.
		return internalapi.CommandStatusFailed, nil, "the grant payload names a different owner than the command"
	}
	ownerID := command.TargetUserID
	if ownerID == "" {
		ownerID = payload.UserID
	}

	result, err := c.applier.ApplyGrantCommand(ctx, domain.GrantCommand{
		CommandID:     command.ID,
		GrantID:       payload.GrantID,
		OwnerID:       ownerID,
		Units:         payload.Units,
		PolicyVersion: payload.PolicyVersion,
		StartsAtMs:    payload.StartsAtMs,
		ExpiresAtMs:   payload.ExpiresAtMs,
		Reason:        payload.Reason,
	})
	if err != nil {
		// A store failure is reported as `failed` so the operator sees it, rather than being retried in
		// silence forever. The control plane is free to reissue the same command id.
		slog.Error("applying a grant command failed", "command_id", command.ID, "owner", ownerID, "err", err)
		return internalapi.CommandStatusFailed, nil, "the gateway could not apply the grant: " + err.Error()
	}

	// The receipt is the applier's own record, so the admin UI shows the gateway's statement rather than a
	// summary the control plane composed. `applied` is false on a replay, and saying so is what lets an
	// operator tell "we credited this twice" from "we were asked twice and credited once".
	body, err := json.Marshal(map[string]any{
		"grant_id":      payload.GrantID,
		"owner_id":      ownerID,
		"units":         payload.Units,
		"remaining":     result.Remaining,
		"applied_at_ms": result.AppliedAtMs,
		"replayed":      !result.Applied,
	})
	if err != nil {
		return internalapi.CommandStatusApplied, nil, ""
	}
	return internalapi.CommandStatusApplied, body, ""
}

// applyRevokeGrant stops a revoked grant's unspent units from paying (R38). The revocation is idempotent at the
// store, so a store failure leaves the command pending for the next poll rather than failing it for good: a
// failed receipt is final at Control, and a grant that stayed spendable is the defect this command exists for.
func (c *ControlCommandClient) applyRevokeGrant(ctx context.Context, command internalapi.PendingCommand) (string, json.RawMessage, string) {
	var payload internalapi.RevokeGrantPayload
	if err := json.Unmarshal(command.Payload, &payload); err != nil {
		return internalapi.CommandStatusFailed, nil, "the revocation payload is not decodable"
	}
	ownerID := command.TargetUserID
	if ownerID == "" || payload.GrantID == "" || (payload.UserID != "" && payload.UserID != ownerID) {
		return internalapi.CommandStatusFailed, nil, "the revocation does not name one owner and one grant"
	}
	revoker, ok := c.applier.(ports.GrantRevoker)
	if !ok {
		return internalapi.CommandStatusFailed, nil, "this gateway store cannot revoke a grant"
	}
	if err := revoker.RevokeGrantCommand(ctx, ownerID, payload.GrantID, payload.RevokedAtMs); err != nil {
		slog.Error("applying a grant revocation failed; it stays pending", "command_id", command.ID, "err", err)
		return statusRetryLater, nil, ""
	}
	body, err := json.Marshal(map[string]any{"grant_id": payload.GrantID, "owner_id": ownerID, "revoked": true})
	if err != nil {
		return internalapi.CommandStatusApplied, nil, ""
	}
	return internalapi.CommandStatusApplied, body, ""
}

// applyPurge removes a deleted account's content (§10.3). The owner is the command's target: a purge is
// applied because Control issued it, and a payload naming a different owner is refused rather than guessed.
func (c *ControlCommandClient) applyPurge(ctx context.Context, command internalapi.PendingCommand) (string, json.RawMessage, string) {
	var payload internalapi.PurgeOwnerPayload
	if err := json.Unmarshal(command.Payload, &payload); err != nil {
		return internalapi.CommandStatusFailed, nil, "the purge payload is not decodable"
	}
	ownerID := command.TargetUserID
	if ownerID == "" || (payload.UserID != "" && payload.UserID != ownerID) {
		return internalapi.CommandStatusFailed, nil, "the purge command does not name one owner"
	}
	purger, ok := c.applier.(ports.OwnerPurger)
	if !ok {
		return internalapi.CommandStatusFailed, nil, "this gateway store cannot purge an account"
	}
	result, err := purger.PurgeOwner(ctx, ownerID, c.now().UnixMilli())
	if err != nil {
		// A purge that failed is not a purge that cannot be done: the store error is almost always transient,
		// and a `failed` receipt is final on the control plane, which re-enqueues nothing under the same id.
		// That left a deleted account's mailboxes receiving after one dropped connection. The purge is
		// idempotent, so the command is left pending and applied again at the next poll.
		slog.Error("applying a purge command failed; it stays pending", "command_id", command.ID, "err", err)
		return statusRetryLater, nil, ""
	}
	if c.ender != nil {
		// The account is gone: its Live Activities get a neutral end and its sockets close.
		c.ender.EndOwner(ownerID)
	}
	body, err := json.Marshal(map[string]any{
		"owner_id":          ownerID,
		"mailboxes_removed": result.Mailboxes,
		"applied_at_ms":     result.AppliedAtMs,
	})
	if err != nil {
		return internalapi.CommandStatusApplied, nil, ""
	}
	return internalapi.CommandStatusApplied, body, ""
}

// applyEndSessions ends what sessions Control ended had registered here (review round 2, S02/S05). It holds no
// store state, so it cannot fail and a redelivery ends nothing twice.
func (c *ControlCommandClient) applyEndSessions(command internalapi.PendingCommand) (string, json.RawMessage, string) {
	var payload internalapi.EndSessionsPayload
	if err := json.Unmarshal(command.Payload, &payload); err != nil {
		return internalapi.CommandStatusFailed, nil, "the session end payload is not decodable"
	}
	ownerID := command.TargetUserID
	if ownerID == "" || (payload.UserID != "" && payload.UserID != ownerID) {
		return internalapi.CommandStatusFailed, nil, "the session end command does not name one owner"
	}
	sessions := make([]string, 0, len(payload.SessionIDs))
	for _, session := range payload.SessionIDs {
		if session = strings.TrimSpace(session); session != "" {
			sessions = append(sessions, session)
		}
	}
	if len(sessions) == 0 {
		return internalapi.CommandStatusFailed, nil, "the session end command names no session"
	}
	if c.ender != nil {
		c.ender.EndSessions(ownerID, sessions)
	}
	body, err := json.Marshal(map[string]any{
		"owner_id": ownerID, "sessions_ended": len(sessions), "applied_at_ms": c.now().UnixMilli(),
	})
	if err != nil {
		return internalapi.CommandStatusApplied, nil, ""
	}
	return internalapi.CommandStatusApplied, body, ""
}

// receipt posts one command's acknowledgement.
func (c *ControlCommandClient) receipt(ctx context.Context, commandID, status string, receipt json.RawMessage, errText string) error {
	credential, err := c.auth.Issue("gateway", []string{internalapi.ScopeCommandReceipt}, time.Minute, "")
	if err != nil {
		return fmt.Errorf("issue internal credential: %w", err)
	}
	body, err := json.Marshal(internalapi.CommandReceiptRequest{
		Status: status, Receipt: receipt, Error: errText,
	})
	if err != nil {
		return err
	}
	// The command id is path-escaped: it is opaque and high-entropy, and a value containing a slash would
	// otherwise address a different route.
	target := c.endpoint + "/" + url.PathEscape(commandID) + "/receipt"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set(internalapi.HeaderName, credential)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("control command receipt: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("control command receipt returned %d", resp.StatusCode)
	}
	return nil
}

// CommandWorker polls the control plane on an interval.
type CommandWorker struct {
	client   *ControlCommandClient
	interval time.Duration
	onError  func(error)
}

// CommandWorkerConfig configures the worker.
type CommandWorkerConfig struct {
	// Interval is how often the queue is polled. Defaults to 10 seconds: a grant is an operator action
	// whose effect the operator is watching for, so the delay has to be short enough that the admin UI
	// showing `pending` for a minute is a bug rather than the design.
	Interval time.Duration
	// OnError is called with a poll failure. A failure is not fatal: the next pass retries, and a worker
	// that exited on a control-plane blip would stop applying grants until someone restarted the process.
	OnError func(error)
}

// NewCommandWorker builds the worker.
func NewCommandWorker(client *ControlCommandClient, cfg CommandWorkerConfig) (*CommandWorker, error) {
	if client == nil {
		return nil, errors.New("the command worker requires a client")
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	return &CommandWorker{client: client, interval: interval, onError: cfg.OnError}, nil
}

// Run polls until the context is cancelled.
//
// The first pass runs immediately rather than after one interval, so a gateway that starts with commands
// already queued does not add an interval of avoidable delay to a grant an administrator is watching.
func (w *CommandWorker) Run(ctx context.Context) {
	run := func() {
		handled, err := w.client.RunOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				// A cancelled context surfaces here as a transport error; shutdown is not a failure to
				// report.
				return
			}
			if w.onError != nil {
				w.onError(err)
			}
			return
		}
		if handled > 0 {
			slog.Info("applied control commands", "count", handled)
		}
	}
	run()
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}
