package gatewayv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"nexusmail/internal/control/internalapi"
	"nexusmail/internal/domain"
)

// ControlEntitlementResolver reads an account's entitlement from the control plane (§13.5, T57).
//
// It is the producer `SubscriptionActive` never had: without it, a mailbox creation funded by a
// subscription was refused with 403 no matter how live the user's subscription was, because the
// gateway had no way to learn the paid state at all.
//
// Two properties shape the implementation:
//
//   - The gateway never reads the control plane's database. The transaction ledger and the plan
//     versions are Control's to interpret, and a second reader would become a second authority —
//     the same reasoning that keeps the free-quota ledger in the gateway.
//   - The answer is cached briefly, because a mailbox create is a user-facing request and a
//     network round trip per create would add a failure mode to the hot path. The cache is bounded
//     by both a TTL and a size, so a deployment with many accounts cannot grow it without limit,
//     and a stale entry can outlive a revocation by at most the TTL — which is why the TTL is
//     seconds rather than minutes.
type ControlEntitlementResolver struct {
	endpoint string
	auth     *internalapi.Authenticator
	client   *http.Client
	ttl      time.Duration
	now      func() time.Time

	mu    sync.Mutex
	cache map[string]cachedEntitlement
	// maxEntries bounds the cache. It is a constant rather than configuration because the only
	// tradeoff is memory against request rate, and a deployment that needs a different value needs
	// a different caching design, not a different number.
	maxEntries int
}

type cachedEntitlement struct {
	snapshot  domain.EntitlementSnapshot
	expiresAt time.Time
}

// ResolverConfig configures the resolver.
type ResolverConfig struct {
	// BaseURL is the control plane's base, e.g. "https://control.internal:8443".
	BaseURL string
	// TTL bounds how stale a cached entitlement may be. Required and short: a revoked or expired
	// subscription must stop authorizing paid creations promptly, and this value is the worst-case
	// delay, so a long TTL silently becomes a long grace period nobody approved.
	TTL time.Duration
	// Timeout bounds one lookup. A control-plane stall must not hold a user's create open
	// indefinitely; failing the lookup fails the paid create, which is the safe direction.
	Timeout time.Duration
}

// NewControlEntitlementResolver builds the resolver.
func NewControlEntitlementResolver(cfg ResolverConfig, auth *internalapi.Authenticator, client *http.Client, now func() time.Time) (*ControlEntitlementResolver, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("entitlement resolver requires a control-plane base URL")
	}
	if _, err := url.Parse(cfg.BaseURL); err != nil {
		return nil, fmt.Errorf("entitlement resolver base URL: %w", err)
	}
	if auth == nil {
		return nil, errors.New("entitlement resolver requires the internal authenticator")
	}
	if cfg.TTL <= 0 {
		return nil, errors.New("entitlement resolver requires a positive cache TTL")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	if client == nil {
		client = &http.Client{Timeout: cfg.Timeout}
	}
	if now == nil {
		now = time.Now
	}
	return &ControlEntitlementResolver{
		endpoint:   strings.TrimRight(cfg.BaseURL, "/") + "/internal/v1/users/",
		auth:       auth,
		client:     client,
		ttl:        cfg.TTL,
		now:        now,
		cache:      make(map[string]cachedEntitlement),
		maxEntries: 4096,
	}, nil
}

// Entitlement returns the owner's snapshot, from cache when fresh.
//
// A cache miss that cannot be satisfied is an error, never a default: answering "no subscription"
// for an account whose state is unknown would take away a paid user's access during a control-plane
// blip, and answering "active" would hand out paid resources on a guess. Failing the request lets the
// client retry, which is the only answer that is honest about what is known.
func (r *ControlEntitlementResolver) Entitlement(ctx context.Context, ownerID string, nowMs int64) (domain.EntitlementSnapshot, error) {
	if snapshot, ok := r.cached(ownerID); ok {
		return snapshot, nil
	}
	fetched, err := r.fetch(ctx, ownerID)
	if err != nil {
		return domain.EntitlementSnapshot{}, err
	}
	r.store(ownerID, fetched)
	return fetched, nil
}

// cached returns a fresh entry if one exists.
func (r *ControlEntitlementResolver) cached(ownerID string) (domain.EntitlementSnapshot, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.cache[ownerID]
	if !ok {
		return domain.EntitlementSnapshot{}, false
	}
	if !r.now().Before(entry.expiresAt) {
		// Evict on read rather than sweeping: an expired entry is only interesting if someone asks
		// for it, and a background sweep would be a goroutine to own for no benefit.
		delete(r.cache, ownerID)
		return domain.EntitlementSnapshot{}, false
	}
	return entry.snapshot, true
}

