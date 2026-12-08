package tempmail

import (
	"context"
	"errors"
	"testing"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

func TestLocalOwnerPrincipalNeedsNoOfficialAccount(t *testing.T) {
	p := LocalOwnerPrincipal(1000)
	if p.OwnerID != LocalOwnerID {
		t.Fatalf("owner = %q, want %q", p.OwnerID, LocalOwnerID)
	}
	if p.Deployment != domain.DeploymentLocal {
		t.Fatalf("deployment = %q, want local", p.Deployment)
	}
	if p.Entitlement.SubscriptionActive {
		t.Error("local owner must not be marked as an official subscriber")
	}
	if err := ValidatePrincipal(p); err != nil {
		t.Fatalf("local owner principal should validate: %v", err)
	}
	// Local owner has node-owner powers but no anonymous outbound.
	if !Allows(p, CapReceive) || !Allows(p, CapOwnerDomainAdmin) || !Allows(p, CapShares) {
		t.Error("local owner should hold receive/domain-admin/shares")
	}
	if Allows(p, CapSend) {
		t.Error("local owner must not hold anonymous send")
	}
	if EnforcesReadLease(p) {
		t.Error("local deployment must not enforce the official 60s read lease")
	}
}

func TestValidatePrincipalRejectsBrokenInvariants(t *testing.T) {
	cases := map[string]domain.GatewayPrincipal{
		"empty owner":     {Deployment: domain.DeploymentLocal, ServerTimeMs: 1},
		"unknown deploy":  {OwnerID: "o", Deployment: "mystery", ServerTimeMs: 1},
		"zero time":       {OwnerID: "o", Deployment: domain.DeploymentLocal},
		"official no day": {OwnerID: "o", Deployment: domain.DeploymentOfficial, ServerTimeMs: 1},
	}
	for name, p := range cases {
		t.Run(name, func(t *testing.T) {
			if err := ValidatePrincipal(p); !errors.Is(err, ports.ErrInvalidInput) {
				t.Errorf("expected invalid input, got %v", err)
			}
		})
	}
}

func TestRequirePrincipalRejectsNil(t *testing.T) {
	if _, err := RequirePrincipal(nil); !errors.Is(err, ports.ErrInvalidInput) {
		t.Fatalf("nil principal must be rejected, got %v", err)
	}
	valid := LocalOwnerPrincipal(5)
	got, err := RequirePrincipal(&valid)
	if err != nil {
		t.Fatalf("valid principal rejected: %v", err)
	}
	if got.OwnerID != LocalOwnerID {
		t.Errorf("owner = %q", got.OwnerID)
	}
}

func TestOfficialFreePrincipalCapabilityGating(t *testing.T) {
	official := domain.GatewayPrincipal{
		OwnerID:    "apple-user",
		Deployment: domain.DeploymentOfficial,
		Capabilities: domain.GatewayCapabilities{
			Receive: true, Send: false, Extend: false, RawExport: true, Shares: false,
		},
		Entitlement:   domain.EntitlementSnapshot{Day: "2026-10-10", FreeUsed: 0, FreeLimit: 1},
		PolicyVersion: "free_daily_v1",
		ServerTimeMs:  1000,
	}
	if err := ValidatePrincipal(official); err != nil {
		t.Fatalf("official principal should validate: %v", err)
	}
	if Allows(official, CapExtend) {
		t.Error("official free must not be allowed to extend")
	}
	if Allows(official, CapSend) {
		t.Error("official free must not be allowed to send")
	}
	if Allows(official, CapOwnerDomainAdmin) {
		t.Error("official free must not hold owner domain admin")
	}
	if !EnforcesReadLease(official) {
		t.Error("official deployment must enforce the 60s read lease")
	}
}

func TestLocalResolverReturnsLocalOwner(t *testing.T) {
	resolver := LocalPrincipalResolver{}
	p, err := resolver.ResolvePrincipal(context.Background(), "whatever", 42)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if p.OwnerID != LocalOwnerID || p.ServerTimeMs != 42 {
		t.Errorf("unexpected principal %+v", p)
	}
}

type stubResolver struct {
	principal domain.GatewayPrincipal
	err       error
}

func (s stubResolver) ResolvePrincipal(context.Context, string, int64) (domain.GatewayPrincipal, error) {
	return s.principal, s.err
}

func TestServiceCurrentPrincipalDefaultsToLocalOwner(t *testing.T) {
	svc := NewService(nil, nil, nil, ServiceConfig{})
	p, err := svc.CurrentPrincipal(context.Background(), "ignored", 100)
	if err != nil {
		t.Fatalf("current principal: %v", err)
	}
	if p.OwnerID != LocalOwnerID {
		t.Errorf("owner = %q, want local owner", p.OwnerID)
	}

	// An injected resolver that returns an invalid principal is rejected, so a
	// public resource cannot be served against a broken owner.
	svc.SetPrincipalResolver(stubResolver{principal: domain.GatewayPrincipal{Deployment: domain.DeploymentLocal, ServerTimeMs: 1}})
	if _, err := svc.CurrentPrincipal(context.Background(), "x", 100); !errors.Is(err, ports.ErrInvalidInput) {
		t.Errorf("invalid resolved principal should be rejected, got %v", err)
	}
}

// 2026-12-01 R37: a cached active status stops funding a paid mailbox at the paid-until Control stated, and a
// snapshot without one is decided by the status alone.
func TestSubscriptionGrantsOnlyUntilItsDeadline(t *testing.T) {
	live := domain.EntitlementSnapshot{SubscriptionActive: true, SubscriptionPaidUntilMs: 1_000}
	if !SubscriptionGrantsAt(live, 999) || SubscriptionGrantsAt(live, 1_000) {
		t.Error("the deadline is not applied at the request's time")
	}
	if !SubscriptionGrantsAt(domain.EntitlementSnapshot{SubscriptionActive: true}, 1<<50) {
		t.Error("a snapshot with no stated deadline was refused")
	}
	if SubscriptionGrantsAt(domain.EntitlementSnapshot{SubscriptionPaidUntilMs: 1_000}, 1) {
		t.Error("an inactive subscription granted")
	}
}
