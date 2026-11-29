package gatewayv2

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/controltoken"
	"nexusmail/internal/domain"
)

// officialSigningKey stands in for Control's private key. The gateway under test only ever holds
// officialKey, its public half, which can verify a token and cannot produce one.
var officialSigningKey = ed25519.NewKeyFromSeed([]byte("official-principal-test-seed-000"))

var officialKey = officialSigningKey.Public().(ed25519.PublicKey)

// TestOfficialPrincipalResolvesTheTokenSubject proves the official data plane can identify a
// real account.
//
// Before this source existed, the only PrincipalSource in the repository resolved every request
// to the embedded local owner, and the official binary mounted no authenticated surface at all
// (V16/V17). So this is the seam that makes "official account" a thing the system can express.
func TestOfficialPrincipalResolvesTheTokenSubject(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	source, err := NewOfficialPrincipalSource(officialKey, domain.DeploymentOfficial, "free_daily_v1", nil, func() time.Time { return now })
	if err != nil {
		t.Fatalf("build source: %v", err)
	}
	token, err := controltoken.Sign(officialSigningKey, "user-42", now, 10*time.Minute)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	owner, err := source.PrincipalForRequest(requestWith(t, "Bearer "+token))
	if err != nil {
		t.Fatalf("resolve owner: %v", err)
	}
	if owner != "user-42" {
		t.Errorf("owner = %q, want user-42", owner)
	}

	principal, err := source.ResolveForOwner(context.Background(), owner, now.UnixMilli())
	if err != nil {
		t.Fatalf("resolve principal: %v", err)
	}
	if principal.OwnerID != "user-42" || principal.Deployment != domain.DeploymentOfficial {
		t.Errorf("principal = %+v, want user-42/official", principal)
	}
	// An official principal must carry a quota day, or ValidatePrincipal refuses it later and
	// the failure would surface as a 500 rather than here.
	if principal.Entitlement.Day == "" {
		t.Error("principal carries no entitlement day")
	}
	// Without an entitlement resolver nothing paid may be granted: an unknown subscription is
	// not a subscription.
	if principal.Entitlement.SubscriptionActive {
		t.Error("a principal with no resolved entitlement reports an active subscription")
	}
}

// TestOfficialPrincipalRefusesWhatItCannotVerify covers the ways a credential can be wrong. Each
// case must fail closed — the previous behaviour, resolving to a fixed local owner, would have
// accepted every one of them.
func TestOfficialPrincipalRefusesWhatItCannotVerify(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	source, err := NewOfficialPrincipalSource(officialKey, domain.DeploymentOfficial, "free_daily_v1", nil, func() time.Time { return now })
	if err != nil {
		t.Fatalf("build source: %v", err)
	}
	expired, err := controltoken.Sign(officialSigningKey, "user-42", now.Add(-time.Hour), time.Minute)
	if err != nil {
		t.Fatalf("sign expired: %v", err)
	}
	foreign, err := controltoken.Sign(ed25519.NewKeyFromSeed([]byte("a-different-deployment-seed-0000")), "user-42", now, 10*time.Minute)
	if err != nil {
		t.Fatalf("sign foreign: %v", err)
	}

	cases := map[string]string{
		"no header":      "",
		"wrong scheme":   "Basic dXNlcjo=",
		"empty bearer":   "Bearer ",
		"not a token":    "Bearer nonsense",
		"expired":        "Bearer " + expired,
		"another deploy": "Bearer " + foreign,
	}
	for name, header := range cases {
		t.Run(name, func(t *testing.T) {
			if owner, err := source.PrincipalForRequest(requestWith(t, header)); err == nil {
				t.Errorf("accepted %q and resolved owner %q", header, owner)
			}
		})
	}
}

