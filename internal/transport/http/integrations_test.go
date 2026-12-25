//go:build sqlite_fts5

package http

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/service/apitoken"
	"nexusmail/internal/service/pushnotify"
)

// withIntegrations gives the harness the push service and the token service main.go wires in.
func (h *harness) withIntegrations(allowPrivate bool) {
	h.t.Helper()
	h.server.gateway.Push = pushnotify.New(h.repo, h.box, h.server.cfg.PublicURL, allowPrivate)
	h.server.gateway.APITokens = apitoken.New(h.repo)
}

func (h *harness) newToken(scopes ...string) string {
	h.t.Helper()
	response := h.do(http.MethodPost, "/api/v1/api-tokens", map[string]any{"name": "script", "scopes": scopes, "expires_in_days": 30})
	if response.Code != http.StatusCreated {
		h.t.Fatalf("create token: %d %s", response.Code, response.Body.String())
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		h.t.Error("the answer carrying a new token may be cached")
	}
	created := decodeBody[apitoken.Created](h.t, response)
	if !strings.HasPrefix(created.Token, apitoken.Prefix) || created.Item.ID == "" {
		h.t.Fatalf("created = %#v", created)
	}
	return created.Token
}

// withToken sends a request with a token and nothing else.
func (h *harness) withToken(token, method, path string, body any) *httptest.ResponseRecorder {
	h.t.Helper()
	request := jsonRequest(h.t, method, path, body)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	h.router.ServeHTTP(response, request)
	return response
}

func TestAPITokenReachesOnlyItsScopes(t *testing.T) {
	h := newHarness(t)
	h.withIntegrations(false)
	account := h.seedAccount()
	inbox := h.seedMailbox(account.ID, "INBOX", "inbox")
	messageID := h.seedMessage(account.ID, inbox.ID, 1, seedOptions{subject: "Hello"})
	reader := h.newToken(apitoken.ScopeMailRead)

	if response := h.withToken(reader, http.MethodGet, "/api/v1/messages", nil); response.Code != http.StatusOK {
		t.Fatalf("list with mail.read: %d %s", response.Code, response.Body.String())
	}
	if response := h.withToken(reader, http.MethodGet, "/api/v1/accounts", nil); response.Code != http.StatusOK {
		t.Fatalf("accounts with mail.read: %d %s", response.Code, response.Body.String())
	}
	self := h.withToken(reader, http.MethodGet, "/api/v1/api-tokens/self", nil)
	if self.Code != http.StatusOK || !strings.Contains(self.Body.String(), `"mail.read"`) {
		t.Fatalf("self: %d %s", self.Code, self.Body.String())
	}
	// A listed route the token's scopes do not cover.
	h.expectError(h.withToken(reader, http.MethodPost, "/api/v1/messages/mark-read", map[string]any{"ids": []int64{messageID}}),
		http.StatusForbidden, "token_scope_missing")
	h.expectError(h.withToken(reader, http.MethodGet, "/api/v1/gateway/messages", nil), http.StatusForbidden, "token_scope_missing")
	// Routes no token reaches, whatever its scopes.
	everything := h.newToken(apitoken.Scopes...)
	for _, request := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/drafts/1/send"},
		{http.MethodDelete, "/api/v1/drafts/1"},
		{http.MethodPost, "/api/v1/messages/1/translate"},
		{http.MethodGet, "/api/v1/ws"},
		{http.MethodPost, "/api/v1/accounts"},
		{http.MethodDelete, "/api/v1/accounts/1"},
		{http.MethodGet, "/api/v1/api-tokens"},
		{http.MethodPost, "/api/v1/api-tokens"},
		{http.MethodGet, "/api/v1/push-targets"},
		{http.MethodPost, "/api/v1/push-targets"},
		{http.MethodGet, "/api/v1/gateway/policies"},
		{http.MethodDelete, "/api/v1/gateway/messages/1"},
		{http.MethodGet, "/api/device/v1/devices"},
		{http.MethodDelete, "/api/v1/auth/session"},
	} {
		response := h.withToken(everything, request.method, request.path, nil)
		if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "token_route_forbidden") {
			t.Errorf("%s %s with a token: %d %s", request.method, request.path, response.Code, response.Body.String())
		}
	}
}

