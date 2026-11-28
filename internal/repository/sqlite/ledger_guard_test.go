//go:build sqlite_fts5

package sqlite_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
	"nexusmail/internal/repository/sqlite"
)

// The conservative-recovery guard for the free-quota and grant ledger (§17.4).
//
// The hazard being tested is specific: the ledger tables are backed up so spending is not forgotten, but a restore
// returns counters from before the incident, so the units spent in between come back. An operator declares that with
// the guard, and these tests check that the refusal is real, transactional, and that clearing it is the only thing
// that resumes granting.

func guardStore(t *testing.T) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "guard.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// ensureTenant creates the owner's tenant row, which the mailbox insert references.
func ensureTenant(t *testing.T, store *sqlite.Store, owner string, nowMs int64) {
	t.Helper()
	if err := store.EnsureTenant(context.Background(), owner, "official", nowMs); err != nil {
		t.Fatalf("ensure tenant %s: %v", owner, err)
	}
}

// freeDailyRequest builds a create that consumes one free-daily unit for an owner.
func freeDailyRequest(owner, day string, nowMs int64, key string) domain.CreateMailboxRequest {
	return domain.CreateMailboxRequest{
		Mailbox: domain.TenantMailbox{
			OwnerID: owner, DomainID: 1, Address: "box-" + key + "@example.invalid",
			Status: "receiving", MaxMessages: 3, CreatedAtMs: nowMs,
			AcceptUntilMs: nowMs + 600000, ReadUntilMs: nowMs + 1200000,
			PolicyVersion: "free_daily_v1", EntitlementSource: string(domain.EntitlementFreeDaily),
			Revision: 1,
		},
		Source: domain.EntitlementFreeDaily, Day: day, FreeLimit: 1,
		IdempotencyKey: key, NowMs: nowMs,
	}
}

// TestAGrantIsRefusedWhileTheLedgerIsConservative: an advanced, unacknowledged guard refuses the grant, and the refusal
// is distinguishable from an exhausted quota so an operator is not told a user spent their allowance.
func TestAGrantIsRefusedWhileTheLedgerIsConservative(t *testing.T) {
	store := guardStore(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC).UnixMilli()

	// A fresh deployment is not conservative.
	if epoch, refused, err := store.LedgerEpoch(ctx); err != nil || refused || epoch != 1 {
		t.Fatalf("a fresh deployment is conservative: epoch=%d refused=%t err=%v", epoch, refused, err)
	}

	ensureTenant(t, store, "owner-a", now)
	ensureTenant(t, store, "owner-a", now)
	ensureTenant(t, store, "owner-a", now)
	ensureTenant(t, store, "owner-a", now)
	ensureTenant(t, store, "owner-a", now)
	// An operator advances the guard after restoring a lagging backup.
	epoch, err := store.AdvanceLedgerEpoch(ctx, now)
	if err != nil {
		t.Fatalf("advance: %v", err)
	}
	if epoch != 2 {
		t.Fatalf("epoch = %d, want 2", epoch)
	}
	if _, refused, err := store.LedgerEpoch(ctx); err != nil || !refused {
		t.Fatalf("the guard was advanced but refuses nothing: refused=%t err=%v", refused, err)
	}

	// A free-daily grant is refused, with the conservative reason rather than an exhausted one.
	_, err = store.CreateMailboxWithEntitlement(ctx, freeDailyRequest("owner-a", "2026-10-12", now, "guard-1"))
	if err == nil {
		t.Fatal("a grant succeeded while the ledger was conservative")
	}
	if !errors.Is(err, ports.ErrUnavailable) {
		t.Errorf("err = %v, want an unavailable classification", err)
	}
	if errors.Is(err, ports.ErrExhausted) {
		t.Error("the refusal is reported as an exhausted quota, which would tell a user they spent an allowance they did not")
	}
}

// TestAcknowledgementResumesGranting: acknowledging the current epoch clears the refusal, and it is the only thing that
// does — the mode is operator-driven and does not decay on a clock.
func TestAcknowledgementResumesGranting(t *testing.T) {
	store := guardStore(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC).UnixMilli()

	ensureTenant(t, store, "owner-b", now)
	if _, err := store.AdvanceLedgerEpoch(ctx, now); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if err := store.AcknowledgeLedgerEpoch(ctx, 2); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	if _, refused, err := store.LedgerEpoch(ctx); err != nil || refused {
		t.Fatalf("after acknowledging, still refused: refused=%t err=%v", refused, err)
	}

	// Granting works again.
	if _, err := store.CreateMailboxWithEntitlement(ctx, freeDailyRequest("owner-b", "2026-10-12", now, "resume-1")); err != nil {
		t.Fatalf("a grant after acknowledgement failed: %v", err)
	}
}

