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
		mailbox := mailboxFor(owner, address, now)
		mailbox.EntitlementSource = string(domain.EntitlementSubscription)
		return store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:           mailbox,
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
			// R96: the paid counter is the source's, not the free allowance's. No free create happened today.
			if result.QuotaUsed != i+1 || result.FreeUsed != 0 {
				t.Fatalf("paid create %d: quota used = %d, free used = %d, want %d and 0", i+1, result.QuotaUsed, result.FreeUsed, i+1)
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

	// 2026-12-01 R53: each creation is one unit in the ledger. The writer recorded the day's counter after the
	// increment, so three creations summed to 1+2+3 = 6.
	t.Run("the ledger counts each creation once", func(t *testing.T) {
		owner, day := seed(t, "ledger-sum")
		const allowance = 3
		for i := range allowance {
			if _, err := create(t, owner, day, fmt.Sprintf("paids%d-%d@temp.example", i, time.Now().UnixNano()), allowance,
				fmt.Sprintf("paid-sum-%d", i)); err != nil {
				t.Fatalf("paid create %d: %v", i+1, err)
			}
		}
		ledger, err := store.QuotaLedger(ctx, owner, day)
		if err != nil {
			t.Fatalf("quota ledger: %v", err)
		}
		for _, row := range ledger {
			if row.Source == domain.EntitlementSubscription && row.Used != allowance {
				t.Fatalf("paid ledger = %d after %d creations, want %d", row.Used, allowance, allowance)
			}
		}
	})

	// 2026-12-01 R52: a key already used answers only a request with the same terms. Reused for another source or
	// domain it is a conflict, not the earlier mailbox, and it consumes nothing.
	t.Run("a key reused with other terms is a conflict", func(t *testing.T) {
		owner, day := seed(t, "reuse")
		first, err := create(t, owner, day, fmt.Sprintf("paidr-%d@temp.example", time.Now().UnixNano()), 5, "paid-reuse-1")
		if err != nil {
			t.Fatalf("first paid create: %v", err)
		}
		free := domain.CreateMailboxRequest{
			Mailbox: mailboxFor(owner, fmt.Sprintf("paidr2-%d@temp.example", time.Now().UnixNano()), now),
			Source:  domain.EntitlementFreeDaily, Day: day, FreeLimit: 1, IdempotencyKey: "paid-reuse-1", NowMs: now,
		}
		if _, err := store.CreateMailboxWithEntitlement(ctx, free); !errors.Is(err, ports.ErrConflict) {
			t.Fatalf("the key reused for the free source: err = %v, want ErrConflict", err)
		}
		other := domain.CreateMailboxRequest{
			Mailbox: mailboxFor(owner, fmt.Sprintf("paidr3-%d@temp.example", time.Now().UnixNano()), now),
			Source:  domain.EntitlementSubscription, Day: day, SubscriptionLimit: 5, IdempotencyKey: "paid-reuse-1", NowMs: now,
		}
		other.Mailbox.DomainID = first.Mailbox.DomainID + 1
		if _, err := store.CreateMailboxWithEntitlement(ctx, other); !errors.Is(err, ports.ErrConflict) {
			t.Fatalf("the key reused for another domain: err = %v, want ErrConflict", err)
		}
		ledger, err := store.QuotaLedger(ctx, owner, day)
		if err != nil {
			t.Fatalf("quota ledger: %v", err)
		}
		for _, row := range ledger {
			if row.Used != 1 || row.Source != domain.EntitlementSubscription {
				t.Fatalf("ledger row %+v: a refused reuse consumed something", row)
			}
		}
	})

	// 2026-12-01 R51: a create retried after its mailbox was deleted is answered as gone, not with a second mailbox
	// and a second unit of quota; the record still compares terms, and it goes once it is past the §9.3 window.
	t.Run("a key outlives its mailbox for the idempotency window", func(t *testing.T) {
		owner, day := seed(t, "gone")
		first, err := create(t, owner, day, fmt.Sprintf("paidg-%d@temp.example", time.Now().UnixNano()), 5, "paid-gone-1")
		if err != nil {
			t.Fatalf("first paid create: %v", err)
		}
		if err := store.DeleteTenantMailbox(ctx, owner, first.Mailbox.ID); err != nil {
			t.Fatalf("delete mailbox: %v", err)
		}
		if _, err := create(t, owner, day, fmt.Sprintf("paidg2-%d@temp.example", time.Now().UnixNano()), 5, "paid-gone-1"); !errors.Is(err, ports.ErrGone) {
			t.Fatalf("the retry after the mailbox went: err = %v, want ErrGone", err)
		}
		if _, err := store.LookupIdempotentMailbox(ctx, owner, "paid-gone-1"); !errors.Is(err, ports.ErrGone) {
			t.Fatalf("lookup of the key: err = %v, want ErrGone", err)
		}
		free := domain.CreateMailboxRequest{
			Mailbox: mailboxFor(owner, fmt.Sprintf("paidg3-%d@temp.example", time.Now().UnixNano()), now),
			Source:  domain.EntitlementFreeDaily, Day: day, FreeLimit: 1, IdempotencyKey: "paid-gone-1", NowMs: now,
		}
		if _, err := store.CreateMailboxWithEntitlement(ctx, free); !errors.Is(err, ports.ErrConflict) {
			t.Fatalf("the key reused for the free source after the mailbox went: err = %v, want ErrConflict", err)
		}
		ledger, err := store.QuotaLedger(ctx, owner, day)
		if err != nil {
			t.Fatalf("quota ledger: %v", err)
		}
		for _, row := range ledger {
			if row.Used != 1 || row.Source != domain.EntitlementSubscription {
				t.Fatalf("ledger row %+v: a retry after the mailbox went consumed something", row)
			}
		}
		if _, err := store.PurgeExpiredMailboxes(ctx, now+domain.IdempotencyRetentionMs+1, 0, 100); err != nil {
			t.Fatalf("expiry sweep: %v", err)
		}
		if _, err := store.LookupIdempotentMailbox(ctx, owner, "paid-gone-1"); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("lookup past the window: err = %v, want ErrNotFound", err)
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
