package gatewaycontract

import (
	"context"
	"fmt"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// RunOutboxDispatch exercises the durable event dispatcher on any backend (§9.4, §13.5).
//
// It is a backend-agnostic suite for the same reason the tenant suite is: the claim, the
// lease and the mark are where SQLite and PostgreSQL are free to diverge — one serialises
// writers through a mutex, the other relies on SKIP LOCKED — and a divergence there means
// an event that is either delivered twice or never, depending on which deployment is
// running.
//
// The dispatcher is a parameter separate from the tenant store because that is the real
// boundary: claiming deliberately crosses owners, and the suite must be able to assert that
// the crossing is deliberate rather than accidental. `dispatchedAt` reads the stored
// delivery time, which the port does not expose — nothing in production reads it back, and a
// getter there would exist only for this test.
func RunOutboxDispatch(
	t *testing.T,
	store ports.GatewayTenantStore,
	dispatcher ports.OutboxDispatcher,
	dispatchedAt func(t *testing.T, id int64) (int64, bool),
) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// claim leases up to limit due events. The bound keeps a shared database holding other
	// suites' leftovers from making a pass loop forever; the attempt ceiling passed here is
	// the suite's default so the ceiling subtest can override it.
	claim := func(t *testing.T, limit, maxAttempts int) []domain.OutboxDispatch {
		t.Helper()
		events, err := dispatcher.ClaimOutboxEvents(ctx, time.Now().UnixMilli(), 60_000, limit, maxAttempts)
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		return events
	}

	// seedOwner returns an owner with one receiving mailbox and one accepted message, which
	// is what appends the outbox row under test.
	seedOwner := func(t *testing.T, label string) (string, int64, domain.InboundResult) {
		t.Helper()
		unique := time.Now().UnixNano()
		owner := fmt.Sprintf("outbox-%s-%d", label, unique)
		if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
			t.Fatalf("ensure tenant: %v", err)
		}
		created, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:   mailboxFor(owner, fmt.Sprintf("outbox-%s-%d@temp.example", label, unique), now),
			Source:    domain.EntitlementFreeDaily,
			Day:       tempmailDay(now),
			FreeLimit: 5,
			NowMs:     now,
		})
		if err != nil {
			t.Fatalf("create mailbox: %v", err)
		}
		result, err := store.CommitInboundDelivery(ctx, domain.InboundDelivery{
			OwnerID: owner, MailboxID: created.Mailbox.ID, DeliveryID: "delivery-" + label,
			BodyDigest: "body-" + label, RecipientDig: "rcpt-" + label,
			MaxMessages: 3, ClosedReadOnlyMs: 10 * 60 * 1000,
			ReceivedAtMs: now, FromAddr: "sender@example.invalid", Subject: "outbox",
		})
		if err != nil {
			t.Fatalf("commit: %v", err)
		}
		if !result.Accepted {
			t.Fatal("the seed delivery was not accepted")
		}
		return owner, created.Mailbox.ID, result
	}

	t.Run("an accepted message appends exactly one claimable event naming its mailbox", func(t *testing.T) {
		owner, mailboxID, result := seedOwner(t, "append")
		if result.OutboxEventID == 0 {
			t.Fatal("the commit returned no outbox event id, so a crash before the broadcast would lose the event")
		}

		events := claim(t, 100, 10)
		var found *domain.OutboxDispatch
		for i := range events {
			if events[i].ID == result.OutboxEventID {
				found = &events[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("the event %d written by the commit was not claimable", result.OutboxEventID)
		}
		if found.OwnerID != owner {
			t.Errorf("event owner = %q, want %q", found.OwnerID, owner)
		}
		if found.ResourceID != mailboxID {
			t.Errorf("event resource = %d, want the mailbox %d", found.ResourceID, mailboxID)
		}
		// Asserted against the domain constant rather than a literal: the durable row and
		// the in-process broadcast must agree, and the failure mode of a disagreement is an
		// event the client receives and then filters out.
		if found.Kind != ports.EventNameMailReceived {
			t.Errorf("event kind = %q, want %q", found.Kind, ports.EventNameMailReceived)
		}
		if found.Attempt != 1 {
			t.Errorf("attempt = %d after the first claim, want 1", found.Attempt)
		}
	})

	t.Run("a claimed event is leased and a delivered one is not claimed again", func(t *testing.T) {
		_, _, result := seedOwner(t, "lease")

		if !containsEvent(claim(t, 200, 10), result.OutboxEventID) {
			t.Fatal("the event was not claimed on the first pass")
		}
		// A second claim inside the lease must not hand it out again, or two workers would
		// deliver the same message.
		if containsEvent(claim(t, 200, 10), result.OutboxEventID) {
			t.Fatalf("event %d was claimed twice inside its lease", result.OutboxEventID)
		}

		if err := dispatcher.MarkOutboxDispatched(ctx, result.OutboxEventID, time.Now().UnixMilli()); err != nil {
			t.Fatalf("mark dispatched: %v", err)
		}
		// Delivered events must leave the queue permanently, not merely become due again.
		if containsEvent(claim(t, 200, 10), result.OutboxEventID) {
			t.Fatalf("event %d was claimable after being marked dispatched", result.OutboxEventID)
		}
	})

	t.Run("a duplicate mark does not move the recorded delivery time", func(t *testing.T) {
		_, _, result := seedOwner(t, "duplicate-mark")
		claim(t, 200, 10)

		first := time.Now().UnixMilli()
		if err := dispatcher.MarkOutboxDispatched(ctx, result.OutboxEventID, first); err != nil {
			t.Fatalf("first mark: %v", err)
		}
		// A retried dispatch marks again with a later time. The guard on the update must
		// leave the original, because that is when the client was actually told.
		if err := dispatcher.MarkOutboxDispatched(ctx, result.OutboxEventID, first+60_000); err != nil {
			t.Fatalf("second mark: %v", err)
		}
		got, ok := dispatchedAt(t, result.OutboxEventID)
		if !ok {
			t.Fatalf("event %d has no recorded delivery time", result.OutboxEventID)
		}
		if got != first {
			t.Errorf("dispatched_at = %d, want %d (a duplicate mark rewrote the delivery time)", got, first)
		}
	})

	t.Run("an event past its attempt ceiling stops being claimed but stays recorded", func(t *testing.T) {
		_, _, result := seedOwner(t, "ceiling")

		// One attempt with a ceiling of 1 puts the row at the ceiling immediately.
		if !containsEvent(claim(t, 200, 1), result.OutboxEventID) {
			t.Fatal("the event was not claimable before reaching the ceiling")
		}
		if containsEvent(claim(t, 200, 1), result.OutboxEventID) {
			t.Fatal("an event that reached its attempt ceiling was claimed again")
		}

		// The row survives. Deleting an undelivered fact would make the backlog look
		// healthy exactly when it is not.
		outstanding, err := dispatcher.UndispatchedOutboxCount(ctx)
		if err != nil {
			t.Fatalf("count: %v", err)
		}
		if outstanding < 1 {
			t.Errorf("undelivered count = %d, want the ceiling-limited row to still be counted", outstanding)
		}
	})

	t.Run("delivering an event reduces the undelivered depth by exactly one", func(t *testing.T) {
		_, _, result := seedOwner(t, "depth")
		before, err := dispatcher.UndispatchedOutboxCount(ctx)
		if err != nil {
			t.Fatalf("count before: %v", err)
		}
		if before < 1 {
			t.Fatal("the seed did not produce an undelivered event")
		}
		claim(t, 200, 10)
		if err := dispatcher.MarkOutboxDispatched(ctx, result.OutboxEventID, time.Now().UnixMilli()); err != nil {
			t.Fatalf("mark: %v", err)
		}
		after, err := dispatcher.UndispatchedOutboxCount(ctx)
		if err != nil {
			t.Fatalf("count after: %v", err)
		}
		if after != before-1 {
			t.Errorf("undelivered count went %d -> %d, want a single decrement", before, after)
		}
	})
}

func containsEvent(events []domain.OutboxDispatch, id int64) bool {
	for _, event := range events {
		if event.ID == id {
			return true
		}
	}
	return false
}
