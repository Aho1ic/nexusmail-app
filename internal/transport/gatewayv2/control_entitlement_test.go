package gatewayv2

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/control/internalapi"
)

var resolverTestKey = []byte("gateway-resolver-test-key-at-least-32b")

func testResolver(t *testing.T, baseURL string, ttl time.Duration, now func() time.Time) *ControlEntitlementResolver {
	t.Helper()
	auth, err := internalapi.NewAuthenticator(resolverTestKey, "gateway", now)
	if err != nil {
		t.Fatalf("authenticator: %v", err)
	}
	resolver, err := NewControlEntitlementResolver(ResolverConfig{
		BaseURL: baseURL, TTL: ttl, Timeout: 2 * time.Second,
	}, auth, nil, now)
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}
	return resolver
}

// TestResolverMapsOnlyGrantingStatusesToActive pins §11.5's rule at the gateway side.
//
// The paid state has several values and only `active` and `grace` grant allocation. A resolver that
// treated any non-empty status as active would keep serving a billing-retry account with no live
// grace period, which is the "不能无限授信" case the control plane refuses — and the gateway would
// be undoing that refusal.
func TestResolverMapsOnlyGrantingStatusesToActive(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cases := map[string]bool{
		"active":               true,
		"grace":                true,
		"billing_retry":        false,
		"expired":              false,
		"revoked":              false,
		"verification_pending": false,
		"free":                 false,
	}
	for status, wantActive := range cases {
		t.Run(status, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(internalapi.HeaderName) == "" {
					t.Error("the resolver called the control plane with no internal credential")
				}
				_, _ = w.Write([]byte(`{"user_id":"user-1","plan":{"version_id":"v1"},` +
					`"subscription":{"status":"` + status + `","plan_version":"v1"}}`))
			}))
			defer server.Close()

			resolver := testResolver(t, server.URL, time.Minute, func() time.Time { return now })
			snapshot, err := resolver.Entitlement(context.Background(), "user-1", now.UnixMilli())
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if snapshot.SubscriptionActive != wantActive {
				t.Errorf("status %q -> SubscriptionActive = %v, want %v", status, snapshot.SubscriptionActive, wantActive)
			}
		})
	}
}

// 2026-12-01 R37: the resolver carries Control's paid-until for a granting status, so the create path can refuse a
// paid mailbox once it passes even while the status is cached; a non-granting status carries none.
func TestResolverCarriesThePaidUntilOfAGrantingStatus(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for status, want := range map[string]int64{"grace": 1_700_000_900_000, "expired": 0} {
		t.Run(status, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"user_id":"user-1","plan":{"version_id":"v1"},` +
					`"subscription":{"status":"` + status + `","paid_until_ms":1700000900000}}`))
			}))
			defer server.Close()
			resolver := testResolver(t, server.URL, time.Minute, func() time.Time { return now })
			snapshot, err := resolver.Entitlement(context.Background(), "user-1", now.UnixMilli())
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if snapshot.SubscriptionPaidUntilMs != want {
				t.Errorf("paid until = %d, want %d", snapshot.SubscriptionPaidUntilMs, want)
			}
		})
	}
}

// TestResolverCachesWithinItsTTLAndRefreshesAfter pins the cache bound, which is also the worst-case
// revocation delay: a subscription cancelled at the control plane must stop authorizing paid
// creations within the TTL, so a cache that never expired would be an unapproved grace period.
func TestResolverCachesWithinItsTTLAndRefreshesAfter(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"user_id":"user-1","subscription":{"status":"active"}}`))
	}))
	defer server.Close()

	current := now
	resolver := testResolver(t, server.URL, 30*time.Second, func() time.Time { return current })
	ctx := context.Background()

	for range 3 {
		if _, err := resolver.Entitlement(ctx, "user-1", current.UnixMilli()); err != nil {
			t.Fatalf("resolve: %v", err)
		}
	}
	if calls != 1 {
		t.Errorf("control plane called %d times inside the TTL, want 1 (the cache is not holding)", calls)
	}

	// Past the TTL the answer must be re-fetched: this is the only thing that bounds how long a
	// revoked subscription keeps authorizing.
	current = current.Add(31 * time.Second)
	if _, err := resolver.Entitlement(ctx, "user-1", current.UnixMilli()); err != nil {
		t.Fatalf("resolve after TTL: %v", err)
	}
	if calls != 2 {
		t.Errorf("control plane called %d times after the TTL expired, want 2 (a stale entitlement was reused)", calls)
	}
}