func TestAPITokenCannotMoveMailWhereItWouldBeLost(t *testing.T) {
	h := newHarness(t)
	h.withIntegrations(false)
	account := h.seedAccount()
	inbox := h.seedMailbox(account.ID, "INBOX", "inbox")
	trash := h.seedMailbox(account.ID, "Trash", "trash")
	messageID := h.seedMessage(account.ID, inbox.ID, 1, seedOptions{subject: "Keep me"})
	organizer := h.newToken(apitoken.ScopeMailOrganize)
	path := "/api/v1/messages/" + strconv.FormatInt(messageID, 10)
	for _, body := range []map[string]any{{"trash": true}, {"junk": true}, {"mailbox_id": trash.ID}} {
		h.expectError(h.withToken(organizer, http.MethodPatch, path, body), http.StatusForbidden, "token_move_forbidden")
	}
	if response := h.withToken(organizer, http.MethodPatch, path, map[string]any{"is_starred": true}); response.Code != http.StatusOK {
		t.Fatalf("star with mail.organize: %d %s", response.Code, response.Body.String())
	}
	// The owner's own key is not held to the token's rule.
	if response := h.do(http.MethodPatch, path, map[string]any{"mailbox_id": trash.ID}); response.Code == http.StatusForbidden {
		t.Fatalf("the API key was refused a move: %s", response.Body.String())
	}
}

func TestAPITokenRefusalsAndRevocation(t *testing.T) {
	h := newHarness(t)
	h.withIntegrations(false)
	token := h.newToken(apitoken.ScopeMailRead)

	h.expectError(h.withToken(apitoken.Prefix+strings.Repeat("A", 43), http.MethodGet, "/api/v1/messages", nil), http.StatusUnauthorized, "invalid_token")
	h.expectError(h.withToken(apitoken.Prefix+"short", http.MethodGet, "/api/v1/messages", nil), http.StatusUnauthorized, "invalid_token")

	// A token request is decided by the token alone: a valid API key alongside it does not widen it.
	request := jsonRequest(t, http.MethodGet, "/api/v1/push-targets", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-API-Key", testAPIKey)
	response := httptest.NewRecorder()
	h.router.ServeHTTP(response, request)
	h.expectError(response, http.StatusForbidden, "token_route_forbidden")

	// Another Authorization scheme (a reverse proxy's Basic auth) is not a token request.
	request = jsonRequest(t, http.MethodGet, "/api/v1/push-targets", nil)
	request.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	request.Header.Set("X-API-Key", testAPIKey)
	response = httptest.NewRecorder()
	h.router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("Basic auth beside the API key: %d %s", response.Code, response.Body.String())
	}

	list := decodeBody[struct {
		Items []apitoken.View `json:"items"`
	}](t, h.do(http.MethodGet, "/api/v1/api-tokens", nil))
	if len(list.Items) != 1 || list.Items[0].LastUsedAt == 0 {
		t.Fatalf("list = %#v", list.Items)
	}
	if strings.Contains(h.do(http.MethodGet, "/api/v1/api-tokens", nil).Body.String(), token) {
		t.Fatal("the token is in the list")
	}
	if response := h.do(http.MethodDelete, "/api/v1/api-tokens/"+list.Items[0].ID, nil); response.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", response.Code, response.Body.String())
	}
	h.expectError(h.withToken(token, http.MethodGet, "/api/v1/messages", nil), http.StatusUnauthorized, "invalid_token")
	h.expectError(h.do(http.MethodDelete, "/api/v1/api-tokens/"+list.Items[0].ID, nil), http.StatusNotFound, "not_found")
}

func TestExpiredAPITokenSaysSo(t *testing.T) {
	h := newHarness(t)
	h.withIntegrations(false)
	token := apitoken.Prefix + strings.Repeat("B", 43)
	now := time.Now().UnixMilli()
	if err := h.repo.CreateAPIToken(context.Background(), domain.APIToken{
		ID: strings.Repeat("a", 32), Name: "old", TokenHash: apitoken.Hash(token), Scopes: "mail.read",
		CreatedAt: now - 10_000, ExpiresAt: now - 1,
	}); err != nil {
		t.Fatal(err)
	}
	h.expectError(h.withToken(token, http.MethodGet, "/api/v1/messages", nil), http.StatusUnauthorized, "token_expired")
}

