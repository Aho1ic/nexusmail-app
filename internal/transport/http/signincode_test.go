//go:build sqlite_fts5

package http

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/platform/totp"
	accountservice "nexusmail/internal/service/account"
	"nexusmail/internal/service/apitoken"
	"nexusmail/internal/service/backup"
	oauthclientservice "nexusmail/internal/service/oauthclient"
	"nexusmail/internal/service/pushnotify"
	"nexusmail/internal/service/signincode"
)

// browser is a signed-in web page.
type browser struct {
	h      *harness
	cookie *http.Cookie
	csrf   string
}

func (h *harness) signIn(body map[string]any) (*browser, *httptest.ResponseRecorder) {
	h.t.Helper()
	response := httptest.NewRecorder()
	h.router.ServeHTTP(response, jsonRequest(h.t, http.MethodPost, "/api/v1/auth/session", body))
	if response.Code != http.StatusCreated {
		return nil, response
	}
	answer := decodeBody[struct {
		CSRF string `json:"csrf_token"`
	}](h.t, response)
	return &browser{h: h, cookie: response.Result().Cookies()[0], csrf: answer.CSRF}, response
}

func (b *browser) send(request *http.Request) *httptest.ResponseRecorder {
	request.AddCookie(b.cookie)
	request.Header.Set("X-CSRF-Token", b.csrf)
	response := httptest.NewRecorder()
	b.h.router.ServeHTTP(response, request)
	return response
}

func (b *browser) do(method, path string, body any) *httptest.ResponseRecorder {
	return b.send(jsonRequest(b.h.t, method, path, body))
}