// TestResolverFailsClosedWhenTheControlPlaneIsUnavailable is the case that decides whether a paid
// user keeps working or is silently downgraded.
//
// The resolver must return an error rather than a default. Answering "no subscription" would take
// away access the user paid for during a control-plane blip, and the client would have no signal
// that the cause was temporary; answering "active" would hand out paid resources on a guess.
func TestResolverFailsClosedWhenTheControlPlaneIsUnavailable(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	resolver := testResolver(t, server.URL, time.Minute, func() time.Time { return now })
	snapshot, err := resolver.Entitlement(context.Background(), "user-1", now.UnixMilli())
	if err == nil {
		t.Fatalf("an unavailable control plane returned a snapshot (%+v) instead of an error", snapshot)
	}
	if snapshot.SubscriptionActive {
		t.Error("an unavailable control plane produced an active subscription")
	}
}

// TestResolverRefusesAResponseAboutAnotherAccount proves a routing or caching mistake on the control
// side cannot authorize the wrong owner here.
func TestResolverRefusesAResponseAboutAnotherAccount(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"user_id":"someone-else","subscription":{"status":"active"}}`))
	}))
	defer server.Close()

	resolver := testResolver(t, server.URL, time.Minute, func() time.Time { return now })
	if _, err := resolver.Entitlement(context.Background(), "user-1", now.UnixMilli()); err == nil {
		t.Fatal("a response naming another account was accepted")
	}
}

// TestNewControlEntitlementResolverRejectsIncompleteConfig refuses the configurations whose failure
// mode is silent: no TTL would mean an unbounded grace period, and no base URL would mean a lookup
// against the wrong host.
func TestNewControlEntitlementResolverRejectsIncompleteConfig(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	auth, err := internalapi.NewAuthenticator(resolverTestKey, "gateway", func() time.Time { return now })
	if err != nil {
		t.Fatalf("authenticator: %v", err)
	}
	cases := map[string]ResolverConfig{
		"no base url": {TTL: time.Minute},
		"no ttl":      {BaseURL: "http://control.invalid"},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NewControlEntitlementResolver(cfg, auth, nil, func() time.Time { return now }); err == nil {
				t.Error("an incomplete resolver configuration was accepted")
			}
		})
	}
	if _, err := NewControlEntitlementResolver(ResolverConfig{BaseURL: "http://x.invalid", TTL: time.Minute}, nil, nil, nil); err == nil {
		t.Error("a resolver with no authenticator was accepted")
	}
	_ = strings.TrimSpace
}

// TestResolverSaysWhenTheControlPlaneCouldNotBeAsked: an outage (5xx, 429, no answer) is
// ErrEntitlementUnavailable, so the gateway can keep reads going; a refusal about the account is not.
func TestResolverSaysWhenTheControlPlaneCouldNotBeAsked(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for status, unavailable := range map[int]bool{500: true, 503: true, 429: true, 404: false, 403: false, 410: false} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
		}))
		resolver := testResolver(t, server.URL, time.Minute, func() time.Time { return now })
		_, err := resolver.Entitlement(context.Background(), "user-1", now.UnixMilli())
		server.Close()
		if err == nil || errors.Is(err, ErrEntitlementUnavailable) != unavailable {
			t.Errorf("status %d: err = %v, unavailable want %v", status, err, unavailable)
		}
	}
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()
	resolver := testResolver(t, closed.URL, time.Minute, func() time.Time { return now })
	if _, err := resolver.Entitlement(context.Background(), "user-1", now.UnixMilli()); !errors.Is(err, ErrEntitlementUnavailable) {
		t.Errorf("unreachable: err = %v", err)
	}
}
