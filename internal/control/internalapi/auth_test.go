package internalapi

import (
	"errors"
	"testing"
	"time"
)

const testKey = "0123456789abcdef0123456789abcdef"

func newAuthFixture(t *testing.T, now time.Time) *Authenticator {
	t.Helper()
	auth, err := NewAuthenticator([]byte(testKey), "gateway", func() time.Time { return now })
	if err != nil {
		t.Fatalf("new authenticator: %v", err)
	}
	return auth
}

// TestAForgedHeaderGrantsNothing is the acceptance criterion: a request that asserts its identity in a
// header, with no verifiable credential, is refused.
func TestAForgedHeaderGrantsNothing(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	auth := newAuthFixture(t, now)

	// Headers a naive implementation might have trusted, including the tenant hint.
	headers := map[string]string{
		HeaderName:   "",
		TenantHeader: "someone-else",
	}
	if _, err := auth.VerifyFromRequest(func(name string) string { return headers[name] }, ScopeEntitlementRead); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("a bare header gave %v, want ErrUnauthenticated", err)
	}
	if _, err := auth.VerifyFromRequest(nil, ScopeEntitlementRead); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("a missing header accessor gave %v, want ErrUnauthenticated", err)
	}
	// A tenant hint present alongside a missing credential must not rescue it.
	if _, err := auth.VerifyFromRequest(func(name string) string {
		if name == TenantHeader {
			return "admin"
		}
		return ""
	}, ScopeEntitlementRead); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("a tenant hint rescued a missing credential: %v", err)
	}
}

// TestAGenuineCredentialAuthenticates.
func TestAGenuineCredentialAuthenticates(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	auth := newAuthFixture(t, now)
	credential, err := auth.Issue("gateway", []string{ScopeEntitlementRead}, time.Hour, "nonce-1")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	caller, err := auth.RequireScope(credential, ScopeEntitlementRead)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if caller.Service != "gateway" {
		t.Errorf("service = %q, want gateway", caller.Service)
	}
}

// TestAScopeIsRequired: authenticating is not authorizing.
func TestAScopeIsRequired(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	auth := newAuthFixture(t, now)
	credential, err := auth.Issue("gateway", []string{ScopeEntitlementRead}, time.Hour, "nonce-2")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if _, err := auth.RequireScope(credential, ScopeConfigAck); !errors.Is(err, ErrScopeMissing) {
		t.Fatalf("err = %v, want ErrScopeMissing", err)
	}
}

// TestACredentialForAnotherAudienceIsRefused: a credential stolen from another deployment must not be
// replayable here.
func TestACredentialForAnotherAudienceIsRefused(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	auth := newAuthFixture(t, now)
	other, err := NewAuthenticator([]byte(testKey), "some-other-service", func() time.Time { return now })
	if err != nil {
		t.Fatalf("new authenticator: %v", err)
	}
	credential, err := other.Issue("gateway", []string{ScopeEntitlementRead}, time.Hour, "nonce-3")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if _, err := auth.RequireScope(credential, ScopeEntitlementRead); !errors.Is(err, ErrAudienceMismatch) {
		t.Fatalf("err = %v, want ErrAudienceMismatch", err)
	}
}

// TestATamperedCredentialIsRefused: the MAC is what makes the payload uneditable, so raising one's own
// scopes must fail.
func TestATamperedCredentialIsRefused(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	auth := newAuthFixture(t, now)
	credential, err := auth.Issue("gateway", []string{ScopeEntitlementRead}, time.Hour, "nonce-4")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	// Swap the payload for one claiming every scope, keeping the old signature.
	escalated, err := auth.Issue("gateway", []string{ScopeEntitlementRead, ScopeConfigAck}, time.Hour, "nonce-5")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	_, signature, _ := cut(credential)
	payload, _, _ := cut(escalated)
	forged := payload + "." + signature
	if _, err := auth.RequireScope(forged, ScopeConfigAck); err == nil {
		t.Fatal("a credential with a swapped payload was accepted")
	}
	// A signature signed with a different key must fail too.
	other, err := NewAuthenticator([]byte("ffffffffffffffffffffffffffffffff"), "gateway", func() time.Time { return now })
	if err != nil {
		t.Fatalf("new authenticator: %v", err)
	}
	wrongKey, err := other.Issue("gateway", []string{ScopeConfigAck}, time.Hour, "nonce-6")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if _, err := auth.RequireScope(wrongKey, ScopeConfigAck); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("a credential signed with another key gave %v, want ErrUnauthenticated", err)
	}
}

// TestAnExpiredCredentialIsRefused.
func TestAnExpiredCredentialIsRefused(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	current := now
	auth, err := NewAuthenticator([]byte(testKey), "gateway", func() time.Time { return current })
	if err != nil {
		t.Fatalf("new authenticator: %v", err)
	}
	credential, err := auth.Issue("gateway", []string{ScopeEntitlementRead}, time.Minute, "nonce-7")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	current = now.Add(2 * time.Minute)
	if _, err := auth.RequireScope(credential, ScopeEntitlementRead); !errors.Is(err, ErrCredentialExpired) {
		t.Fatalf("err = %v, want ErrCredentialExpired", err)
	}
}

// TestShortKeysAndMissingAudienceAreRefusedAtConstruction.
func TestShortKeysAndMissingAudienceAreRefusedAtConstruction(t *testing.T) {
	if _, err := NewAuthenticator([]byte("short"), "gateway", nil); err == nil {
		t.Error("a short key was accepted")
	}
	if _, err := NewAuthenticator([]byte(testKey), "", nil); err == nil {
		t.Error("a missing audience was accepted")
	}
}

func cut(credential string) (payload, signature string, ok bool) {
	for i := range credential {
		if credential[i] == '.' {
			return credential[:i], credential[i+1:], true
		}
	}
	return credential, "", false
}