func TestAPITokenCreationIsChecked(t *testing.T) {
	h := newHarness(t)
	h.withIntegrations(false)
	for _, body := range []map[string]any{
		{"name": "", "scopes": []string{"mail.read"}, "expires_in_days": 30},
		{"name": "x", "scopes": []string{}, "expires_in_days": 30},
		{"name": "x", "scopes": []string{"mail.send"}, "expires_in_days": 30},
		{"name": "x", "scopes": []string{"mail.read"}, "expires_in_days": 0},
		{"name": "x", "scopes": []string{"mail.read"}, "expires_in_days": 30, "never_expires": true},
	} {
		h.expectError(h.do(http.MethodPost, "/api/v1/api-tokens", body), http.StatusBadRequest, "invalid_request")
	}
	for range 20 {
		h.newToken(apitoken.ScopeMailRead)
	}
	h.expectError(h.do(http.MethodPost, "/api/v1/api-tokens", map[string]any{"name": "x", "scopes": []string{"mail.read"}, "expires_in_days": 7}),
		http.StatusConflict, "api_token_limit")
}

// fakePushServer records what arrives, as Bark, ntfy or a JSON hook would receive it.
type fakePushServer struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	status   int
}

func (f *fakePushServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	buf := new(strings.Builder)
	_, _ = io.Copy(buf, r.Body)
	f.requests = append(f.requests, r)
	f.bodies = append(f.bodies, buf.String())
	if f.status != 0 {
		w.WriteHeader(f.status)
	}
}

func TestPushTargetSettings(t *testing.T) {
	h := newHarness(t)
	h.withIntegrations(false)
	// Without local targets allowed, plain http is refused before anything is stored.
	h.expectError(h.do(http.MethodPost, "/api/v1/push-targets", map[string]any{"format": "ntfy", "url": "http://ntfy.example.com/alerts"}),
		http.StatusBadRequest, "push_url_insecure")
	h.expectError(h.do(http.MethodPost, "/api/v1/push-targets", map[string]any{"format": "bark", "url": "https://api.day.app/"}),
		http.StatusBadRequest, "invalid_request")
	h.expectError(h.do(http.MethodPost, "/api/v1/push-targets", map[string]any{"format": "ntfy", "url": "https://ntfy.sh/x", "colour": "red"}),
		http.StatusBadRequest, "invalid_request")

	created := h.do(http.MethodPost, "/api/v1/push-targets", map[string]any{
		"format": "bark", "url": "https://api.day.app/SecretDeviceKey123/", "name": "iPhone", "include_subject": true,
	})
	if created.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	item := decodeBody[pushnotify.View](t, created)
	if item.URLHint != "api.day.app/••••123" || !item.Enabled || !item.IncludeSubject || item.IncludeSender || item.IncludeCode {
		t.Fatalf("item = %#v", item)
	}
	listed := h.do(http.MethodGet, "/api/v1/push-targets", nil)
	if strings.Contains(listed.Body.String(), "SecretDeviceKey") {
		t.Fatal("the bark key is in the list")
	}
	stored, err := h.repo.GetPushTarget(context.Background(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored.URLCiphertext, []byte("SecretDeviceKey")) || strings.Contains(stored.URLHint, "SecretDevice") {
		t.Fatal("the bark key is stored unsealed")
	}
	patched := h.do(http.MethodPatch, "/api/v1/push-targets/"+item.ID, map[string]any{"include_code": true, "account_ids": []int64{3, 1, 3}})
	if got := decodeBody[pushnotify.View](t, patched); !got.IncludeCode || len(got.AccountIDs) != 2 || got.AccountIDs[0] != 1 {
		t.Fatalf("patched = %#v", got)
	}
	h.expectError(h.do(http.MethodPatch, "/api/v1/push-targets/"+item.ID, map[string]any{"token": "abc"}), http.StatusBadRequest, "invalid_request")
	h.expectError(h.do(http.MethodPatch, "/api/v1/push-targets/not-an-id", map[string]any{}), http.StatusNotFound, "not_found")
	for range pushnotify.MaxTargets - 1 {
		if response := h.do(http.MethodPost, "/api/v1/push-targets", map[string]any{"format": "json", "url": "https://hooks.example.com/mail"}); response.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", response.Code, response.Body.String())
		}
	}
	h.expectError(h.do(http.MethodPost, "/api/v1/push-targets", map[string]any{"format": "json", "url": "https://hooks.example.com/mail"}),
		http.StatusConflict, "push_target_limit")
	if response := h.do(http.MethodDelete, "/api/v1/push-targets/"+item.ID, nil); response.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", response.Code)
	}
}

