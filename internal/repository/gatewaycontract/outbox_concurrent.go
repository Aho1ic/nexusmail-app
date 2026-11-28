package gatewaycontract

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// RunOutboxConcurrentClaim proves several dispatchers racing the same queue never deliver the
// same event twice (Q7a / §13.5 "worker 使用有限 lease").
//
// The suite's single-worker cases cannot catch this. A claim is a read followed by a lease
// update, and the whole point of the lease is that two workers racing must not both take the
// row: on PostgreSQL that is `FOR UPDATE SKIP LOCKED`, on SQLite it is the write mutex, and a
// change to either could hand the same event to two workers without any single-worker test
// noticing. The failure would be a duplicate client notification rather than data loss, so it
// would be found late — hence a test that would fail on the race rather than on the outcome.
//
// The assertion is on the multiset of (event id) across all workers: every event exactly once,
// no event twice, and none missing. Counting total claims alone would pass for a run where one
// event was claimed twice and another never.
func RunOutboxConcurrentClaim(t *testing.T, store ports.GatewayTenantStore, dispatcher ports.OutboxDispatcher) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// Seed events for several owners, so the claim has to cross owners to see them all — which
	// is the path that only works when the dispatcher's policies admit foreign rows.
	const owners, perOwner = 4, 6
	var seeded []int64
	for o := range owners {
		owner := fmt.Sprintf("outbox-conc-%d-%d", o, time.Now().UnixNano())
		if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
			t.Fatalf("ensure tenant: %v", err)
		}
		created, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:   mailboxFor(owner, fmt.Sprintf("conc-%d-%d@temp.example", o, time.Now().UnixNano()), now),
			Source:    domain.EntitlementFreeDaily,
			Day:       tempmailDay(now),
			FreeLimit: 50,
			NowMs:     now,
		})
		if err != nil {
			t.Fatalf("create mailbox: %v", err)
		}
		for i := range perOwner {
			result, err := store.CommitInboundDelivery(ctx, domain.InboundDelivery{
				OwnerID: owner, MailboxID: created.Mailbox.ID,
				DeliveryID: fmt.Sprintf("conc-%d-%d-%d", o, i, time.Now().UnixNano()),
				BodyDigest: "b", RecipientDig: "r",
				MaxMessages: perOwner, ClosedReadOnlyMs: 600_000,
				ReceivedAtMs: now, FromAddr: "s@example.invalid", Subject: "x",
			})
			if err != nil {
				t.Fatalf("commit: %v", err)
			}
			if result.OutboxEventID != 0 {
				seeded = append(seeded, result.OutboxEventID)
			}
		}
	}
	if len(seeded) == 0 {
		t.Fatal("no events were seeded, so the race cannot be observed")
	}

	// Workers claim concurrently, each recording exactly what it took.
	//
	// The lease is long enough to outlast the whole phase, and that is the point rather than an
	// arbitrary number: the property under test is "two workers racing the same row do not both take
	// it", which only holds while the row is leased. A short lease (this used 3ms) makes the row
	// claimable again between a worker's own rounds, so a duplicate is the *correct* outcome and the
	// test reports the lease working as designed as a race — which is what it did. Contention is not
	// reduced by a long lease: the race is simultaneous, and the assertion is on the multiset of
	// claims, so an expired lease is the only way an event can be counted twice.
	const workers = 8
	const leaseMs = 60_000
	var mu sync.Mutex
	claimed := make(map[int64]int)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 4 {
				events, err := dispatcher.ClaimOutboxEvents(ctx, time.Now().UnixMilli(), leaseMs, 50, 10)
				if err != nil {
					return
				}
				if len(events) == 0 {
					return
				}
				mu.Lock()
				for _, event := range events {
					claimed[event.ID]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	// Each seeded event must have been claimed exactly once by exactly one worker.
	for _, id := range seeded {
		switch claimed[id] {
		case 1:
		case 0:
			t.Errorf("event %d was never claimed by any of %d concurrent workers", id, workers)
		default:
			t.Errorf("event %d was claimed %d times across %d concurrent workers; the lease did not serialise the race",
				id, claimed[id], workers)
		}
	}
	if t.Failed() {
		return
	}

	// And a further claim must not hand out any of them again: they are leased, not delivered.
	// (Claiming deliberately does not mark an event delivered — the worker does that after it
	// publishes — so asserting an empty queue here would be asserting the wrong thing.)
	again, err := dispatcher.ClaimOutboxEvents(ctx, time.Now().UnixMilli(), 60_000, 100, 10)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	twice := make(map[int64]bool, len(seeded))
	for _, id := range seeded {
		twice[id] = true
	}
	for _, event := range again {
		if twice[event.ID] {
			t.Errorf("event %d was claimable again while still leased", event.ID)
		}
	}
}