func codeAt(t *testing.T, secret string, steps int) string {
	t.Helper()
	code, err := totp.Default().Code(secret, time.Now().Add(time.Duration(steps)*30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestSigningInWithACode(t *testing.T) {
	h := newHarness(t)
	h.withIntegrations(false)
	h.server.gateway.SignInCode = signincode.New(h.repo, h.box, make([]byte, 32))
	token := h.newToken(apitoken.ScopeMailRead)
	key := map[string]any{"api_key": testAPIKey}
	page, _ := h.signIn(key)
	other, _ := h.signIn(key)
	const path = "/api/v1/auth/sign-in-code"

	// A script with the key is not who decides how the page is signed in to.
	h.expectError(h.do(http.MethodPost, path+"/setup", nil), http.StatusForbidden, "session_required")
	h.expectError(h.withToken(token, http.MethodGet, path, nil), http.StatusForbidden, "token_route_forbidden")
	h.expectError(page.do(http.MethodPost, path, map[string]any{"code": "123456"}), http.StatusConflict, "sign_in_setup_expired")
	setup := decodeBody[signincode.Setup](t, page.do(http.MethodPost, path+"/setup", nil))
	if !strings.HasPrefix(setup.URL, "otpauth://totp/NexusMail:localhost:13737?") {
		t.Fatalf("url = %s", setup.URL)
	}
	// The step before this one: the test may cross into the next, and needs this one later.
	response := page.do(http.MethodPost, path, map[string]any{"code": codeAt(t, setup.Secret, -1)})
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("turn on: %d %s", response.Code, response.Body.String())
	}
	recovery := decodeBody[struct {
		Codes []string `json:"recovery_codes"`
	}](t, response).Codes

	// The page that turned it on stays signed in, every other has to come back with a code.
	if response := page.do(http.MethodGet, path, nil); response.Code != http.StatusOK || response.Body.String() != `{"enabled":true,"recovery_codes_left":8}` {
		t.Fatalf("status: %d %s", response.Code, response.Body.String())
	}
	h.expectError(other.do(http.MethodGet, "/api/v1/accounts", nil), http.StatusUnauthorized, "unauthorized")

	// The key by itself opens nothing any more, neither the page nor the API. A token does.
	_, refused := h.signIn(key)
	h.expectError(refused, http.StatusUnauthorized, "sign_in_code_required")
	if len(refused.Result().Cookies()) != 0 {
		t.Error("a session was opened without a code")
	}
	h.expectError(h.do(http.MethodGet, "/api/v1/accounts", nil), http.StatusForbidden, "api_key_signs_in_only")
	if response := h.withToken(token, http.MethodGet, "/api/v1/accounts", nil); response.Code != http.StatusOK {
		t.Fatalf("a token: %d %s", response.Code, response.Body.String())
	}
	// A wrong key is a wrong key, with or without a code; it does not tell that one is asked for.
	_, refused = h.signIn(map[string]any{"api_key": strings.Repeat("x", 40), "code": codeAt(t, setup.Secret, 0)})
	h.expectError(refused, http.StatusUnauthorized, "invalid_api_key")
	_, refused = h.signIn(map[string]any{"api_key": testAPIKey, "code": "12345"})
	h.expectError(refused, http.StatusUnauthorized, "sign_in_code_wrong")

	if again, response := h.signIn(map[string]any{"api_key": testAPIKey, "code": codeAt(t, setup.Secret, 0)}); again == nil {
		t.Fatalf("with a code: %d %s", response.Code, response.Body.String())
	}
	if again, response := h.signIn(map[string]any{"api_key": testAPIKey, "code": recovery[0]}); again == nil {
		t.Fatalf("with a recovery code: %d %s", response.Code, response.Body.String())
	}

	// Turning it off takes a code too, and a wrong one does not look like the end of the session.
	h.expectError(page.do(http.MethodDelete, path, map[string]any{"code": "000"}), http.StatusBadRequest, "sign_in_code_wrong")
	if response := page.do(http.MethodDelete, path, map[string]any{"code": recovery[1]}); response.Code != http.StatusNoContent {
		t.Fatalf("turn off: %d %s", response.Code, response.Body.String())
	}
	if again, _ := h.signIn(key); again == nil {
		t.Fatal("the key alone should be enough again")
	}
	if response := h.do(http.MethodGet, "/api/v1/accounts", nil); response.Code != http.StatusOK {
		t.Fatalf("the key in a header: %d", response.Code)
	}
}

func TestWrongSignInCodesAreHeldUp(t *testing.T) {
	h := newHarness(t)
	service := signincode.New(h.repo, h.box, make([]byte, 32))
	h.server.gateway.SignInCode = service
	setup, err := service.Begin(t.Context(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Enable(t.Context(), codeAt(t, setup.Secret, 0), nil); err != nil {
		t.Fatal(err)
	}
	wrong := map[string]any{"api_key": testAPIKey, "code": "12345"}
	for range loginRateLimit {
		_, refused := h.signIn(wrong)
		h.expectError(refused, http.StatusUnauthorized, "sign_in_code_wrong")
	}
	_, refused := h.signIn(wrong)
	h.expectError(refused, http.StatusTooManyRequests, "rate_limited")
	// Nobody can tell whether a code is asked for: then nothing is opened.
	_ = h.repo.Close()
	h.expectError(h.do(http.MethodGet, "/api/v1/accounts", nil), http.StatusServiceUnavailable, "sign_in_check_failed")
	_, refused = h.signIn(wrong)
	h.expectError(refused, http.StatusServiceUnavailable, "sign_in_check_failed")
}

func (h *harness) withBackup() {
	h.withIntegrations(false)
	h.server.gateway.Backup = backup.New(accountservice.New(h.repo, h.box), oauthclientservice.New(h.repo, h.box, h.server.cfg), pushnotify.New(h.repo, h.box, "", false), h.repo, h.repo, h.box)
}

func (b *browser) upload(path, passphrase string, file []byte) *httptest.ResponseRecorder {
	b.h.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "x.backup")
	if err != nil {
		b.h.t.Fatal(err)
	}
	_, _ = part.Write(file)
	_ = form.WriteField("passphrase", passphrase)
	_ = form.Close()
	request := httptest.NewRequest(http.MethodPost, path, &body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	return b.send(request)
}

func TestBackupAndRestoreOverTheAPI(t *testing.T) {
	old := newHarness(t)
	old.withBackup()
	account, err := accountservice.New(old.repo, old.box).AddPassword(t.Context(), "qq", "work@qq.com", "工作", "", "authorization code")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := old.signIn(map[string]any{"api_key": testAPIKey})
	old.expectError(old.do(http.MethodGet, "/api/v1/backup", nil), http.StatusForbidden, "session_required")
	old.expectError(old.withToken(old.newToken(apitoken.Scopes...), http.MethodGet, "/api/v1/backup", nil), http.StatusForbidden, "token_route_forbidden")
	if summary := decodeBody[backup.Summary](t, page.do(http.MethodGet, "/api/v1/backup", nil)); summary != (backup.Summary{Accounts: 1}) {
		t.Fatalf("summary = %+v", summary)
	}
	ask := map[string]any{"api_key": "not the key", "passphrase": "three short words", "preferences": map[string]any{"textSize": 18}}
	old.expectError(page.do(http.MethodPost, "/api/v1/backup", ask), http.StatusBadRequest, "invalid_api_key")
	ask["api_key"] = testAPIKey
	made := page.do(http.MethodPost, "/api/v1/backup", ask)
	if made.Code != http.StatusOK || made.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(made.Header().Get("Content-Disposition"), "attachment") || bytes.Contains(made.Body.Bytes(), []byte("work@qq.com")) {
		t.Fatalf("backup: %d %v", made.Code, made.Header())
	}

	moved := newHarness(t)
	moved.withBackup()
	page, _ = moved.signIn(map[string]any{"api_key": testAPIKey})
	moved.expectError(page.upload("/api/v1/backup/preview", "another passphrase", made.Body.Bytes()), http.StatusBadRequest, "backup_passphrase_wrong")
	moved.expectError(page.upload("/api/v1/backup/preview", "three short words", []byte("a letter")), http.StatusBadRequest, "backup_unknown_file")
	moved.expectError(page.do(http.MethodPost, "/api/v1/backup/preview", nil), http.StatusBadRequest, "invalid_request")
	preview := page.upload("/api/v1/backup/preview", "three short words", made.Body.Bytes())
	if plan := decodeBody[backup.Plan](t, preview); len(plan.Accounts) != 1 || !plan.Accounts[0].Added || !plan.HasPreferences || strings.Contains(preview.Body.String(), "textSize") {
		t.Fatalf("preview = %s", preview.Body.String())
	}
	if len(moved.provider.started) != 0 {
		t.Fatal("a preview started a mailbox")
	}
	restored := page.upload("/api/v1/backup/restore", "three short words", made.Body.Bytes())
	plan := decodeBody[backup.Plan](t, restored)
	if restored.Code != http.StatusOK || len(plan.Accounts) != 1 || plan.Accounts[0].BackupID != account.ID || plan.Accounts[0].ID == 0 || !json.Valid(plan.Preferences) {
		t.Fatalf("restored = %d %s", restored.Code, restored.Body.String())
	}
	if len(moved.provider.started) != 1 {
		t.Fatal("the restored mailbox is not synced")
	}
}
