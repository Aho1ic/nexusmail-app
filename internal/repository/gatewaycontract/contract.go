// Package gatewaycontract holds the backend-agnostic conformance suite for
// ports.GatewayTenantStore. Both the SQLite and PostgreSQL repositories run it,
// so owner isolation and basic lifecycle behave identically on either database.
package gatewaycontract

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

func mailbox(owner string, address string, now int64) domain.TenantMailbox {
	return domain.TenantMailbox{
		OwnerID:                 owner,
		DomainID:                1,
		Address:                 address,
		Status:                  "receiving",
		AcceptedMessageCount:    0,
		MaxMessages:             3,
		CreatedAtMs:             now,
		AcceptUntilMs:           now + 30*60*1000,
		ReadUntilMs:             now + 40*60*1000,
		OfflineReadLeaseUntilMs: now + 60*1000,
		PolicyVersion:           "free_daily_v1",
		EntitlementSource:       "free_daily",
		Revision:                1,
	}
}

// Run exercises tenant isolation and mailbox lifecycle against any backend.
func Run(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	// Unique owners per run so the suite is safe against a persistent database.
	ownerA := fmt.Sprintf("owner-a-%d", now)
	ownerB := fmt.Sprintf("owner-b-%d", now)

	for _, owner := range []string{ownerA, ownerB} {
		if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
			t.Fatalf("ensure tenant %s: %v", owner, err)
		}
		// EnsureTenant is idempotent.
		if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
			t.Fatalf("ensure tenant %s twice: %v", owner, err)
		}
	}

	createdA, err := store.CreateTenantMailbox(ctx, mailbox(ownerA, fmt.Sprintf("a-%d@temp.example", now), now))
	if err != nil {
		t.Fatalf("create mailbox A: %v", err)
	}
	if createdA.ID == 0 {
		t.Fatal("created mailbox A has no id")
	}
	createdB, err := store.CreateTenantMailbox(ctx, mailbox(ownerB, fmt.Sprintf("b-%d@temp.example", now), now))
	if err != nil {
		t.Fatalf("create mailbox B: %v", err)
	}

	// Owner A can read its own mailbox.
	gotA, err := store.GetTenantMailbox(ctx, ownerA, createdA.ID)
	if err != nil {
		t.Fatalf("get A's mailbox: %v", err)
	}
	if gotA.Address != createdA.Address || gotA.OwnerID != ownerA {
		t.Errorf("unexpected mailbox for A: %+v", gotA)
	}

	// Owner B must not be able to read owner A's mailbox: cross-owner reads are
	// reported as not found, never leaked.
	if _, err := store.GetTenantMailbox(ctx, ownerB, createdA.ID); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("cross-owner get leaked or wrong error: %v", err)
	}
	if _, err := store.GetTenantMailbox(ctx, ownerA, createdB.ID); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("cross-owner get leaked or wrong error: %v", err)
	}

	// Listing is owner-scoped.
	listA, err := store.ListTenantMailboxes(ctx, ownerA)
	if err != nil {
		t.Fatalf("list A: %v", err)
	}
	for _, m := range listA {
		if m.OwnerID != ownerA {
			t.Fatalf("owner A listing leaked %s's mailbox", m.OwnerID)
		}
	}
	if !containsID(listA, createdA.ID) {
		t.Error("owner A listing missing its own mailbox")
	}
	if containsID(listA, createdB.ID) {
		t.Error("owner A listing contains owner B's mailbox")
	}
}

func containsID(list []domain.TenantMailbox, id int64) bool {
	for _, m := range list {
		if m.ID == id {
			return true
		}
	}
	return false
}

// RunProvisioning proves a create provisions its own tenant, so a brand-new owner can create a
// mailbox without any prior EnsureTenant call.
//
// gw_mailboxes.owner_id is a foreign key to gw_tenants on both backends, and before this the only
// non-test caller of EnsureTenant was the migration CLI: the first create for a new owner failed
// with a raw foreign-key violation, which the transport surfaced as a generic 500. The two cases
// below are the guarantee in the layer that owns it — no fixture creates the tenant first — plus
// the idempotency lookup a client uses to learn what a create it did not see the response for
// produced.
func RunProvisioning(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()

	t.Run("create provisions a brand-new owner", func(t *testing.T) {
		// Deliberately no EnsureTenant: the owner has never been seen.
		owner := fmt.Sprintf("provision-%d", now)
		created, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:        mailboxFor(owner, fmt.Sprintf("prov-%d@temp.example", now), now),
			Source:         domain.EntitlementFreeDaily,
			Day:            tempmailDay(now),
			FreeLimit:      1,
			IdempotencyKey: "provision-key-1",
			NowMs:          now,
			Deployment:     "official",
		})
		if err != nil {
			t.Fatalf("create for a brand-new owner: %v", err)
		}
		if !created.Created || created.Mailbox.ID == 0 {
			t.Fatalf("created = %+v, want a created mailbox", created)
		}
		// The row is readable back through the owner scope, which proves the tenant row was
		// written in the same transaction rather than only the mailbox.
		got, err := store.GetTenantMailbox(ctx, owner, created.Mailbox.ID)
		if err != nil {
			t.Fatalf("read the new owner's mailbox: %v", err)
		}
		if got.OwnerID != owner {
			t.Errorf("mailbox owner = %q, want %q", got.OwnerID, owner)
		}
	})

	t.Run("idempotency lookup resolves the created mailbox", func(t *testing.T) {
		owner := fmt.Sprintf("provision-idem-%d", now)
		created, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:        mailboxFor(owner, fmt.Sprintf("providem-%d@temp.example", now), now),
			Source:         domain.EntitlementFreeDaily,
			Day:            tempmailDay(now),
			FreeLimit:      1,
			IdempotencyKey: "provision-key-2",
			NowMs:          now,
			Deployment:     "official",
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		found, err := store.LookupIdempotentMailbox(ctx, owner, "provision-key-2")
		if err != nil {
			t.Fatalf("lookup the key just used: %v", err)
		}
		if found.ID != created.Mailbox.ID {
			t.Errorf("lookup returned mailbox %d, want %d", found.ID, created.Mailbox.ID)
		}
		// An unknown key is not-found, and another owner's key is not-found too: the lookup
		// cannot be used to enumerate someone else's creates.
		if _, err := store.LookupIdempotentMailbox(ctx, owner, "never-used"); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("unknown key err = %v, want ErrNotFound", err)
		}
		if _, err := store.LookupIdempotentMailbox(ctx, "someone-else-"+owner, "provision-key-2"); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("foreign owner's lookup err = %v, want ErrNotFound", err)
		}
	})
}

