//go:build sqlite_fts5

package http

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
	providerauth "nexusmail/internal/provider/auth"
	accountservice "nexusmail/internal/service/account"
)

// An account whose credential stopped working could only be deleted and added again, and its drafts went with it.
// These drive the ways out that keep it: a new authorization code, and signing in to the provider again.

// parkedAccount is a connected account the provider has stopped accepting, with a draft on it.
func (h *harness) parkedAccount(oauthAccount bool) (domain.Account, domain.Draft) {
	h.t.Helper()
	ctx := context.Background()
	accounts := accountservice.New(h.repo, h.box)
	var account domain.Account
	var err error
	if oauthAccount {
		account, err = accounts.AddOAuth(ctx, "gmail", "user@example.com", "Personal", "old-refresh-token")
	} else {
		account, err = accounts.AddPassword(ctx, "qq", "mail@example.com", "Work", "", "old-code")
	}
	if err != nil {
		h.t.Fatal(err)
	}
	refusal := "imap: NO Login fail"
	if err := h.repo.UpdateAccountStatus(ctx, account.ID, "auth_error", &refusal); err != nil {
		h.t.Fatal(err)
	}
	return account, h.createDraft(map[string]any{"account_id": account.ID, "subject": "half written", "body_text": "keep me"})
}

func (h *harness) credentialOf(id int64) accountservice.Credential {
	h.t.Helper()
	account, err := h.repo.GetAccount(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	credential, err := accountservice.New(h.repo, h.box).Credential(account)
	if err != nil {
		h.t.Fatal(err)
	}
	return credential
}

// expectRenewed checks what signing in again promises: the same account and draft, no refusal left on record, the old
// connections stopped and new ones started with the new credential.
func (h *harness) expectRenewed(account domain.Account, draft domain.Draft, want accountservice.Credential) {
	h.t.Helper()
	if got := h.credentialOf(account.ID); got != want {
		h.t.Errorf("stored credential = %+v, want %+v", got, want)
	}
	stored, err := h.repo.GetAccount(context.Background(), account.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	if stored.Status != "connecting" || stored.LastError != nil {
		h.t.Errorf("status = %q, last_error = %v: the page would go on showing the old refusal", stored.Status, stored.LastError)
	}
	if response := h.do(http.MethodGet, "/api/v1/drafts/"+strconv.FormatInt(draft.ID, 10), nil); response.Code != http.StatusOK {
		h.t.Errorf("the draft is gone: status = %d", response.Code)
	}
	if !slices.Contains(h.provider.stoppedIDs(), account.ID) {
		h.t.Error("the old connections were not stopped")
	}
	h.provider.mu.Lock()
	started := h.provider.started
	h.provider.mu.Unlock()
	if len(started) == 0 {
		h.t.Fatal("the account was not started again: no mail until the server restarts")
	}
	last := started[len(started)-1]
	if credential, err := accountservice.New(h.repo, h.box).Credential(last); err != nil || last.ID != account.ID || credential != want {
		h.t.Errorf("started account %d with %+v (%v), want the new credential", last.ID, credential, err)
	}
}

// expectUntouched checks the other half: a sign-in that failed changed nothing and interrupted nothing.
func (h *harness) expectUntouched(account domain.Account, want accountservice.Credential) {
	h.t.Helper()
	if got := h.credentialOf(account.ID); got != want {
		h.t.Errorf("stored credential = %+v, want it unchanged", got)
	}
	if stopped := h.provider.stoppedIDs(); len(stopped) != 0 {
		h.t.Errorf("accounts %v were stopped", stopped)
	}
}

func TestNewAuthorizationCodeKeepsTheAccount(t *testing.T) {
	h := newHarness(t)
	account, draft := h.parkedAccount(false)
	path := "/api/v1/accounts/" + strconv.FormatInt(account.ID, 10) + "/credential"

	response := h.do(http.MethodPost, path, map[string]any{"password": "new-code"})
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "new-code") {
		t.Fatal("the authorization code came back in the response")
	}
	if got := decodeBody[domain.Account](t, response); got.ID != account.ID || got.Status != "connecting" {
		t.Errorf("account = %+v", got)
	}
	h.expectRenewed(account, draft, accountservice.Credential{Password: "new-code"})
}

func TestRefusedAuthorizationCodeChangesNothing(t *testing.T) {
	h := newHarness(t)
	account, _ := h.parkedAccount(false)
	path := "/api/v1/accounts/" + strconv.FormatInt(account.ID, 10) + "/credential"
	old := accountservice.Credential{Password: "old-code"}

	h.provider.set(func(f *fakeProvider) { f.loginErr = providerauth.ErrCredentialRejected })
	h.expectError(h.do(http.MethodPost, path, map[string]any{"password": "mistyped"}), 400, "credential_rejected")
	h.expectUntouched(account, old)

	// A server that could not be reached says nothing about the code, and must not be reported as a wrong one.
	h.provider.set(func(f *fakeProvider) { f.loginErr = ports.Unavailablef("offline") })
	h.expectError(h.do(http.MethodPost, path, map[string]any{"password": "maybe-right"}), 503, "provider_unavailable")
	h.expectUntouched(account, old)

	h.expectError(h.do(http.MethodPost, path, map[string]any{"password": ""}), 400, "invalid_request")
	h.expectError(h.do(http.MethodPost, "/api/v1/accounts/999/credential", map[string]any{"password": "x"}), 404, "not_found")
}

// Adding a connected address again with its new code used to end in "internal server error".
func TestAddingAConnectedAddressSaysSo(t *testing.T) {
	h := newHarness(t)
	account, _ := h.parkedAccount(false)
	h.expectError(h.do(http.MethodPost, "/api/v1/accounts", map[string]any{
		"provider": "qq", "email": "Mail@Example.com", "auth": map[string]any{"type": "password", "password": "new-code"},
	}), 409, "account_exists")
	h.expectUntouched(account, accountservice.Credential{Password: "old-code"})
}

func gmailConsent(email string) *oauthStubTransport {
	return &oauthStubTransport{
		tokenBody: `{"access_token":"access-token-value","token_type":"Bearer","refresh_token":"new-refresh-token","scope":"openid email https://mail.google.com/","expires_in":3600}`,
		userBody:  `{"email":"` + email + `"}`,
	}
}

// startAgain asks for the consent page of an account that is already connected and returns its state.
func (h *harness) startAgain(id int64) string {
	h.t.Helper()
	response := h.do(http.MethodPost, "/api/v1/accounts/"+strconv.FormatInt(id, 10)+"/credential", nil)
	if response.Code != http.StatusAccepted {
		h.t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	address := decodeBody[struct {
		AuthorizationURL string `json:"authorization_url"`
	}](h.t, response).AuthorizationURL
	request, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return request.URL.Query().Get("state")
}

func TestSigningInAgainKeepsTheAccount(t *testing.T) {
	h := newHarness(t)
	configureOAuth(t, h)
	account, draft := h.parkedAccount(true)

	response := callbackWith(h, gmailConsent("User@example.com"), "/api/v1/oauth/gmail/callback?state="+h.startAgain(account.ID)+"&code=auth-code")
	if location := response.Header().Get("Location"); location != "/?oauth=success" {
		t.Fatalf("Location = %q", location)
	}
	h.expectRenewed(account, draft, accountservice.Credential{RefreshToken: "new-refresh-token"})
	if emails := listAccountEmails(t, h); len(emails) != 1 {
		t.Errorf("accounts = %v, want the one that was there", emails)
	}
}

// The consent page offers whichever accounts the browser knows, so picking the wrong one is the easy mistake.
func TestSigningInAsAnotherAddressChangesNothing(t *testing.T) {
	h := newHarness(t)
	configureOAuth(t, h)
	account, _ := h.parkedAccount(true)
	old := accountservice.Credential{RefreshToken: "old-refresh-token"}

	response := callbackWith(h, gmailConsent("other@example.com"), "/api/v1/oauth/gmail/callback?state="+h.startAgain(account.ID)+"&code=auth-code")
	// In the fragment: the address must not reach a server or proxy log.
	if location := response.Header().Get("Location"); location != "/?oauth=error&reason=wrong_account#signed-in-as=other%40example.com" {
		t.Errorf("Location = %q", location)
	}
	h.expectUntouched(account, old)

	pasted := h.doOAuthCode(gmailConsent("other@example.com"), "gmail", map[string]any{"state": h.startAgain(account.ID), "code": "auth-code"})
	h.expectError(pasted, 409, "wrong_account")
	details := decodeBody[struct {
		Error struct {
			Details struct {
				SignedInAs string `json:"signed_in_as"`
			} `json:"details"`
		} `json:"error"`
	}](t, pasted)
	if details.Error.Details.SignedInAs != "other@example.com" {
		t.Errorf("body = %s", pasted.Body.String())
	}
	h.expectUntouched(account, old)
	if emails := listAccountEmails(t, h); len(emails) != 1 {
		t.Errorf("accounts = %v: the other address was connected instead", emails)
	}
}

// Going through 连接邮箱 again with a connected address proves the same thing as signing in again from its card.
func TestConsentForAConnectedAddressRenewsIt(t *testing.T) {
	h := newHarness(t)
	state := configureOAuth(t, h)
	account, draft := h.parkedAccount(true)

	response := callbackWith(h, gmailConsent("user@example.com"), "/api/v1/oauth/gmail/callback?state="+state+"&code=auth-code")
	if location := response.Header().Get("Location"); location != "/?oauth=success" {
		t.Fatalf("Location = %q", location)
	}
	h.expectRenewed(account, draft, accountservice.Credential{RefreshToken: "new-refresh-token"})
}

func TestPastedCodeRenewsTheAccount(t *testing.T) {
	h := newHarness(t)
	configureOAuth(t, h)
	account, draft := h.parkedAccount(true)

	authorize := h.do(http.MethodPost, "/api/v1/oauth/gmail/authorize", map[string]any{"account_id": account.ID})
	if authorize.Code != http.StatusOK {
		t.Fatalf("authorize status = %d: %s", authorize.Code, authorize.Body.String())
	}
	state := decodeBody[struct {
		State string `json:"state"`
	}](t, authorize).State
	response := h.doOAuthCode(gmailConsent("user@example.com"), "gmail", map[string]any{"state": state, "code": "auth-code"})
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	h.expectRenewed(account, draft, accountservice.Credential{RefreshToken: "new-refresh-token"})

	h.expectError(h.do(http.MethodPost, "/api/v1/oauth/outlook/authorize", map[string]any{"account_id": account.ID}), 400, "invalid_request")
	h.expectError(h.do(http.MethodPost, "/api/v1/oauth/gmail/authorize", map[string]any{"account_id": 999}), 404, "not_found")
}