// TestOfficialPrincipalCarriesTheResolvedEntitlement proves the seam actually passes entitlement
// through, rather than silently dropping it — a source that authenticated but forgot the
// snapshot would make every paid request look free, which is the failure a test that only
// checked the owner id would miss.
func TestOfficialPrincipalCarriesTheResolvedEntitlement(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	resolver := stubEntitlement{snapshot: domain.EntitlementSnapshot{
		Day: "2026-10-12", SubscriptionActive: true, FreeUsed: 0, FreeLimit: 1,
	}}
	source, err := NewOfficialPrincipalSource(officialKey, domain.DeploymentOfficial, "free_daily_v1", resolver, func() time.Time { return now })
	if err != nil {
		t.Fatalf("build source: %v", err)
	}
	principal, err := source.ResolveForOwner(context.Background(), "user-42", now.UnixMilli())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !principal.Entitlement.SubscriptionActive {
		t.Error("a resolved active subscription was dropped by the principal source")
	}

	// A resolver that cannot answer must fail the request rather than fall back to a guess: a
	// silent fallback would authorize from stale state, which is exactly what a revoked account
	// must not get.
	failing, err := NewOfficialPrincipalSource(officialKey, domain.DeploymentOfficial, "free_daily_v1", stubEntitlement{err: errors.New("control unreachable")}, func() time.Time { return now })
	if err != nil {
		t.Fatalf("build source: %v", err)
	}
	if _, err := failing.ResolveForOwner(context.Background(), "user-42", now.UnixMilli()); err == nil {
		t.Error("an entitlement lookup failure was swallowed")
	}

	// A control plane that could not be asked keeps the signed-in account, with nothing paid and
	// the entitlement marked unavailable, so reads go on and anything that consumes is refused.
	outage, err := NewOfficialPrincipalSource(officialKey, domain.DeploymentOfficial, "free_daily_v1", stubEntitlement{err: fmt.Errorf("%w: 503", ErrEntitlementUnavailable)}, func() time.Time { return now })
	if err != nil {
		t.Fatalf("build source: %v", err)
	}
	principal, err = outage.ResolveForOwner(context.Background(), "user-42", now.UnixMilli())
	if err != nil {
		t.Fatalf("an outage failed the request: %v", err)
	}
	if !principal.Entitlement.Unavailable || principal.Entitlement.SubscriptionActive || principal.OwnerID != "user-42" {
		t.Errorf("outage principal = %+v", principal)
	}
}

type stubEntitlement struct {
	snapshot domain.EntitlementSnapshot
	err      error
}

func (s stubEntitlement) Entitlement(context.Context, string, int64) (domain.EntitlementSnapshot, error) {
	return s.snapshot, s.err
}

// requestWith builds a request carrying the given Authorization header.
func requestWith(t *testing.T, header string) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest(http.MethodGet, "/api/gateway/v2/capabilities", nil)
	if header != "" {
		req.Header.Set("Authorization", header)
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req
	return c
}

// Review round 2, S02/S05: the principal carries the credential's session and expiry, so what the request
// registers can be ended with the session; and a session Control reported as ended is refused while its token
// would still verify.
func TestOfficialPrincipalCarriesTheSessionAndRefusesAnEndedOne(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	source, err := NewOfficialPrincipalSource(officialKey, domain.DeploymentOfficial, "free_daily_v1", nil, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	source.Revoked = NewSessionRevocations(func() time.Time { return now })
	token, err := controltoken.SignSession(officialSigningKey, "user-42", "session-a", now, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	c := requestWith(t, "Bearer "+token)
	owner, err := source.PrincipalForRequest(c)
	if err != nil {
		t.Fatalf("resolve owner: %v", err)
	}
	principal, err := source.ResolvePrincipal(c, owner)
	if err != nil {
		t.Fatal(err)
	}
	if principal.SessionID != "session-a" || principal.CredentialExpiresAtMs != now.Add(10*time.Minute).UnixMilli() {
		t.Fatalf("principal session %q, expiry %d", principal.SessionID, principal.CredentialExpiresAtMs)
	}

	source.Revoked.Revoke([]string{"session-a"})
	if _, err := source.PrincipalForRequest(requestWith(t, "Bearer "+token)); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("an ended session's token was accepted: %v", err)
	}
	other, err := controltoken.SignSession(officialSigningKey, "user-42", "session-b", now, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.PrincipalForRequest(requestWith(t, "Bearer "+other)); err != nil {
		t.Fatalf("the account's other session was refused: %v", err)
	}
}
