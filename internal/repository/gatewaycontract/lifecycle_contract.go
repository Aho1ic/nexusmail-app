package gatewaycontract

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// RunCapacityReleaseOnRemoval pins that every way a mailbox leaves the store gives its capacity slot back.
//
// The reservation row cascades away with its mailbox, so a delete or a purge that did not release it first
// left the scope's counters charged for a mailbox that no longer existed. With the official default of fifty
// slots per domain, enough of them made the deployment refuse every new mailbox for good. A reservation made
// under a configured shared scope is released too, which the reclaimer used to miss by recomputing the scope.
func RunCapacityReleaseOnRemoval(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	owner := fmt.Sprintf("release-%d", now)
	if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
		t.Fatalf("ensure tenant: %v", err)
	}
	create := func(scope, address string, at int64) domain.TenantMailbox {
		t.Helper()
		m := mailboxFor(owner, address, at)
		result, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox: m, Source: domain.EntitlementFreeDaily, Day: tempmailDay(at), FreeLimit: 100, NowMs: at,
			Capacity: &domain.CapacityCheck{Scope: scope, CountLimit: 1, ByteLimit: 4096, Reserve: 512, NowMs: at},
		})
		if err != nil {
			t.Fatalf("create under %s: %v", scope, err)
		}
		return result.Mailbox
	}
	expectFree := func(scope string) {
		t.Helper()
		counter, err := store.Capacity(ctx, scope)
		if err != nil {
			t.Fatalf("capacity read: %v", err)
		}
		if counter.ActiveCount != 0 || counter.ActiveBytes != 0 {
			t.Fatalf("scope %s counter = %+v after the mailbox left, want it released", scope, counter)
		}
	}

	t.Run("an owner's delete releases the slot", func(t *testing.T) {
		scope := "shared-delete-" + owner
		created := create(scope, fmt.Sprintf("del-%d@temp.example", now), now)
		if err := store.DeleteTenantMailbox(ctx, owner, created.ID); err != nil {
			t.Fatalf("delete: %v", err)
		}
		expectFree(scope)
		// The slot is usable again: with a one-slot scope a second create would fail if it were not.
		create(scope, fmt.Sprintf("del2-%d@temp.example", now), now)
	})

	t.Run("the reclaimer's scope-less release finds a shared scope", func(t *testing.T) {
		scope := "shared-reclaim-" + owner
		created := create(scope, fmt.Sprintf("rec-%d@temp.example", now), now)
		if err := store.ReleaseMailboxReservation(ctx, owner, "", created.ID, now); err != nil {
			t.Fatalf("release with the recorded scope: %v", err)
		}
		expectFree(scope)
	})

	t.Run("a purge releases what the expire stage did not", func(t *testing.T) {
		scope := "shared-purge-" + owner
		past := now - 3*24*60*60*1000
		create(scope, fmt.Sprintf("pur-%d@temp.example", now), past)
		if _, err := store.PurgeExpiredMailboxes(ctx, now, 0, 100); err != nil {
			t.Fatalf("purge: %v", err)
		}
		expectFree(scope)
	})
}

// RunReadLeaseRenewal pins DEC-22's online renewal: the lease is raised to the requested instant, never lowered,
// and never past the read deadline.
func RunReadLeaseRenewal(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	renewer, ok := store.(ports.ReadLeaseRenewer)
	if !ok {
		t.Fatal("the store cannot renew a read lease")
	}
	ctx := context.Background()
	now := time.Now().UnixMilli()
	owner := fmt.Sprintf("lease-%d", now)
	if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
		t.Fatalf("ensure tenant: %v", err)
	}
	result, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
		Mailbox: mailboxFor(owner, fmt.Sprintf("lease-%d@temp.example", now), now),
		Source:  domain.EntitlementFreeDaily, Day: tempmailDay(now), FreeLimit: 100, NowMs: now,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	mailbox := result.Mailbox

	renewed, err := renewer.RenewTenantReadLease(ctx, owner, mailbox.ID, mailbox.OfflineReadLeaseUntilMs+30_000)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if renewed.OfflineReadLeaseUntilMs != min(mailbox.OfflineReadLeaseUntilMs+30_000, mailbox.ReadUntilMs) {
		t.Errorf("renewed lease = %d, want %d", renewed.OfflineReadLeaseUntilMs, mailbox.OfflineReadLeaseUntilMs+30_000)
	}
	lowered, err := renewer.RenewTenantReadLease(ctx, owner, mailbox.ID, mailbox.OfflineReadLeaseUntilMs-1)
	if err != nil {
		t.Fatalf("renew lower: %v", err)
	}
	if lowered.OfflineReadLeaseUntilMs != renewed.OfflineReadLeaseUntilMs {
		t.Errorf("a renewal lowered the lease to %d", lowered.OfflineReadLeaseUntilMs)
	}
	capped, err := renewer.RenewTenantReadLease(ctx, owner, mailbox.ID, mailbox.ReadUntilMs+3_600_000)
	if err != nil {
		t.Fatalf("renew past the deadline: %v", err)
	}
	if capped.OfflineReadLeaseUntilMs != mailbox.ReadUntilMs {
		t.Errorf("lease = %d, want capped at the read deadline %d", capped.OfflineReadLeaseUntilMs, mailbox.ReadUntilMs)
	}
	if _, err := renewer.RenewTenantReadLease(ctx, "another-owner", mailbox.ID, now+1); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("another owner's renewal err = %v, want ErrNotFound", err)
	}
}