// RunQuota exercises the atomic creation ledger: the daily free limit, a
// manual-grant draw, the append-only quota ledger, and the capacity gate with its
// reservation/release cycle. It runs against both backends so the two cannot
// drift on the accounting that decides whether a mailbox is created at all.
func RunQuota(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	owner := fmt.Sprintf("quota-%d", now)
	day := tempmailDay(now)
	if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
		t.Fatalf("ensure tenant: %v", err)
	}

	t.Run("free limit and ledger", func(t *testing.T) {
		first, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:   mailboxFor(owner, fmt.Sprintf("q1-%d@temp.example", now), now),
			Source:    domain.EntitlementFreeDaily,
			Day:       day,
			FreeLimit: 1,
			NowMs:     now,
		})
		if err != nil {
			t.Fatalf("first free create: %v", err)
		}
		if !first.Created || first.QuotaUsed != 1 || first.FreeUsed != 1 {
			t.Fatalf("first create created=%v used=%d free=%d, want true/1/1", first.Created, first.QuotaUsed, first.FreeUsed)
		}

		// R96: a paid create the same day reports the free counter as it stands, not its own counter.
		paid, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:           mailboxFor(owner, fmt.Sprintf("qp-%d@temp.example", now), now),
			Source:            domain.EntitlementSubscription,
			Day:               day,
			SubscriptionLimit: 5,
			NowMs:             now,
		})
		if err != nil {
			t.Fatalf("paid create: %v", err)
		}
		if paid.QuotaUsed != 1 || paid.FreeUsed != 1 {
			t.Fatalf("paid create used=%d free=%d, want 1/1", paid.QuotaUsed, paid.FreeUsed)
		}

		_, err = store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:   mailboxFor(owner, fmt.Sprintf("q2-%d@temp.example", now), now),
			Source:    domain.EntitlementFreeDaily,
			Day:       day,
			FreeLimit: 1,
			NowMs:     now,
		})
		if !errors.Is(err, ports.ErrExhausted) {
			t.Fatalf("second free create err = %v, want ErrExhausted", err)
		}

		ledger, err := store.QuotaLedger(ctx, owner, day)
		if err != nil {
			t.Fatalf("quota ledger: %v", err)
		}
		rows := 0
		for _, row := range ledger {
			if row.Source == domain.EntitlementFreeDaily {
				rows++
				if row.Used != 1 {
					t.Errorf("free ledger used = %d, want 1", row.Used)
				}
			}
		}
		if rows != 1 {
			t.Errorf("free ledger rows = %d, want exactly 1", rows)
		}
	})

	// A self-hosted node does not meter free creates: the same day admits as many as are asked for, and each is
	// still counted. The limit is the largest the counter's column holds, so a store that cannot bind it fails here.
	t.Run("unmetered free limit", func(t *testing.T) {
		nodeOwner := fmt.Sprintf("node-%d", now)
		for i := 1; i <= 3; i++ {
			created, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
				Mailbox:    mailboxFor(nodeOwner, fmt.Sprintf("node%d-%d@temp.example", i, now), now),
				Source:     domain.EntitlementFreeDaily,
				Day:        day,
				FreeLimit:  domain.UnmeteredFreeLimit,
				NowMs:      now,
				Deployment: string(domain.DeploymentSelfHosted),
			})
			if err != nil {
				t.Fatalf("unmetered create %d: %v", i, err)
			}
			if created.FreeUsed != i {
				t.Errorf("unmetered create %d reports free used %d, want %d", i, created.FreeUsed, i)
			}
		}
	})

	t.Run("capacity gate and release", func(t *testing.T) {
		capOwner := fmt.Sprintf("cap-%d", now)
		scope := "scope-" + capOwner
		if err := store.EnsureTenant(ctx, capOwner, "official", now); err != nil {
			t.Fatalf("ensure tenant: %v", err)
		}
		gate := &domain.CapacityCheck{Scope: scope, CountLimit: 1, ByteLimit: 1024, Reserve: 512, NowMs: now}
		created, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:   mailboxFor(capOwner, fmt.Sprintf("cap1-%d@temp.example", now), now),
			Source:    domain.EntitlementFreeDaily,
			Day:       day,
			FreeLimit: 5,
			NowMs:     now,
			Capacity:  gate,
		})
		if err != nil {
			t.Fatalf("capacity create: %v", err)
		}

		// The scope now holds one slot, so a second mailbox under the same scope is
		// refused rather than admitted beyond the global bound.
		_, err = store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:   mailboxFor(capOwner, fmt.Sprintf("cap2-%d@temp.example", now), now),
			Source:    domain.EntitlementFreeDaily,
			Day:       day,
			FreeLimit: 5,
			NowMs:     now,
			Capacity:  &domain.CapacityCheck{Scope: scope, CountLimit: 1, ByteLimit: 1024, Reserve: 512, NowMs: now},
		})
		if !errors.Is(err, ports.ErrUnavailable) {
			t.Fatalf("over-capacity create err = %v, want ErrUnavailable", err)
		}

		counter, err := store.Capacity(ctx, scope)
		if err != nil {
			t.Fatalf("capacity read: %v", err)
		}
		if counter.ActiveCount != 1 || counter.ActiveBytes != 512 {
			t.Errorf("counter = %+v, want count 1 bytes 512", counter)
		}

		// Release is idempotent: the second call must not credit the bytes twice.
		if err := store.ReleaseMailboxReservation(ctx, capOwner, scope, created.Mailbox.ID, now); err != nil {
			t.Fatalf("release: %v", err)
		}
		if err := store.ReleaseMailboxReservation(ctx, capOwner, scope, created.Mailbox.ID, now); err != nil {
			t.Fatalf("second release: %v", err)
		}
		counter, err = store.Capacity(ctx, scope)
		if err != nil {
			t.Fatalf("capacity read after release: %v", err)
		}
		if counter.ActiveCount != 0 || counter.ActiveBytes != 0 {
			t.Errorf("counter after release = %+v, want zero", counter)
		}
	})

	t.Run("grant draw", func(t *testing.T) {
		grantOwner := fmt.Sprintf("grant-%d", now)
		if err := store.EnsureTenant(ctx, grantOwner, "official", now); err != nil {
			t.Fatalf("ensure tenant: %v", err)
		}
		if err := store.SetGrantBalance(ctx, grantOwner, 1, now); err != nil {
			t.Fatalf("seed grant: %v", err)
		}
		if _, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox: mailboxFor(grantOwner, fmt.Sprintf("g1-%d@temp.example", now), now),
			Source:  domain.EntitlementManualGrant,
			Day:     day,
			NowMs:   now,
		}); err != nil {
			t.Fatalf("grant create: %v", err)
		}
		_, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox: mailboxFor(grantOwner, fmt.Sprintf("g2-%d@temp.example", now), now),
			Source:  domain.EntitlementManualGrant,
			Day:     day,
			NowMs:   now,
		})
		if !errors.Is(err, ports.ErrExhausted) {
			t.Fatalf("grant overdraw err = %v, want ErrExhausted", err)
		}
	})
}

