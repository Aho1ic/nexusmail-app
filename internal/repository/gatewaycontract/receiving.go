package gatewaycontract

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// RunReceivingLimit exercises §9.1's one receiving mailbox per official account on any backend.
//
// The paid tier allows ten creations a day; without this check all ten could be receiving at
// once. The count runs in the create's own transaction, so neither a second request nor many
// concurrent ones can get past it, and a refused create consumes nothing.
func RunReceivingLimit(t *testing.T, store ports.GatewayTenantStore) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()

	seed := func(t *testing.T, label string) string {
		t.Helper()
		owner := fmt.Sprintf("receiving-%s-%d", label, time.Now().UnixNano())
		if err := store.EnsureTenant(ctx, owner, "official", now); err != nil {
			t.Fatalf("ensure tenant: %v", err)
		}
		return owner
	}
	create := func(owner, address string, at int64) (domain.CreateMailboxResult, error) {
		mailbox := mailboxFor(owner, address, at)
		mailbox.EntitlementSource = string(domain.EntitlementSubscription)
		return store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
			Mailbox:           mailbox,
			Source:            domain.EntitlementSubscription,
			Day:               tempmailDay(now),
			SubscriptionLimit: 10,
			NowMs:             at,
			MaxReceiving:      1,
		})
	}

	t.Run("a second create while one is receiving is refused and consumes nothing", func(t *testing.T) {
		owner := seed(t, "second")
		if _, err := create(owner, owner+"-1@temp.example", now); err != nil {
			t.Fatalf("first create: %v", err)
		}
		_, err := create(owner, owner+"-2@temp.example", now+1000)
		if !errors.Is(err, ports.ErrActiveMailboxExists) || !errors.Is(err, ports.ErrConflict) {
			t.Fatalf("second create: err = %v, want ErrActiveMailboxExists (a 409)", err)
		}
		// Once the first one's window has ended, a create goes through and is the day's second unit.
		later := now + 31*60*1000
		result, err := create(owner, owner+"-3@temp.example", later)
		if err != nil {
			t.Fatalf("create after the window: %v", err)
		}
		if result.QuotaUsed != 2 {
			t.Errorf("quota used = %d, want 2: the refused create was charged", result.QuotaUsed)
		}
	})

	t.Run("concurrent creates leave exactly one receiving mailbox", func(t *testing.T) {
		owner := seed(t, "concurrent")
		const attempts = 8
		var wg sync.WaitGroup
		var mu sync.Mutex
		created, refused := 0, 0
		for i := 0; i < attempts; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, err := create(owner, fmt.Sprintf("%s-c%d@temp.example", owner, i), now)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					created++
				case errors.Is(err, ports.ErrActiveMailboxExists):
					refused++
				default:
					t.Errorf("attempt %d: %v", i, err)
				}
			}(i)
		}
		wg.Wait()
		if created != 1 || refused != attempts-1 {
			t.Fatalf("created %d, refused %d; want 1 and %d", created, refused, attempts-1)
		}
	})

	t.Run("without a limit the store does not count", func(t *testing.T) {
		owner := seed(t, "unlimited")
		for i := 0; i < 2; i++ {
			mailbox := mailboxFor(owner, fmt.Sprintf("%s-u%d@temp.example", owner, i), now)
			if _, err := store.CreateMailboxWithEntitlement(ctx, domain.CreateMailboxRequest{
				Mailbox: mailbox, Source: domain.EntitlementSubscription, Day: tempmailDay(now),
				SubscriptionLimit: 10, NowMs: now,
			}); err != nil {
				t.Fatalf("create %d: %v", i, err)
			}
		}
	})
}
