package gatewaycontract

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// RunCommandApply pins the control-plane command protocol (§11.7, §13.5) against any backend.
//
// The cases here exist because §13.5 is explicit that this is *not* a distributed transaction: the command
// id is the idempotency key and the status moves pending -> applied only on a receipt, so "apply exactly
// once" has to be a property of the store rather than of the worker's bookkeeping. A worker can crash
// between applying a command and acknowledging it, and the control plane's queue is at-least-once, so a
// redelivery is the normal case rather than an error case.
//
// The suite runs against both backends via the same entry point, because they must agree: the official
// deployment runs PostgreSQL and a self-hosted node runs SQLite, and a grant that behaves one way on each is
// an entitlement that depends on where it was deployed.
func RunCommandApply(t *testing.T, store commandApplier) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// A unique owner per run, so the suite is safe against a persistent database.
	owner := fmt.Sprintf("cmd-owner-%d", now)

	t.Run("applies a grant to the balance", func(t *testing.T) {
		command := domain.GrantCommand{
			CommandID: fmt.Sprintf("cmd-apply-%d", now), GrantID: "grant-1", OwnerID: owner,
			Units: 3, PolicyVersion: "free_daily_v1", StartsAtMs: now, ExpiresAtMs: now + 86_400_000,
			Reason: "test goodwill",
		}
		result, err := store.ApplyGrantCommand(ctx, command)
		if err != nil {
			t.Fatalf("apply: %v", err)
		}
		if !result.Applied {
			t.Error("the first application reported itself as a replay")
		}
		if result.Remaining != 3 {
			t.Errorf("remaining = %d, want 3", result.Remaining)
		}
		if result.AppliedAtMs == 0 {
			t.Error("an applied command has no application time")
		}
	})

	t.Run("a redelivered command is answered rather than applied twice", func(t *testing.T) {
		// This is the case §13.5's idempotency requirement exists for, and the one a worker crash
		// between applying and acknowledging produces on every restart.
		command := domain.GrantCommand{
			CommandID: fmt.Sprintf("cmd-replay-%d", now), GrantID: "grant-replay", OwnerID: owner,
			Units: 2, PolicyVersion: "free_daily_v1", StartsAtMs: now, ExpiresAtMs: now + 86_400_000,
			Reason: "test redelivery",
		}
		first, err := store.ApplyGrantCommand(ctx, command)
		if err != nil {
			t.Fatalf("first apply: %v", err)
		}
		second, err := store.ApplyGrantCommand(ctx, command)
		if err != nil {
			// A redelivery must not be an error: the command is satisfied, and reporting a failure would
			// make the control plane retry a delivery that worked.
			t.Fatalf("redelivery returned an error: %v", err)
		}
		if second.Applied {
			t.Error("the redelivery applied the grant a second time")
		}
		if second.Remaining != first.Remaining {
			t.Errorf("remaining changed on a redelivery: %d -> %d", first.Remaining, second.Remaining)
		}
		if second.AppliedAtMs != first.AppliedAtMs {
			t.Errorf("applied_at changed on a redelivery: %d -> %d", first.AppliedAtMs, second.AppliedAtMs)
		}
	})

	t.Run("two grants accumulate rather than replace", func(t *testing.T) {
		// `gw_grant_balance` is a pool, so a second gift must add to the first one's unspent remainder.
		// An upsert that assigned instead of incrementing would silently erase credit an administrator had
		// already given, and the account would find a gift missing with no record of where it went.
		freshOwner := fmt.Sprintf("cmd-owner-accum-%d", now)
		base := domain.GrantCommand{
			CommandID: fmt.Sprintf("cmd-a-%d", now), GrantID: "grant-a", OwnerID: freshOwner,
			Units: 5, PolicyVersion: "free_daily_v1", Reason: "first",
		}
		first, err := store.ApplyGrantCommand(ctx, base)
		if err != nil {
			t.Fatalf("first grant: %v", err)
		}
		second := base
		second.CommandID = fmt.Sprintf("cmd-b-%d", now)
		second.GrantID = "grant-b"
		second.Units = 4
		second.Reason = "second"
		applied, err := store.ApplyGrantCommand(ctx, second)
		if err != nil {
			t.Fatalf("second grant: %v", err)
		}
		if applied.Remaining != first.Remaining+4 {
			t.Errorf("remaining after the second grant = %d, want %d",
				applied.Remaining, first.Remaining+4)
		}
	})

	t.Run("concurrent redelivery applies exactly once", func(t *testing.T) {
		// The guard has to hold under contention, not only in sequence: two workers may both claim the same
		// command from the queue, and a check-then-act implementation would let both pass the check.
		freshOwner := fmt.Sprintf("cmd-owner-race-%d", now)
		command := domain.GrantCommand{
			CommandID: fmt.Sprintf("cmd-race-%d", now), GrantID: "grant-race", OwnerID: freshOwner,
			Units: 7, PolicyVersion: "free_daily_v1", Reason: "race",
		}
		const workers = 8
		results := make([]domain.GrantCommandResult, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range workers {
			wg.Add(1)
			go func(index int) {
				defer wg.Done()
				<-start
				results[index], errs[index] = store.ApplyGrantCommand(ctx, command)
			}(i)
		}
		close(start)
		wg.Wait()

		applied := 0
		for i, err := range errs {
			if err != nil {
				t.Fatalf("worker %d failed: %v", i, err)
			}
			if results[i].Applied {
				applied++
			}
		}
		if applied != 1 {
			t.Errorf("%d workers applied the command, want exactly 1", applied)
		}
		// The balance proves it: one application of 7 units, not 7 x 8.
		for i, result := range results {
			if result.Remaining != 7 {
				t.Fatalf("worker %d observed remaining = %d, want 7 (the balance was applied more than once)",
					i, result.Remaining)
			}
		}
	})

	t.Run("a malformed command is refused without a receipt", func(t *testing.T) {
		// A command that cannot be applied must not leave a receipt claiming it was: the receipt is the
		// control plane's evidence that the effect happened, and writing one for a rejected command would
		// make a grant permanently invisible while showing as applied.
		freshOwner := fmt.Sprintf("cmd-owner-bad-%d", now)
		for name, command := range map[string]domain.GrantCommand{
			"no command id":  {OwnerID: freshOwner, Units: 1},
			"no owner":       {CommandID: fmt.Sprintf("cmd-nobody-%d", now), Units: 1},
			"zero units":     {CommandID: fmt.Sprintf("cmd-zero-%d", now), OwnerID: freshOwner, Units: 0},
			"negative units": {CommandID: fmt.Sprintf("cmd-neg-%d", now), OwnerID: freshOwner, Units: -1},
		} {
			result, err := store.ApplyGrantCommand(ctx, command)
			if err == nil {
				t.Errorf("%s was accepted (result %+v)", name, result)
			}
		}
	})
}