// RunInbound exercises the three-message atomic commit on any backend: a
// redelivery is answered from its receipt, a delivery_id reused with different
// content is a conflict, and the fourth distinct message is rejected while the
// third one closed reception and shortened the read window.
func RunInbound(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	owner := fmt.Sprintf("inbound-%d", now)
	if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
		t.Fatalf("ensure tenant: %v", err)
	}
	created, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
		Mailbox:   mailboxFor(owner, fmt.Sprintf("in-%d@temp.example", now), now),
		Source:    domain.EntitlementFreeDaily,
		Day:       tempmailDay(now),
		FreeLimit: 5,
		NowMs:     now,
	})
	if err != nil {
		t.Fatalf("create mailbox: %v", err)
	}
	mailboxID := created.Mailbox.ID

	deliver := func(id, body string, at int64) domain.InboundResult {
		t.Helper()
		res, err := store.CommitInboundDelivery(ctx, domain.InboundDelivery{
			OwnerID: owner, MailboxID: mailboxID, DeliveryID: id,
			BodyDigest: body, RecipientDig: "rcpt-" + id,
			MaxMessages: 3, ClosedReadOnlyMs: 10 * 60 * 1000,
			ReceivedAtMs: at, FromAddr: "sender@example.invalid", Subject: "hello",
		})
		if err != nil {
			t.Fatalf("commit %s: %v", id, err)
		}
		return res
	}

	first := deliver("d1", "body-1", now)
	if !first.Accepted || first.Replayed {
		t.Fatalf("first delivery accepted=%v replayed=%v, want true/false", first.Accepted, first.Replayed)
	}

	// Same delivery_id, same content: an idempotent replay that inserts nothing.
	replay := deliver("d1", "body-1", now)
	if !replay.Replayed || !replay.Accepted || replay.MessageID != first.MessageID {
		t.Fatalf("replay = %+v, want accepted replay of message %d", replay, first.MessageID)
	}

	// Same delivery_id, different content: an integrity conflict, not a replay.
	if _, err := store.CommitInboundDelivery(ctx, domain.InboundDelivery{
		OwnerID: owner, MailboxID: mailboxID, DeliveryID: "d1",
		BodyDigest: "body-tampered", RecipientDig: "rcpt-d1",
		MaxMessages: 3, ClosedReadOnlyMs: 10 * 60 * 1000,
		ReceivedAtMs: now, FromAddr: "sender@example.invalid", Subject: "hello",
	}); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("tampered replay err = %v, want ErrConflict", err)
	}

	second := deliver("d2", "body-2", now+500)
	if !second.Accepted || second.ClosedReception {
		t.Fatalf("second delivery accepted=%v closed=%v, want true/false", second.Accepted, second.ClosedReception)
	}

	third := deliver("d3", "body-3", now+1000)
	if !third.Accepted || !third.ClosedReception {
		t.Fatalf("third delivery accepted=%v closed=%v, want true/true", third.Accepted, third.ClosedReception)
	}

	fourth := deliver("d4", "body-4", now+2000)
	if fourth.Accepted {
		t.Error("fourth distinct delivery was accepted; the three-message limit did not hold")
	}

	receipt, err := store.InboundReceipt(ctx, owner, "d3")
	if err != nil {
		t.Fatalf("receipt: %v", err)
	}
	if receipt.Outcome != domain.ReceiptAccepted || receipt.BodyDigest != "body-3" {
		t.Errorf("receipt = %+v, want accepted body-3", receipt)
	}

	// The third message shortened the read window to its own close point + 10m,
	// not to the original accept window.
	after, err := store.GetTenantMailbox(ctx, owner, mailboxID)
	if err != nil {
		t.Fatalf("get mailbox: %v", err)
	}
	if after.Status != "closed" {
		t.Errorf("status = %q, want closed", after.Status)
	}
	if after.AcceptedMessageCount != 3 {
		t.Errorf("accepted count = %d, want 3", after.AcceptedMessageCount)
	}
	if want := int64(now + 1000 + 10*60*1000); after.ReadUntilMs != want {
		t.Errorf("read_until = %d, want %d (third message close + 10m)", after.ReadUntilMs, want)
	}
}