// store records an entry, dropping expired ones when the cache is full.
func (r *ControlEntitlementResolver) store(ownerID string, snapshot domain.EntitlementSnapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.cache) >= r.maxEntries {
		now := r.now()
		for key, entry := range r.cache {
			if !now.Before(entry.expiresAt) {
				delete(r.cache, key)
			}
		}
		if len(r.cache) >= r.maxEntries {
			// Still full of live entries: the cache is genuinely saturated, so the oldest answer is
			// dropped. Losing a cache entry costs a lookup; refusing to cache would cost one per
			// request, which is the worse failure at this point.
			var oldestKey string
			var oldest time.Time
			for key, entry := range r.cache {
				if oldestKey == "" || entry.expiresAt.Before(oldest) {
					oldestKey, oldest = key, entry.expiresAt
				}
			}
			delete(r.cache, oldestKey)
		}
	}
	r.cache[ownerID] = cachedEntitlement{snapshot: snapshot, expiresAt: r.now().Add(r.ttl)}
}

// entitlementResponse mirrors the control plane's internal payload. Only the fields a data-plane
// decision needs are decoded: an unknown field is ignored rather than required, so Control can add
// to its response without breaking the gateway.
type entitlementResponse struct {
	UserID string `json:"user_id"`
	Plan   struct {
		VersionID string `json:"version_id"`
	} `json:"plan"`
	FreeDaily struct {
		Day       string `json:"day"`
		Used      int    `json:"used"`
		Limit     int    `json:"limit"`
		ResetAtMs int64  `json:"reset_at_ms"`
	} `json:"free_daily"`
	Subscription struct {
		Status      string `json:"status"`
		PaidUntilMs int64  `json:"paid_until_ms"`
		PlanVersion string `json:"plan_version"`
		ExpiresAtMs int64  `json:"expires_at_ms"`
	} `json:"subscription"`
}

// ErrEntitlementUnavailable is a lookup the control plane could not answer for now: it was
// unreachable, timed out, or answered 429 or 5xx. It says nothing about the account, unlike a
// refusal (an unknown or deleted account, a bad credential), which stays an error.
var ErrEntitlementUnavailable = errors.New("the control plane could not be asked for the entitlement")

// fetch performs one authenticated lookup.
func (r *ControlEntitlementResolver) fetch(ctx context.Context, ownerID string) (domain.EntitlementSnapshot, error) {
	credential, err := r.auth.Issue("gateway", []string{internalapi.ScopeEntitlementRead}, time.Minute, "")
	if err != nil {
		return domain.EntitlementSnapshot{}, fmt.Errorf("issue internal credential: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		r.endpoint+url.PathEscape(ownerID)+"/entitlement", nil)
	if err != nil {
		return domain.EntitlementSnapshot{}, err
	}
	req.Header.Set(internalapi.HeaderName, credential)
	req.Header.Set("Accept", "application/json")

	resp, err := r.client.Do(req)
	if err != nil {
		return domain.EntitlementSnapshot{}, fmt.Errorf("%w: control entitlement lookup: %w", ErrEntitlementUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		// The body is read and discarded rather than logged: it is an internal error envelope, and a
		// 4xx here is a credential problem the caller cannot act on per request. The status is enough
		// to diagnose from metrics, and logging bodies on a hot path is how secrets reach log stores.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return domain.EntitlementSnapshot{}, fmt.Errorf("%w: control entitlement lookup returned %d", ErrEntitlementUnavailable, resp.StatusCode)
		}
		return domain.EntitlementSnapshot{}, fmt.Errorf("control entitlement lookup returned %d", resp.StatusCode)
	}
	var payload entitlementResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&payload); err != nil {
		return domain.EntitlementSnapshot{}, fmt.Errorf("decode control entitlement: %w", err)
	}
	if payload.UserID != "" && payload.UserID != ownerID {
		// A response about a different account is refused rather than used: accepting it would let a
		// routing or caching mistake on the control side authorize the wrong owner here.
		return domain.EntitlementSnapshot{}, errors.New("control entitlement response names another account")
	}
	return snapshotFromResponse(payload, ownerID), nil
}

// snapshotFromResponse maps the control response onto the gateway's principal snapshot.
//
// The paid state is derived from the subscription status rather than from the expiry: §11.5 has
// several states, and only `active` and `grace` grant paid allocation. Comparing an expiry date
// here would treat a billing-retry account with no live grace period as paid, which is exactly the
// "不能无限授信" case the control plane's own predicate refuses.
func snapshotFromResponse(payload entitlementResponse, ownerID string) domain.EntitlementSnapshot {
	status := strings.ToLower(strings.TrimSpace(payload.Subscription.Status))
	active := status == "active" || status == "grace"
	snapshot := domain.EntitlementSnapshot{
		Day:                payload.FreeDaily.Day,
		FreeUsed:           payload.FreeDaily.Used,
		FreeLimit:          payload.FreeDaily.Limit,
		SubscriptionActive: active,
		PlanVersionID:      payload.Plan.VersionID,
	}
	if active {
		snapshot.SubscriptionPaidUntilMs = payload.Subscription.PaidUntilMs
	}
	if !active && status != "" {
		// A non-granting state is worth a line, because the user's experience (a 403 on a paid
		// action) is otherwise indistinguishable from a wiring failure.
		slog.Info("entitlement resolved without paid allocation",
			"owner", ownerID, "subscription_status", status)
	}
	return snapshot
}
