package oauth

import (
	"context"
	"net/http"
	"testing"
)

func TestConfiguredHTTPClientUsedForExchangeAndRefresh(t *testing.T) {
	base := configuredManager()
	transport := &stubTransport{tokenBody: tokenJSON("refresh-token", "https://mail.google.com/", 3600), userBody: `{"email":"test@example.com"}`}
	m := New(base.cfg, WithHTTPClient(&http.Client{Transport: transport}))
	state := stateOf(t, m, "gmail", "")
	grant, err := m.Exchange(context.Background(), "gmail", state, "code")
	if err != nil || grant.Email != "test@example.com" {
		t.Fatalf("exchange via configured client: %q %v", grant.Email, err)
	}
	token, err := m.AccessToken(context.Background(), oauthAccount(1, "gmail"), "refresh-token")
	if err != nil || token != "access-token-value" {
		t.Fatalf("refresh via configured client failed: %v", err)
	}
	forms, _, _ := transport.snapshot()
	if len(forms) != 2 {
		t.Fatalf("token requests = %d", len(forms))
	}
}