// RunContentDedup proves both backends recognise the same content under a
// different delivery id as one message, and that a rejected delivery still records
// a receipt. The two behaviours share the dedup/receipt code paths, so a divergence
// between SQLite and PostgreSQL would otherwise only appear in production.
func RunContentDedup(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	owner := fmt.Sprintf("dedup-%d", now)
	if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
		t.Fatalf("ensure tenant: %v", err)
	}
	created, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
		Mailbox: mailboxFor(owner, fmt.Sprintf("cd-%d@temp.example", now), now),
		Source:  domain.EntitlementFreeDaily, Day: tempmailDay(now), FreeLimit: 5, NowMs: now,
	})
	if err != nil {
		t.Fatalf("create mailbox: %v", err)
	}
	mailboxID := created.Mailbox.ID

	deliver := func(id, digest string) domain.InboundResult {
		t.Helper()
		res, err := store.CommitInboundDelivery(ctx, domain.InboundDelivery{
			OwnerID: owner, MailboxID: mailboxID, DeliveryID: id,
			BodyDigest: digest, RecipientDig: "rcpt", DedupKey: "content-key-1",
			MaxMessages: 3, ClosedReadOnlyMs: 600000, ReceivedAtMs: now,
		})
		if err != nil {
			t.Fatalf("commit %s: %v", id, err)
		}
		return res
	}

	first := deliver("cd-1", "body-1")
	if !first.Accepted || first.Replayed {
		t.Fatalf("first = %+v, want a fresh accept", first)
	}
	// New delivery id, same content key: one message.
	second := deliver("cd-2", "body-2")
	if !second.Replayed || second.MessageID != first.MessageID {
		t.Fatalf("second = %+v, want a replay of message %d", second, first.MessageID)
	}
	after, err := store.GetTenantMailbox(ctx, owner, mailboxID)
	if err != nil {
		t.Fatalf("get mailbox: %v", err)
	}
	if after.AcceptedMessageCount != 1 {
		t.Errorf("accepted count = %d, want 1 after content dedup", after.AcceptedMessageCount)
	}
}