func TestPushTargetTestSendsAndReportsTheReason(t *testing.T) {
	h := newHarness(t)
	h.withIntegrations(true)
	receiver := &fakePushServer{}
	server := httptest.NewServer(receiver)
	defer server.Close()
	created := decodeBody[pushnotify.View](t, h.do(http.MethodPost, "/api/v1/push-targets", map[string]any{
		"format": "ntfy", "url": server.URL + "/alerts", "token": "tk_secret",
	}))
	if response := h.do(http.MethodPost, "/api/v1/push-targets/"+created.ID+"/test", nil); response.Code != http.StatusOK {
		t.Fatalf("test: %d %s", response.Code, response.Body.String())
	}
	receiver.mu.Lock()
	got := receiver.requests[0]
	receiver.mu.Unlock()
	if got.URL.Path != "/alerts" || got.Header.Get("Authorization") != "Bearer tk_secret" || !strings.HasPrefix(got.Header.Get("Title"), "=?UTF-8?B?") {
		t.Fatalf("request = %s %v", got.URL.Path, got.Header)
	}
	receiver.mu.Lock()
	receiver.status = http.StatusUnauthorized
	receiver.mu.Unlock()
	response := h.do(http.MethodPost, "/api/v1/push-targets/"+created.ID+"/test", nil)
	h.expectError(response, http.StatusBadGateway, "push_delivery_failed")
	if !strings.Contains(response.Body.String(), `"reason":"http_401"`) {
		t.Fatalf("body = %s", response.Body.String())
	}
	stored, err := h.repo.GetPushTarget(context.Background(), created.ID)
	if err != nil || stored.Failures != 1 || stored.LastError != "http_401" {
		t.Fatalf("stored = %#v err=%v", stored, err)
	}
}

// TestTokenScopesMatchTheContract keeps the allowlist and the OpenAPI document's x-token-scope markers the same list,
// so a script author reading the contract sees exactly what a token can reach. The document is read line by line:
// paths sit at two spaces, methods at four, the marker at six.
func TestTokenScopesMatchTheContract(t *testing.T) {
	raw, err := os.ReadFile("../../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]string{}
	var path, method string
	for _, line := range strings.Split(string(raw), "\n") {
		switch {
		case strings.HasPrefix(line, "  /") && strings.HasSuffix(line, ":"):
			path = strings.TrimSuffix(strings.TrimSpace(line), ":")
			method = ""
		case len(line) > 4 && strings.HasPrefix(line, "    ") && line[4] != ' ' && strings.HasSuffix(line, ":"):
			method = strings.ToUpper(strings.TrimSuffix(strings.TrimSpace(line), ":"))
		case strings.HasPrefix(line, "      x-token-scope: ") && method != "":
			scope := strings.TrimPrefix(line, "      x-token-scope: ")
			if scope == "any" {
				scope = ""
			}
			route := regexp.MustCompile(`\{([a-z_]+)\}`).ReplaceAllString(path, ":$1")
			declared[method+" "+route] = scope
		}
	}
	for route, scope := range apiTokenRoutes {
		if got, ok := declared[route]; !ok || got != scope {
			t.Errorf("%s: contract says %q (declared %v), server allows %q", route, got, ok, scope)
		}
	}
	for route := range declared {
		if _, ok := apiTokenRoutes[route]; !ok {
			t.Errorf("%s: the contract marks it for tokens, the server does not allow it", route)
		}
	}
}