// commandApplier is the narrow view the suite needs, so it cannot accidentally depend on the tenant store.
type commandApplier interface {
	ApplyGrantCommand(ctx context.Context, command domain.GrantCommand) (domain.GrantCommandResult, error)
}

// grantStore is what RunGrantWindows needs: grants delivered and revoked by command, and spent by creation.
type grantStore interface {
	commandApplier
	ports.GrantRevoker
	ports.GatewayTenantStore
}

// RunGrantWindows pins that a grant pays only while it is usable (2026-12-01 R38). The gateway used to pool every
// grant into one balance that knew only a count, so a grant that expired or that Control revoked kept paying.
func RunGrantWindows(t *testing.T, store grantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	day := time.UnixMilli(now).UTC().Format("2006-01-02")
	seq := 0
	spend := func(t *testing.T, owner string) error {
		t.Helper()
		seq++
		_, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox: mailboxFor(owner, fmt.Sprintf("gw%d-%d@temp.example", seq, time.Now().UnixNano()), now),
			Source:  domain.EntitlementManualGrant, Day: day, NowMs: now,
		})
		return err
	}
	deliver := func(t *testing.T, owner, grantID string, units int, startsAt, expiresAt int64) domain.GrantCommandResult {
		t.Helper()
		result, err := store.ApplyGrantCommand(ctx, domain.GrantCommand{
			CommandID: fmt.Sprintf("cmd-%s-%s", owner, grantID), GrantID: grantID, OwnerID: owner, Units: units,
			PolicyVersion: "free_daily_v1", StartsAtMs: startsAt, ExpiresAtMs: expiresAt, Reason: "test",
		})
		if err != nil {
			t.Fatalf("deliver %s: %v", grantID, err)
		}
		return result
	}

	t.Run("an expired grant does not pay", func(t *testing.T) {
		owner := fmt.Sprintf("gw-expired-%d", now)
		if result := deliver(t, owner, "g-old", 2, now-2_000, now-1); result.Remaining != 0 {
			t.Errorf("an expired grant is reported as %d spendable units", result.Remaining)
		}
		if err := spend(t, owner); !errors.Is(err, ports.ErrExhausted) {
			t.Fatalf("spending an expired grant: err = %v, want ErrExhausted", err)
		}
	})

	t.Run("a revoked grant stops paying and keeps what it paid for", func(t *testing.T) {
		owner := fmt.Sprintf("gw-revoked-%d", now)
		deliver(t, owner, "g-1", 2, now-1, now+86_400_000)
		if err := spend(t, owner); err != nil {
			t.Fatalf("first spend: %v", err)
		}
		if err := store.RevokeGrantCommand(ctx, owner, "g-1", now); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		if err := store.RevokeGrantCommand(ctx, owner, "g-1", now+5); err != nil {
			t.Fatalf("a repeated revocation: %v", err)
		}
		if err := spend(t, owner); !errors.Is(err, ports.ErrExhausted) {
			t.Fatalf("spending a revoked grant: err = %v, want ErrExhausted", err)
		}
	})

	t.Run("a revocation that arrives first keeps the grant revoked", func(t *testing.T) {
		owner := fmt.Sprintf("gw-early-%d", now)
		if err := store.RevokeGrantCommand(ctx, owner, "g-late", now); err != nil {
			t.Fatalf("revoke before delivery: %v", err)
		}
		if result := deliver(t, owner, "g-late", 3, now-1, now+86_400_000); result.Remaining != 0 {
			t.Errorf("the revoked grant's delivery made %d units spendable", result.Remaining)
		}
		if err := spend(t, owner); !errors.Is(err, ports.ErrExhausted) {
			t.Fatalf("spending a grant revoked before delivery: err = %v, want ErrExhausted", err)
		}
	})

	t.Run("the grant expiring first pays first", func(t *testing.T) {
		owner := fmt.Sprintf("gw-order-%d", now)
		deliver(t, owner, "g-long", 1, now-1, now+30*86_400_000)
		deliver(t, owner, "g-short", 1, now-1, now+86_400_000)
		if err := spend(t, owner); err != nil {
			t.Fatalf("spend: %v", err)
		}
		// Revoking the long grant leaves nothing if the short one paid first, as it should have.
		if err := store.RevokeGrantCommand(ctx, owner, "g-long", now); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		if err := spend(t, owner); !errors.Is(err, ports.ErrExhausted) {
			t.Fatalf("after the long grant's revocation: err = %v, want ErrExhausted (the long grant paid first)", err)
		}
	})

	t.Run("the listed grants are the ones a create can spend, in spending order", func(t *testing.T) {
		owner := fmt.Sprintf("gw-list-%d", now)
		list := func() []domain.SpendableGrant {
			t.Helper()
			grants, err := store.SpendableGrants(ctx, owner, now)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			return grants
		}
		if got := list(); len(got) != 0 {
			t.Fatalf("an owner with no grant lists %+v", got)
		}
		deliver(t, owner, "g-open", 5, now-1, 0)
		deliver(t, owner, "g-late", 2, now-1, now+30*86_400_000)
		deliver(t, owner, "g-soon", 1, now-1, now+86_400_000)
		deliver(t, owner, "g-expired", 3, now-2_000, now)
		deliver(t, owner, "g-future", 3, now+86_400_000, now+2*86_400_000)
		deliver(t, owner, "g-revoked", 3, now-1, now+86_400_000)
		if err := store.RevokeGrantCommand(ctx, owner, "g-revoked", now); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		deliver(t, owner+"-other", "g-theirs", 9, now-1, now+86_400_000)

		late := domain.SpendableGrant{GrantID: "g-late", Remaining: 2, ExpiresAtMs: now + 30*86_400_000}
		open := domain.SpendableGrant{GrantID: "g-open", Remaining: 5, ExpiresAtMs: domain.GrantNoExpiryMs}
		want := []domain.SpendableGrant{{GrantID: "g-soon", Remaining: 1, ExpiresAtMs: now + 86_400_000}, late, open}
		if got := list(); !slices.Equal(got, want) {
			t.Fatalf("listed %+v, want %+v", got, want)
		}

		// Spending takes the head of the list: a used-up grant leaves it, and the next one goes down by one.
		for i := range 2 {
			if err := spend(t, owner); err != nil {
				t.Fatalf("spend %d: %v", i, err)
			}
		}
		late.Remaining = 1
		if got := list(); !slices.Equal(got, []domain.SpendableGrant{late, open}) {
			t.Fatalf("after two spends: listed %+v, want %+v", got, []domain.SpendableGrant{late, open})
		}
	})
}