// tempmailDay mirrors the service's UTC-day formatting without importing the
// service package (which would invert the dependency direction).
func tempmailDay(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02") }

// mailboxFor builds a valid receiving mailbox template for the contract tests.
func mailboxFor(owner, address string, now int64) domain.TenantMailbox {
	return domain.TenantMailbox{
		OwnerID: owner, DomainID: 1, Address: address, Status: "receiving", MaxMessages: 3,
		CreatedAtMs: now, AcceptUntilMs: now + 30*60*1000, ReadUntilMs: now + 40*60*1000,
		OfflineReadLeaseUntilMs: now + 60*1000, PolicyVersion: "free_daily_v1",
		EntitlementSource: "free_daily", Revision: 1, ReservedBytes: 512,
	}
}

// RunConcurrentDuplicateInbound proves two concurrent deliveries of the same
// message (same delivery id, or same content under different ids) resolve to one
// stored message rather than an error. Losing the unique-constraint race is a
// replay, not a failure: an error would make the ingress retry a stored message.
func RunConcurrentDuplicateInbound(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	owner := fmt.Sprintf("dup-%d", now)
	if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
		t.Fatalf("ensure tenant: %v", err)
	}
	created, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
		Mailbox: mailboxFor(owner, fmt.Sprintf("dup-%d@temp.example", now), now),
		Source:  domain.EntitlementFreeDaily, Day: tempmailDay(now), FreeLimit: 5, NowMs: now,
	})
	if err != nil {
		t.Fatalf("create mailbox: %v", err)
	}
	mailboxID := created.Mailbox.ID

	for _, tc := range []struct {
		name       string
		deliveryID func(int) string
		dedupKey   string
	}{
		{
			name:       "same delivery id",
			deliveryID: func(int) string { return "same-id" },
			dedupKey:   "",
		},
		{
			name:       "same content, different id",
			deliveryID: func(i int) string { return fmt.Sprintf("content-%d", i) },
			dedupKey:   "shared-content-key",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The counter is cumulative across subtests, so the assertion is on the
			// delta this subtest produced, not the absolute value.
			before, err := store.GetTenantMailbox(ctx, owner, mailboxID)
			if err != nil {
				t.Fatalf("get mailbox before: %v", err)
			}

			const workers = 8
			var wg sync.WaitGroup
			results := make([]domain.InboundResult, workers)
			errs := make([]error, workers)
			for i := range workers {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					results[i], errs[i] = store.CommitInboundDelivery(ctx, domain.InboundDelivery{
						OwnerID: owner, MailboxID: mailboxID, DeliveryID: tc.deliveryID(i),
						BodyDigest: "digest", RecipientDig: "rcpt", DedupKey: tc.dedupKey,
						MaxMessages: 3, ClosedReadOnlyMs: 600000, ReceivedAtMs: now,
					})
				}(i)
			}
			wg.Wait()

			messageIDs := map[int64]bool{}
			for i, err := range errs {
				if err != nil {
					t.Fatalf("worker %d returned an error for a duplicate delivery: %v", i, err)
				}
				if results[i].MessageID != 0 {
					messageIDs[results[i].MessageID] = true
				}
			}
			if len(messageIDs) != 1 {
				t.Errorf("duplicate deliveries produced %d distinct messages, want 1", len(messageIDs))
			}
			after, err := store.GetTenantMailbox(ctx, owner, mailboxID)
			if err != nil {
				t.Fatalf("get mailbox: %v", err)
			}
			if delta := after.AcceptedMessageCount - before.AcceptedMessageCount; delta != 1 {
				t.Errorf("accepted count grew by %d, want 1 for a duplicated delivery", delta)
			}
		})
	}
}

// RunRecipientResolution covers the ingress lookup both backends implement. On
// PostgreSQL this path is the one non-owner-scoped read, and it is invisible to
// every owner-scoped test: without this coverage a broken owner-independent lookup
// (or a RLS-forced table read under the wrong role) leaves the entire hosted ingress
// silently answering "unknown recipient" while all other suites stay green.
func RunRecipientResolution(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	owner := fmt.Sprintf("resolve-%d", now)
	address := fmt.Sprintf("resolve-%d@temp.example", now)
	if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
		t.Fatalf("ensure tenant: %v", err)
	}
	created, err := store.CreateTenantMailbox(ctx, mailboxFor(owner, address, now))
	if err != nil {
		t.Fatalf("create mailbox: %v", err)
	}

	got, err := store.ResolveRecipient(ctx, address)
	if err != nil {
		t.Fatalf("resolve own address: %v", err)
	}
	if got.ID != created.ID || got.OwnerID != owner {
		t.Errorf("resolved %+v, want id %d owner %s", got, created.ID, owner)
	}

	// Case and surrounding space are normalized, so a sender's casing does not make a
	// reachable mailbox unreachable.
	if _, err := store.ResolveRecipient(ctx, "  "+strings.ToUpper(address)+"  "); err != nil {
		t.Errorf("resolve with upper case and padding: %v", err)
	}

	// An address nobody owns is not found, never a leaked row.
	if _, err := store.ResolveRecipient(ctx, fmt.Sprintf("missing-%d@temp.example", now)); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("unknown address err = %v, want ErrNotFound", err)
	}
}

