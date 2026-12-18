//go:build sqlite_fts5

package sqlite

import (
	"context"
	"testing"
	"time"

	"nexusmail/internal/domain"
)

// 2026-12-18 R17: a sweep with no mailbox to delete still prunes what is past
// its retention. It used to return early, so after the last mailbox was purged
// its tombstone stayed until another mailbox expired.
func TestAnEmptySweepStillPrunesExpiredTombstones(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
	const owner, address = "prune-owner", "prune@temp.example"
	if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTenantMailbox(ctx, domain.TenantMailbox{
		OwnerID: owner, DomainID: 1, Address: address, Status: "receiving", MaxMessages: 3,
		CreatedAtMs: now - 3*60*60*1000, AcceptUntilMs: now - 2*60*60*1000, ReadUntilMs: now - 60*60*1000,
		OfflineReadLeaseUntilMs: now - 60*60*1000, PolicyVersion: "free_daily_v1",
		EntitlementSource: "free_daily", Revision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if ids, err := store.PurgeExpiredMailboxes(ctx, now, 30*60*1000, 100); err != nil || len(ids) != 1 {
		t.Fatalf("purge = %v, %v", ids, err)
	}
	if retired, err := store.AddressRetired(ctx, AddressDigest(address)); err != nil || !retired {
		t.Fatalf("the purged address is not retired: %v %v", retired, err)
	}

	later := now + TombstoneRetentionMs + 1
	if ids, err := store.PurgeExpiredMailboxes(ctx, later, 30*60*1000, 100); err != nil || len(ids) != 0 {
		t.Fatalf("empty sweep = %v, %v", ids, err)
	}
	if retired, err := store.AddressRetired(ctx, AddressDigest(address)); err != nil || retired {
		t.Fatalf("a tombstone past its retention survived an empty sweep: %v %v", retired, err)
	}
}
