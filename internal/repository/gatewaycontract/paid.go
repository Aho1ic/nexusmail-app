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

// RunPaidSource exercises the subscription entitlement source on any backend (§11.7, DEC-24).
//
// This suite exists because the two backends *disagreed* about the paid source, and the
// disagreement was invisible to every existing test: PostgreSQL had no `subscription` case at
// all, so a paid create fell through to the unknown-source default and was refused as a 400,
// while SQLite treated the same request as consuming nothing and therefore being unlimited.
// The official deployment runs PostgreSQL, so the source that paying users need was the one
// that could not be used, and the one that could be used had no cap.
//
// Both halves of that are asserted here: the paid source must be *usable* and *capped*, and
// the cap must come from the request's subscription allowance rather than from a hardcoded
// constant, so the two backends cannot drift apart again without failing this suite.
func RunPaidSource(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// Each subtest uses its own owner and day, so a shared database with other suites'
	// leftovers cannot make a counter appear pre-consumed.
	seed := func(t *testing.T, label string) (string, string) {
		t.Helper()
		owner := fmt.Sprintf("paid-%s-%d", label, time.Now().UnixNano())
		if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
			t.Fatalf("ensure tenant: %v", err)
		}
		return owner, tempmailDay(now)
	}

	create := func(t *testing.T, owner, day, address string, limit int, key string) (domain.CreateMailboxResult, error) {
		t.Helper()
		return store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:           mailboxFor(owner, address, now),
			Source:            domain.EntitlementSubscription,
			Day:               day,
			SubscriptionLimit: limit,
			IdempotencyKey:    key,
			NowMs:             now,
		})
	}

	t.Run("the paid source is usable and charges its own daily allowance", func(t *testing.T) {
		owner, day := seed(t, "usable")

		// The core assertion: a subscription create must succeed at all. On the pre-T57
		// PostgreSQL this returned ErrInvalidInput ("unknown entitlement source") and the
		// paid tier could not exist.
		const allowance = 3
		for i := range allowance {
			result, err := create(t, owner, day,
				fmt.Sprintf("paid%d-%d@temp.example", i, time.Now().UnixNano()), allowance,
				fmt.Sprintf("paid-usable-%d", i))
			if err != nil {
				t.Fatalf("paid create %d of %d allowed: %v (the subscription source must be accepted and usable)", i+1, allowance, err)
			}
			if !result.Created {
				t.Fatalf("paid create %d reported Created=false", i+1)
			}
		}

		// Usable *and* capped: the allowance is a limit, not a description, so the create
		// past it is refused. Asserting only the successes would pass for the pre-T57 SQLite
		// backend, where this source was unlimited.
		_, err := create(t, owner, day, fmt.Sprintf("paidx-%d@temp.example", time.Now().UnixNano()), allowance, "paid-usable-over")
		if !errors.Is(err, ports.ErrExhausted) {
			t.Fatalf("paid create past the allowance: err = %v, want ErrExhausted", err)
		}
	})

	t.Run("a zero allowance refuses instead of granting an unlimited supply", func(t *testing.T) {
		owner, day := seed(t, "zero")

		// The pre-T57 SQLite behaviour was "no case, return 0" — i.e. unlimited. A zero
		// allowance must mean *no* allowance, so this asserts the refusal explicitly rather
		// than relying on the absence of an error.
		_, err := create(t, owner, day, fmt.Sprintf("paidz-%d@temp.example", time.Now().UnixNano()), 0, "paid-zero-1")
		if !errors.Is(err, ports.ErrExhausted) {
			t.Fatalf("paid create with a zero allowance: err = %v, want ErrExhausted", err)
		}
	})

	t.Run("the allowance is consumed per day and the day boundary is the caller's day", func(t *testing.T) {
		owner, day := seed(t, "day")

		if _, err := create(t, owner, day, fmt.Sprintf("paidd1-%d@temp.example", time.Now().UnixNano()), 1, "paid-day-1"); err != nil {
			t.Fatalf("first paid create: %v", err)
		}
		// Same day, allowance spent: refused.
		if _, err := create(t, owner, day, fmt.Sprintf("paidd2-%d@temp.example", time.Now().UnixNano()), 1, "paid-day-2"); !errors.Is(err, ports.ErrExhausted) {
			t.Fatalf("second paid create on the spent day: err = %v, want ErrExhausted", err)
		}
		// A different day is a different allowance.
		nextDay := time.UnixMilli(now).UTC().AddDate(0, 0, 1).Format("2006-01-02")
		if _, err := create(t, owner, nextDay, fmt.Sprintf("paidd3-%d@temp.example", time.Now().UnixNano()), 1, "paid-day-3"); err != nil {
			t.Fatalf("paid create on the next day: %v (the daily allowance must reset)", err)
		}
	})

	t.Run("a replayed idempotency key does not consume the allowance twice", func(t *testing.T) {
		owner, day := seed(t, "idem")
		address := fmt.Sprintf("paidi-%d@temp.example", time.Now().UnixNano())

		first, err := create(t, owner, day, address, 1, "paid-idem-1")
		if err != nil {
			t.Fatalf("first paid create: %v", err)
		}
		replay, err := create(t, owner, day, fmt.Sprintf("paidi2-%d@temp.example", time.Now().UnixNano()), 1, "paid-idem-1")
		if err != nil {
			// A replay keyed on the same request must return the original result, never a
			// second charge. Refusing here would mean the retry path lost the original.
			t.Fatalf("replayed paid create: %v", err)
		}
		if replay.Created {
			t.Error("a replayed idempotency key reported Created=true")
		}
		if replay.Mailbox.ID != first.Mailbox.ID {
			t.Errorf("replay returned mailbox %d, want the original %d", replay.Mailbox.ID, first.Mailbox.ID)
		}
	})

	t.Run("the paid ledger records real units, per source", func(t *testing.T) {
		owner, day := seed(t, "ledger")

		if _, err := create(t, owner, day, fmt.Sprintf("paidl-%d@temp.example", time.Now().UnixNano()), 5, "paid-ledger-1"); err != nil {
			t.Fatalf("paid create: %v", err)
		}
		ledger, err := store.QuotaLedger(ctx, owner, day)
		if err != nil {
			t.Fatalf("quota ledger: %v", err)
		}

		// The paid source must appear as a real consumption. Before T57 the ledger writer
		// recorded units=0 for every non-free source, so the paid tier would have been
		// invisible in exactly the report an operator would consult to see paid usage.
		var found bool
		for _, row := range ledger {
			if row.Source != domain.EntitlementSubscription {
				continue
			}
			found = true
			if !row.Charged {
				t.Error("the paid ledger row is recorded as an observation, not a charge")
			}
			if row.Used != 1 {
				t.Errorf("paid ledger units = %d after one create, want 1", row.Used)
			}
		}
		if !found {
			t.Errorf("no %s row in the ledger (%d rows): the paid source is invisible", domain.EntitlementSubscription, len(ledger))
		}
	})

	t.Run("the paid and free allowances are separate counters", func(t *testing.T) {
		owner, day := seed(t, "separate")

		// Spend the free allowance.
		if _, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:   mailboxFor(owner, fmt.Sprintf("paidf-%d@temp.example", time.Now().UnixNano()), now),
			Source:    domain.EntitlementFreeDaily,
			Day:       day,
			FreeLimit: 1,
			NowMs:     now,
		}); err != nil {
			t.Fatalf("free create: %v", err)
		}

		// §11.7 requires the sources to stay separate, so a spent free allowance must not
		// block the paid one — and the paid create must not be counted against the free
		// counter, or the free tier would appear used when it was not.
		if _, err := create(t, owner, day, fmt.Sprintf("paidp-%d@temp.example", time.Now().UnixNano()), 10, "paid-sep-1"); err != nil {
			t.Fatalf("paid create after the free allowance was spent: %v (the sources must not share a counter)", err)
		}

		ledger, err := store.QuotaLedger(ctx, owner, day)
		if err != nil {
			t.Fatalf("quota ledger: %v", err)
		}
		for _, row := range ledger {
			if row.Source == domain.EntitlementFreeDaily && row.Used != 1 {
				t.Errorf("free ledger used = %d, want 1: the paid create leaked into the free counter", row.Used)
			}
		}
	})
}