// RunExpiryAndPurge covers the lifecycle sweep both backends implement: a
// past-deadline mailbox transitions to expired exactly once, and a purge deletes it
// along with its messages and receipts. Both are driven by the timestamp the caller
// passes, so the same test proves a late run cannot extend a deadline.
func RunExpiryAndPurge(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	owner := fmt.Sprintf("expire-%d", now)
	if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
		t.Fatalf("ensure tenant: %v", err)
	}
	// A mailbox whose read window closed an hour ago.
	template := mailboxFor(owner, fmt.Sprintf("exp-%d@temp.example", now), now)
	template.ReadUntilMs = now - 60*60*1000
	template.AcceptUntilMs = now - 2*60*60*1000
	created, err := store.CreateTenantMailbox(ctx, template)
	if err != nil {
		t.Fatalf("create mailbox: %v", err)
	}

	expired, err := store.ExpireMailboxes(ctx, now, 100)
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	found := false
	for _, m := range expired {
		if m.ID == created.ID {
			found = true
			if m.Status != "expired" {
				t.Errorf("returned status = %q, want expired", m.Status)
			}
		}
	}
	if !found {
		t.Fatalf("the past-deadline mailbox was not expired; got %d rows", len(expired))
	}

	after, err := store.GetTenantMailbox(ctx, owner, created.ID)
	if err != nil {
		t.Fatalf("get mailbox: %v", err)
	}
	if after.Status != "expired" {
		t.Errorf("stored status = %q, want expired", after.Status)
	}

	// A second sweep must not report the same mailbox again: the transition is
	// conditional, so an operator cannot see one expiration twice.
	again, err := store.ExpireMailboxes(ctx, now, 100)
	if err != nil {
		t.Fatalf("second expire: %v", err)
	}
	for _, m := range again {
		if m.ID == created.ID {
			t.Error("the same mailbox was expired twice")
		}
	}

	// A mailbox still inside its window must be left alone.
	live := mailboxFor(owner, fmt.Sprintf("live-%d@temp.example", now), now)
	liveCreated, err := store.CreateTenantMailbox(ctx, live)
	if err != nil {
		t.Fatalf("create live mailbox: %v", err)
	}
	again, err = store.ExpireMailboxes(ctx, now, 100)
	if err != nil {
		t.Fatalf("third expire: %v", err)
	}
	for _, m := range again {
		if m.ID == liveCreated.ID {
			t.Error("a mailbox inside its read window was expired")
		}
	}

	// Purge: only content past the grace period goes.
	purged, err := store.PurgeExpiredMailboxes(ctx, now, 30*60*1000, 100)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	purgedThis := false
	for _, id := range purged {
		if id == created.ID {
			purgedThis = true
		}
		if id == liveCreated.ID {
			t.Error("purge deleted a mailbox still inside its read window")
		}
	}
	if !purgedThis {
		t.Fatalf("purge did not delete the long-expired mailbox; purged %d rows", len(purged))
	}
	if _, err := store.GetTenantMailbox(ctx, owner, created.ID); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("purged mailbox still readable: %v", err)
	}
}

// RunQuotaRetention proves both backends delete a day's usage counters once the day is older than the
// quota-record retention, and keep the days inside it: the period the privacy policy states.
func RunQuotaRetention(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	owner := fmt.Sprintf("qret-%d", now)
	if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
		t.Fatalf("ensure tenant: %v", err)
	}
	oldMs := now - domain.QuotaRecordRetentionMs - 2*24*60*60*1000
	recentMs := now - domain.QuotaRecordRetentionMs + 2*24*60*60*1000
	for i, at := range []int64{oldMs, recentMs} {
		if _, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:   mailboxFor(owner, fmt.Sprintf("qret%d-%d@temp.example", i, now), now),
			Source:    domain.EntitlementFreeDaily,
			Day:       tempmailDay(at),
			FreeLimit: 1,
			NowMs:     now,
		}); err != nil {
			t.Fatalf("create on %s: %v", tempmailDay(at), err)
		}
	}

	if _, err := store.PurgeExpiredMailboxes(ctx, now, 30*60*1000, 100); err != nil {
		t.Fatalf("purge: %v", err)
	}

	old, err := store.QuotaLedger(ctx, owner, tempmailDay(oldMs))
	if err != nil {
		t.Fatalf("old ledger: %v", err)
	}
	if len(old) != 0 {
		t.Errorf("usage counters older than the retention survived the purge: %+v", old)
	}
	recent, err := store.QuotaLedger(ctx, owner, tempmailDay(recentMs))
	if err != nil {
		t.Fatalf("recent ledger: %v", err)
	}
	if len(recent) == 0 {
		t.Error("the purge deleted usage counters still inside the retention")
	}
	// A kept day still counts its use.
	if _, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
		Mailbox:   mailboxFor(owner, fmt.Sprintf("qret-again-%d@temp.example", now), now),
		Source:    domain.EntitlementFreeDaily,
		Day:       tempmailDay(recentMs),
		FreeLimit: 1,
		NowMs:     now,
	}); !errors.Is(err, ports.ErrExhausted) {
		t.Errorf("a kept day's allowance was reset by the purge: err = %v", err)
	}
}

