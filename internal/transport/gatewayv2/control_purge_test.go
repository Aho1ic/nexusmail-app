package gatewayv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/control/internalapi"
	"nexusmail/internal/domain"
)

// purgingApplier is a store that can apply grants and purge owners, recording what it was asked.
type purgingApplier struct {
	mu     sync.Mutex
	purged []string
	err    error
}

func (a *purgingApplier) ApplyGrantCommand(context.Context, domain.GrantCommand) (domain.GrantCommandResult, error) {
	return domain.GrantCommandResult{}, errors.New("not used")
}

func (a *purgingApplier) PurgeOwner(_ context.Context, ownerID string, nowMs int64) (domain.OwnerPurgeResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return domain.OwnerPurgeResult{}, a.err
	}
	a.purged = append(a.purged, ownerID)
	return domain.OwnerPurgeResult{Mailboxes: 2, AppliedAtMs: nowMs}, nil
}

// grantOnlyApplier cannot purge, like a store with no purge implementation.
type grantOnlyApplier struct{}

func (grantOnlyApplier) ApplyGrantCommand(context.Context, domain.GrantCommand) (domain.GrantCommandResult, error) {
	return domain.GrantCommandResult{}, nil
}

// controlWithCommands serves one pending command and records the receipt posted for it.
func controlWithCommands(t *testing.T, command internalapi.PendingCommand) (*httptest.Server, func() internalapi.CommandReceiptRequest) {
	t.Helper()
	var mu sync.Mutex
	var receipt internalapi.CommandReceiptRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == internalapi.RouteBasePath:
			_ = json.NewEncoder(w).Encode(internalapi.PendingCommandsResponse{Commands: []internalapi.PendingCommand{command}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/receipt"):
			mu.Lock()
			_ = json.NewDecoder(r.Body).Decode(&receipt)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, func() internalapi.CommandReceiptRequest {
		mu.Lock()
		defer mu.Unlock()
		return receipt
	}
}

func purgeCommand(target, payloadUser string) internalapi.PendingCommand {
	payload, _ := json.Marshal(internalapi.PurgeOwnerPayload{UserID: payloadUser, RequestedAtMs: 1})
	return internalapi.PendingCommand{ID: "owner-purge:" + target, Kind: internalapi.CommandKindPurgeOwner, Payload: payload, TargetUserID: target}
}

func runCommandClient(t *testing.T, server *httptest.Server, applier any) {
	t.Helper()
	auth, err := internalapi.NewAuthenticator([]byte("internal-credential-key-at-least-32b"), "gateway", nil)
	if err != nil {
		t.Fatalf("authenticator: %v", err)
	}
	commandApplier, ok := applier.(interface {
		ApplyGrantCommand(context.Context, domain.GrantCommand) (domain.GrantCommandResult, error)
	})
	if !ok {
		t.Fatal("applier does not apply commands")
	}
	client, err := NewControlCommandClient(CommandClientConfig{BaseURL: server.URL}, auth, commandApplier, nil,
		func() time.Time { return time.UnixMilli(1_793_000_000_000) })
	if err != nil {
		t.Fatalf("new command client: %v", err)
	}
	if _, err := client.RunOnce(context.Background()); err != nil {
		t.Fatalf("run once: %v", err)
	}
}

// TestAPurgeCommandRemovesTheDeletedOwnersContent is the data-plane half of §10.3: an account deleted at
// Control must stop receiving and lose its content on the gateway. Before, the only command kind was a
// grant, so a deletion changed nothing here.
func TestAPurgeCommandRemovesTheDeletedOwnersContent(t *testing.T) {
	if internalapi.CommandKindPurgeOwner != domain.CommandKindPurgeOwner {
		t.Fatalf("the wire kind %q and the gateway's kind %q disagree", internalapi.CommandKindPurgeOwner, domain.CommandKindPurgeOwner)
	}
	server, receipt := controlWithCommands(t, purgeCommand("user-7", "user-7"))
	applier := &purgingApplier{}
	runCommandClient(t, server, applier)
	if len(applier.purged) != 1 || applier.purged[0] != "user-7" {
		t.Fatalf("purged %v, want exactly the command's owner", applier.purged)
	}
	if got := receipt(); got.Status != internalapi.CommandStatusApplied {
		t.Fatalf("receipt = %+v, want applied", got)
	}
}

// TestAPurgeCommandNamingTwoOwnersIsRefused: a payload naming a different owner than the command's target
// could only come from a bug or tampering, and purging either one would be the wrong account's content.
func TestAPurgeCommandNamingTwoOwnersIsRefused(t *testing.T) {
	server, receipt := controlWithCommands(t, purgeCommand("user-7", "user-8"))
	applier := &purgingApplier{}
	runCommandClient(t, server, applier)
	if len(applier.purged) != 0 {
		t.Fatalf("purged %v for an inconsistent command", applier.purged)
	}
	if got := receipt(); got.Status != internalapi.CommandStatusFailed || got.Error == "" {
		t.Fatalf("receipt = %+v, want failed with a reason", got)
	}
}

// TestAStoreThatCannotPurgeReportsTheCommandFailed: a store with no purge must say so in the receipt, so
// the control plane and the operator see a failed deletion rather than one that silently did nothing.
func TestAStoreThatCannotPurgeReportsTheCommandFailed(t *testing.T) {
	server, receipt := controlWithCommands(t, purgeCommand("user-7", "user-7"))
	runCommandClient(t, server, grantOnlyApplier{})
	if got := receipt(); got.Status != internalapi.CommandStatusFailed {
		t.Fatalf("receipt = %+v, want failed", got)
	}
}

// TestAPurgeThatFailsStaysPendingForTheNextPoll: a `failed` receipt is final on the control plane, so
// reporting a dropped connection or a deadlock that way left the deleted account's mailboxes receiving for
// good. A store error sends no receipt; the command is offered again and the idempotent purge reapplied.
func TestAPurgeThatFailsStaysPendingForTheNextPoll(t *testing.T) {
	server, receipt := controlWithCommands(t, purgeCommand("user-7", "user-7"))
	applier := &purgingApplier{err: errors.New("connection reset by peer")}
	runCommandClient(t, server, applier)
	if got := receipt(); got.Status != "" {
		t.Fatalf("a failed purge posted receipt %+v, want none so the command stays pending", got)
	}
	applier.err = nil
	runCommandClient(t, server, applier)
	if len(applier.purged) != 1 {
		t.Fatalf("the re-offered purge applied %d times, want once", len(applier.purged))
	}
	if got := receipt(); got.Status != internalapi.CommandStatusApplied {
		t.Fatalf("receipt after the retry = %+v, want applied", got)
	}
}

// revokingApplier records grant revocations.
type revokingApplier struct {
	grantOnlyApplier
	revoked []string
	err     error
}

func (a *revokingApplier) RevokeGrantCommand(_ context.Context, ownerID, grantID string, _ int64) error {
	if a.err != nil {
		return a.err
	}
	a.revoked = append(a.revoked, ownerID+"/"+grantID)
	return nil
}

// 2026-12-01 R38: a revocation at Control reaches the gateway, where grants are spent. A store failure leaves the
// command pending, since a failed receipt is final and the grant would stay spendable.
func TestARevokeGrantCommandStopsTheGrantAtTheGateway(t *testing.T) {
	if internalapi.CommandKindRevokeGrant != domain.CommandKindRevokeGrant {
		t.Fatalf("the wire kind %q and the gateway's kind %q disagree", internalapi.CommandKindRevokeGrant, domain.CommandKindRevokeGrant)
	}
	payload, _ := json.Marshal(internalapi.RevokeGrantPayload{GrantID: "g-1", UserID: "user-7", RevokedAtMs: 5})
	command := internalapi.PendingCommand{ID: "grant-revoke:g-1", Kind: internalapi.CommandKindRevokeGrant, Payload: payload, TargetUserID: "user-7"}

	server, receipt := controlWithCommands(t, command)
	applier := &revokingApplier{}
	runCommandClient(t, server, applier)
	if len(applier.revoked) != 1 || applier.revoked[0] != "user-7/g-1" {
		t.Fatalf("revoked %v, want the command's grant", applier.revoked)
	}
	if got := receipt(); got.Status != internalapi.CommandStatusApplied {
		t.Fatalf("receipt = %+v, want applied", got)
	}

	server, receipt = controlWithCommands(t, command)
	runCommandClient(t, server, &revokingApplier{err: errors.New("database unavailable")})
	if got := receipt(); got.Status != "" {
		t.Fatalf("receipt after a store failure = %+v, want none (left pending)", got)
	}
}
