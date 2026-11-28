package gatewayv2

import (
	"context"
	"testing"
	"time"

	"nexusmail/internal/domain"
)

// TestOfficialCapabilitiesAreTheConfirmedProductDecision pins the decision recorded in
// officialCapabilities' comment.
//
// The resolver used to hardcode `Capabilities{Receive: true}`, which was the correct *value* but
// stated no reasoning, and Control's internal entitlement response carries a `capabilities` map
// (export / share / outbound) that the resolver never read. The choice this test locks in is that
// the map stays unread: receive and raw_export are on because DEC-05/DEC-07 make receiving the
// free tier's capability and §2.3/§8.2 make a self-only raw download required; send is off
// because DEC-05 fixes the official first release as receive-only; extend is off because DEC-07
// forbids it and DEC-29 keeps paid the same; shares and the owner-admin pair are off because the
// official deployment has neither.
func TestOfficialCapabilitiesAreTheConfirmedProductDecision(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	source, err := NewOfficialPrincipalSource(officialKey, domain.DeploymentOfficial, "free_daily_v1", nil, func() time.Time { return now })
	if err != nil {
		t.Fatalf("build source: %v", err)
	}
	principal, err := source.ResolveForOwner(context.Background(), "user-42", now.UnixMilli())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	caps := principal.Capabilities
	if !caps.Receive {
		t.Error("official account cannot receive; DEC-05/DEC-07 make receiving the free tier's capability")
	}
	if !caps.RawExport {
		t.Error("official account cannot download its own raw message; §2.3 lists this as 必须 for official free")
	}
	if caps.Send {
		t.Error("official account was granted send; DEC-05 fixes the official first release as receive-only")
	}
	if caps.Extend {
		t.Error("official account was granted extend; DEC-07 forbids extension and DEC-29 keeps paid the same")
	}
	if caps.Shares {
		t.Error("official account was granted shares; §2.3 says they are disabled by default on official")
	}
	if caps.OwnerDomainAdmin || caps.OwnerPolicyAdmin {
		t.Error("official account was granted an owner-admin capability; the official deployment has no owner")
	}
}

// TestOfficialCapabilitiesDoNotWidenWithPaidState is the anti-drift half: the capability set is a
// function of the confirmed product decision, never of entitlement state.
//
// If a future change started forwarding Control's capability map, a paid account (or a manual
// grant, or a plan version an administrator edited) would silently gain send/share/export at once
// — none of which any confirmed decision approves. Two owners with opposite paid state must
// therefore resolve to the same capabilities.
func TestOfficialCapabilitiesDoNotWidenWithPaidState(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	free := stubEntitlement{snapshot: domain.EntitlementSnapshot{Day: "2026-10-12", FreeLimit: 1}}
	paid := stubEntitlement{snapshot: domain.EntitlementSnapshot{
		Day: "2026-10-12", FreeLimit: 1, SubscriptionActive: true, PlanVersionID: "paid_v1",
	}}

	freeSource, err := NewOfficialPrincipalSource(officialKey, domain.DeploymentOfficial, "free_daily_v1", free, func() time.Time { return now })
	if err != nil {
		t.Fatalf("build free source: %v", err)
	}
	paidSource, err := NewOfficialPrincipalSource(officialKey, domain.DeploymentOfficial, "free_daily_v1", paid, func() time.Time { return now })
	if err != nil {
		t.Fatalf("build paid source: %v", err)
	}

	freePrincipal, err := freeSource.ResolveForOwner(context.Background(), "user-42", now.UnixMilli())
	if err != nil {
		t.Fatalf("resolve free: %v", err)
	}
	paidPrincipal, err := paidSource.ResolveForOwner(context.Background(), "user-43", now.UnixMilli())
	if err != nil {
		t.Fatalf("resolve paid: %v", err)
	}
	if !paidPrincipal.Entitlement.SubscriptionActive {
		t.Fatal("the paid snapshot was dropped, so this test would prove nothing")
	}
	if freePrincipal.Capabilities != paidPrincipal.Capabilities {
		t.Errorf("paid capabilities %+v differ from free %+v: entitlement state widened the capability set",
			paidPrincipal.Capabilities, freePrincipal.Capabilities)
	}
}