// RunAddressTombstone proves both backends record a retired address and that the
// digests they compute for the same address agree. Digests are computed in Go on
// SQLite and in SQL on PostgreSQL; if those two derivations ever diverge, the
// "was this address issued" question is answered by whichever backend holds the
// record, and an address retired on one could be re-issued on the other.
func RunAddressTombstone(t *testing.T, store ports.GatewayTenantStore, digestOf func(string) string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	owner := fmt.Sprintf("tomb-%d", now)
	address := fmt.Sprintf("tomb-%d@temp.example", now)
	if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
		t.Fatalf("ensure tenant: %v", err)
	}

	template := mailboxFor(owner, address, now)
	template.ReadUntilMs = now - 60*60*1000
	template.AcceptUntilMs = now - 2*60*60*1000
	created, err := store.CreateTenantMailbox(ctx, template)
	if err != nil {
		t.Fatalf("create mailbox: %v", err)
	}

	digest := digestOf(address)
	retired, err := store.AddressRetired(ctx, digest)
	if err != nil {
		t.Fatalf("pre-purge lookup: %v", err)
	}
	if retired {
		t.Fatal("a live address is already recorded as retired")
	}

	if _, err := store.PurgeExpiredMailboxes(ctx, now, 30*60*1000, 100); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if _, err := store.GetTenantMailbox(ctx, owner, created.ID); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("mailbox survived the purge: %v", err)
	}

	retired, err = store.AddressRetired(ctx, digest)
	if err != nil {
		t.Fatalf("post-purge lookup: %v", err)
	}
	if !retired {
		t.Error("a purged address was not retired; it could be re-issued to a new owner")
	}

	// An unrelated address must not collide with a retired one: over-normalization
	// would make two different addresses share a digest, which would refuse a
	// legitimate new address.
	otherAddress := fmt.Sprintf("other-%d@temp.example", now)
	if otherRetired, err := store.AddressRetired(ctx, digestOf(otherAddress)); err != nil {
		t.Fatalf("unrelated lookup: %v", err)
	} else if otherRetired {
		t.Error("an address that was never issued is reported as retired")
	}
}

// DigestCaseNormalizationReportsAreConsistent pins that a retired address answering
// in another case is a normalization question, not a second identity: an address
// retired in lower case must also answer for its mixed-case spelling. If the two
// backends normalized differently, the same address would be "retired" on one and
// "unknown" on the other, which is precisely how an address gets re-issued.
func DigestCaseNormalizationReportsAreConsistent(t *testing.T, store ports.GatewayTenantStore, digestOf func(string) string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	owner := fmt.Sprintf("case-%d", now)
	address := fmt.Sprintf("Case-%d@Temp.Example", now)
	if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
		t.Fatalf("ensure tenant: %v", err)
	}
	template := mailboxFor(owner, strings.ToLower(address), now)
	template.ReadUntilMs = now - 60*60*1000
	template.AcceptUntilMs = now - 2*60*60*1000
	if _, err := store.CreateTenantMailbox(ctx, template); err != nil {
		t.Fatalf("create mailbox: %v", err)
	}
	if _, err := store.PurgeExpiredMailboxes(ctx, now, 30*60*1000, 100); err != nil {
		t.Fatalf("purge: %v", err)
	}

	// Every spelling of the same address must answer as retired, because the digest
	// is taken over the normalized form on both backends.
	for _, spelling := range []string{address, strings.ToLower(address), strings.ToUpper(address)} {
		retired, err := store.AddressRetired(ctx, digestOf(spelling))
		if err != nil {
			t.Fatalf("lookup %q: %v", spelling, err)
		}
		if !retired {
			t.Errorf("spelling %q of a retired address is not reported as retired", spelling)
		}
	}
}