// TestAcknowledgingAStaleEpochIsRefused: naming an epoch that is not the current one must not clear the guard, because
// that would let an acknowledgement from before a later advance turn the protection off.
func TestAcknowledgingAStaleEpochIsRefused(t *testing.T) {
	store := guardStore(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC).UnixMilli()

	if _, err := store.AdvanceLedgerEpoch(ctx, now); err != nil {
		t.Fatalf("advance to 2: %v", err)
	}
	if _, err := store.AdvanceLedgerEpoch(ctx, now); err != nil {
		t.Fatalf("advance to 3: %v", err)
	}

	// Acknowledging the now-stale epoch 2 must not clear the guard.
	if err := store.AcknowledgeLedgerEpoch(ctx, 2); err == nil {
		t.Fatal("a stale acknowledgement was accepted")
	}
	if _, refused, err := store.LedgerEpoch(ctx); err != nil || !refused {
		t.Fatalf("a stale acknowledgement cleared the guard: refused=%t err=%v", refused, err)
	}

	// Acknowledging the current epoch 3 does clear it.
	if err := store.AcknowledgeLedgerEpoch(ctx, 3); err != nil {
		t.Fatalf("acknowledging the current epoch: %v", err)
	}
	if _, refused, _ := store.LedgerEpoch(ctx); refused {
		t.Fatal("acknowledging the current epoch did not clear the guard")
	}
}

// TestTheGuardDoesNotRefundASpentUnit: the whole point is that a restore may have lost spending, so the one thing the
// guard must never do is undo the spending it still has. The acknowledgement path touches no counter.
func TestTheGuardDoesNotRefundASpentUnit(t *testing.T) {
	store := guardStore(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC).UnixMilli()

	ensureTenant(t, store, "owner-c", now)
	// Spend the unit.
	if _, err := store.CreateMailboxWithEntitlement(ctx, freeDailyRequest("owner-c", "2026-10-12", now, "spend-1")); err != nil {
		t.Fatalf("first grant: %v", err)
	}
	before, err := store.QuotaLedger(ctx, "owner-c", "2026-10-12")
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}

	// Advance and acknowledge, then check the accounting is untouched.
	if _, err := store.AdvanceLedgerEpoch(ctx, now); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if err := store.AcknowledgeLedgerEpoch(ctx, 2); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	after, err := store.QuotaLedger(ctx, "owner-c", "2026-10-12")
	if err != nil {
		t.Fatalf("ledger after: %v", err)
	}
	if len(before) != len(after) {
		t.Fatalf("the ledger row count changed from %d to %d across the guard operation", len(before), len(after))
	}
	for i := range before {
		if before[i].Used != after[i].Used {
			t.Errorf("source %s: used changed from %d to %d", before[i].Source, before[i].Used, after[i].Used)
		}
	}

	// And the unit is still spent: the same owner cannot create again.
	if _, err := store.CreateMailboxWithEntitlement(ctx, freeDailyRequest("owner-c", "2026-10-12", now, "spend-2")); err == nil {
		t.Error("a second grant succeeded for an owner whose single daily unit was already spent")
	}
}

// TestTheRefusalIsTransactional: a refused grant leaves nothing behind — no mailbox, no idempotency record, so a retry
// after the operator acknowledges behaves like a first attempt rather than replaying a half-written create.
func TestTheRefusalIsTransactional(t *testing.T) {
	store := guardStore(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC).UnixMilli()

	ensureTenant(t, store, "owner-d", now)
	if _, err := store.AdvanceLedgerEpoch(ctx, now); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if _, err := store.CreateMailboxWithEntitlement(ctx, freeDailyRequest("owner-d", "2026-10-12", now, "tx-1")); err == nil {
		t.Fatal("a grant succeeded while conservative")
	}

	// Nothing was written: the owner has no mailbox and no ledger row.
	mailboxes, err := store.ListTenantMailboxes(ctx, "owner-d")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(mailboxes) != 0 {
		t.Errorf("%d mailboxes exist after a refused grant", len(mailboxes))
	}
	ledger, err := store.QuotaLedger(ctx, "owner-d", "2026-10-12")
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	for _, row := range ledger {
		if row.Used != 0 {
			t.Errorf("a refused grant recorded %d used units for %s", row.Used, row.Source)
		}
	}

	// After acknowledging, the same idempotency key creates normally — proving the key was not consumed by the
	// refused attempt.
	if err := store.AcknowledgeLedgerEpoch(ctx, 2); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	result, err := store.CreateMailboxWithEntitlement(ctx, freeDailyRequest("owner-d", "2026-10-12", now, "tx-1"))
	if err != nil {
		t.Fatalf("grant after acknowledgement: %v", err)
	}
	if !result.Created {
		t.Error("the retry reported Created=false, so the refused attempt consumed the idempotency key")
	}
}

// TestAMigratedMailboxIsNotGatedByTheGuard: the guard protects counters, and a migrated mailbox consumes none, so
// refusing it would remove a user's existing mailbox to protect something it never touched.
func TestAMigratedMailboxIsNotGatedByTheGuard(t *testing.T) {
	store := guardStore(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC).UnixMilli()

	if _, err := store.AdvanceLedgerEpoch(ctx, now); err != nil {
		t.Fatalf("advance: %v", err)
	}
	ensureTenant(t, store, "owner-e", now)

	req := freeDailyRequest("owner-e", "2026-10-12", now, "migrated-1")
	req.Source = domain.EntitlementMigrated
	req.Mailbox.EntitlementSource = string(domain.EntitlementMigrated)
	if _, err := store.CreateMailboxWithEntitlement(ctx, req); err != nil {
		t.Fatalf("a migrated mailbox was refused by the guard: %v", err)
	}
}
