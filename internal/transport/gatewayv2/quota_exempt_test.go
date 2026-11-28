package gatewayv2

import (
	"testing"

	"nexusmail/internal/domain"
	"nexusmail/internal/service/tempmail"
)

// TestQuotaExemptOwnerGetsTheExemptAllowance pins that only a listed owner is lifted, both for the create and
// for the free_limit a quota response reports.
func TestQuotaExemptOwnerGetsTheExemptAllowance(t *testing.T) {
	rt := &Router{deps: RouterDeps{QuotaExemptOwners: map[string]bool{"usr_tester": true}}}
	tester := domain.GatewayPrincipal{OwnerID: "usr_tester", Entitlement: domain.EntitlementSnapshot{FreeLimit: 1}}
	other := domain.GatewayPrincipal{OwnerID: "usr_other", Entitlement: domain.EntitlementSnapshot{FreeLimit: 1}}

	if got := rt.freeDailyLimit(tester.OwnerID); got != tempmail.ExemptFreeDailyLimit {
		t.Errorf("exempt create limit = %d, want %d", got, tempmail.ExemptFreeDailyLimit)
	}
	if got := rt.freeDailyLimit(other.OwnerID); got != 0 {
		t.Errorf("ordinary create limit = %d, want 0 (the service default)", got)
	}
	if got := rt.reportedFreeLimit(tester); got != tempmail.ExemptFreeDailyLimit {
		t.Errorf("exempt reported limit = %d", got)
	}
	if got := rt.reportedFreeLimit(other); got != 1 {
		t.Errorf("ordinary reported limit = %d, want the entitlement's 1", got)
	}

	nobody := &Router{}
	if nobody.freeDailyLimit("usr_tester") != 0 {
		t.Error("an unset allowlist must exempt nobody")
	}
}