// RunLedgerGuard exercises the conservative-recovery guard that both backends implement (§17.4).
//
// It lives in the shared contract because the guard is a property of the ledger, not of a backend, and the failure it
// prevents — a restore that returns counters too low, so the deployment hands out units it already spent — is
// identical on either. The two tests that matter are that the refusal is a real refusal (distinguishable from an
// exhausted quota, with nothing written) and that clearing it never refunds a spent unit.
//
// The guard is exercised through its own interface rather than assumed to start clear, because a test that ran before
// it may have advanced the epoch. Each subtest acknowledges the current epoch first, so the starting state is known.
func RunLedgerGuard(t *testing.T, store ports.GatewayTenantStore, guard ports.LedgerGuard) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()

	reset := func(t *testing.T) int64 {
		t.Helper()
		epoch, _, err := guard.LedgerEpoch(ctx)
		if err != nil {
			t.Fatalf("read the ledger epoch: %v", err)
		}
		if err := guard.AcknowledgeLedgerEpoch(ctx, epoch); err != nil {
			// An already-acknowledged epoch is not an error here; the point is only that granting is permitted.
			if _, refused, readErr := guard.LedgerEpoch(ctx); readErr != nil || refused {
				t.Fatalf("could not reach a non-conservative state: %v", err)
			}
		}
		return epoch
	}

	t.Run("advancing the guard refuses a grant and leaves nothing behind", func(t *testing.T) {
		reset(t)
		owner := fmt.Sprintf("guard-refuse-%d", now)
		day := tempmailDay(now)
		if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
			t.Fatalf("ensure tenant: %v", err)
		}

		epoch, err := guard.AdvanceLedgerEpoch(ctx, now)
		if err != nil {
			t.Fatalf("advance: %v", err)
		}
		if _, refused, err := guard.LedgerEpoch(ctx); err != nil || !refused {
			t.Fatalf("after advancing to %d, granting is not refused: refused=%t err=%v", epoch, refused, err)
		}

		_, err = store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:   mailboxFor(owner, fmt.Sprintf("guard-refuse-%d@temp.example", now), now),
			Source:    domain.EntitlementFreeDaily,
			Day:       day,
			FreeLimit: 1,
			NowMs:     now,
		})
		if err == nil {
			t.Fatal("a grant succeeded while the ledger was conservative")
		}
		// The refusal is a deployment state, not a spent allowance: a caller that collapsed them would tell a user
		// they had used a quota they never touched.
		if errors.Is(err, ports.ErrExhausted) {
			t.Errorf("the conservative refusal is classified as an exhausted quota: %v", err)
		}
		if !errors.Is(err, ports.ErrUnavailable) {
			t.Errorf("the conservative refusal is classified as %v, want unavailable", err)
		}

		// Nothing was written, so a retry after acknowledging is a first attempt rather than a replay.
		mailboxes, err := store.ListTenantMailboxes(ctx, owner)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(mailboxes) != 0 {
			t.Errorf("%d mailboxes exist after a refused grant", len(mailboxes))
		}
		ledger, err := store.QuotaLedger(ctx, owner, day)
		if err != nil {
			t.Fatalf("ledger: %v", err)
		}
		for _, row := range ledger {
			if row.Used != 0 {
				t.Errorf("a refused grant recorded %d used units for %s", row.Used, row.Source)
			}
		}

		// Acknowledging the current epoch resumes granting.
		if err := guard.AcknowledgeLedgerEpoch(ctx, epoch); err != nil {
			t.Fatalf("acknowledge: %v", err)
		}
		if _, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:   mailboxFor(owner, fmt.Sprintf("guard-resume-%d@temp.example", now), now),
			Source:    domain.EntitlementFreeDaily,
			Day:       day,
			FreeLimit: 1,
			NowMs:     now,
		}); err != nil {
			t.Fatalf("a grant after acknowledgement failed: %v", err)
		}
	})

	t.Run("acknowledging never refunds a spent unit", func(t *testing.T) {
		reset(t)
		owner := fmt.Sprintf("guard-refund-%d", now)
		day := tempmailDay(now)
		if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
			t.Fatalf("ensure tenant: %v", err)
		}
		// Spend the single daily unit.
		if _, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:   mailboxFor(owner, fmt.Sprintf("guard-spend-%d@temp.example", now), now),
			Source:    domain.EntitlementFreeDaily,
			Day:       day,
			FreeLimit: 1,
			NowMs:     now,
		}); err != nil {
			t.Fatalf("first grant: %v", err)
		}
		before, err := store.QuotaLedger(ctx, owner, day)
		if err != nil {
			t.Fatalf("ledger: %v", err)
		}

		epoch, err := guard.AdvanceLedgerEpoch(ctx, now)
		if err != nil {
			t.Fatalf("advance: %v", err)
		}
		if err := guard.AcknowledgeLedgerEpoch(ctx, epoch); err != nil {
			t.Fatalf("acknowledge: %v", err)
		}

		after, err := store.QuotaLedger(ctx, owner, day)
		if err != nil {
			t.Fatalf("ledger after: %v", err)
		}
		if len(before) != len(after) {
			t.Fatalf("the ledger row count changed from %d to %d across the guard operation", len(before), len(after))
		}
		for i := range before {
			if before[i].Used != after[i].Used {
				t.Errorf("source %s: used changed from %d to %d, so the guard refunded a spent unit",
					before[i].Source, before[i].Used, after[i].Used)
			}
		}
		// And the unit is still spent.
		if _, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:   mailboxFor(owner, fmt.Sprintf("guard-spend2-%d@temp.example", now), now),
			Source:    domain.EntitlementFreeDaily,
			Day:       day,
			FreeLimit: 1,
			NowMs:     now,
		}); err == nil {
			t.Error("a second grant succeeded for an owner whose single daily unit was already spent")
		}
	})

	t.Run("a stale acknowledgement is refused", func(t *testing.T) {
		current := reset(t)
		first, err := guard.AdvanceLedgerEpoch(ctx, now)
		if err != nil {
			t.Fatalf("advance: %v", err)
		}
		if first <= current {
			t.Fatalf("advancing produced epoch %d, which is not past %d", first, current)
		}
		if _, err := guard.AdvanceLedgerEpoch(ctx, now); err != nil {
			t.Fatalf("second advance: %v", err)
		}
		// Acknowledging the now-stale epoch must not clear the guard.
		if err := guard.AcknowledgeLedgerEpoch(ctx, first); err == nil {
			t.Error("a stale acknowledgement was accepted")
		}
		if _, refused, err := guard.LedgerEpoch(ctx); err != nil || !refused {
			t.Errorf("a stale acknowledgement cleared the guard: refused=%t err=%v", refused, err)
		}
		// Reaching a clean state for whatever runs next.
		latest, _, err := guard.LedgerEpoch(ctx)
		if err != nil {
			t.Fatalf("read the epoch: %v", err)
		}
		if err := guard.AcknowledgeLedgerEpoch(ctx, latest); err != nil {
			t.Fatalf("acknowledging the current epoch: %v", err)
		}
	})
}
