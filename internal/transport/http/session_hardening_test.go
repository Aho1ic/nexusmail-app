//go:build sqlite_fts5

package http

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/repository/sqlite"
	sessionservice "nexusmail/internal/service/session"
)

// oversizedLogin is a login body that would succeed if it were decoded: the
// right key plus padding past the limit. A 413 proves the limit runs first.
func oversizedLogin() string {
	return `{"api_key":"` + testAPIKey + `","pad":"` + strings.Repeat("x", loginBodyLimit) + `"}`
}

// TestLoginRefusesAnOversizedBody is S12 of review round 2: the anonymous login
// endpoint decoded the whole JSON body before anything bounded it.
func TestLoginRefusesAnOversizedBody(t *testing.T) {
	h := newHarness(t)

	declared := httptest.NewRequest(http.MethodPost, "/api/v1/auth/session", strings.NewReader(oversizedLogin()))
	declared.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	h.router.ServeHTTP(response, declared)
	h.expectError(response, http.StatusRequestEntityTooLarge, "payload_too_large")

	// Chunked: no Content-Length to check up front, so the reader has to stop it.
	streamed := httptest.NewRequest(http.MethodPost, "/api/v1/auth/session", io.MultiReader(strings.NewReader(oversizedLogin())))
	streamed.ContentLength = -1
	streamed.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	h.router.ServeHTTP(response, streamed)
	h.expectError(response, http.StatusRequestEntityTooLarge, "payload_too_large")
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == sessionservice.CookieName {
			t.Fatal("an oversized login still created a session")
		}
	}

	// A normal login is unaffected.
	if code := postLogin(h.router, testAPIKey, ""); code != http.StatusCreated {
		t.Fatalf("normal login = %d", code)
	}
}

// Review round 3, S12: a complete first JSON value followed by more data. A streaming decoder stopped after the
// value and never read the rest, so this was accepted however long the tail; now the whole body is bounded, and a
// short tail is refused as invalid JSON.
func TestLoginRefusesTrailingDataAfterTheKey(t *testing.T) {
	h := newHarness(t)
	long := `{"api_key":"` + testAPIKey + `"}` + strings.Repeat(" x", loginBodyLimit)
	streamed := httptest.NewRequest(http.MethodPost, "/api/v1/auth/session", io.MultiReader(strings.NewReader(long)))
	streamed.ContentLength = -1
	streamed.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	h.router.ServeHTTP(response, streamed)
	h.expectError(response, http.StatusRequestEntityTooLarge, "payload_too_large")

	short := httptest.NewRequest(http.MethodPost, "/api/v1/auth/session", strings.NewReader(`{"api_key":"`+testAPIKey+`"} {"more":1}`))
	short.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	h.router.ServeHTTP(response, short)
	h.expectError(response, http.StatusBadRequest, "invalid_request")
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == sessionservice.CookieName {
			t.Fatal("a login with trailing data created a session")
		}
	}
}

func cookieRead(h *harness, token string) int {
	request := httptest.NewRequest(http.MethodGet, "/api/v1/accounts", nil)
	request.AddCookie(&http.Cookie{Name: sessionservice.CookieName, Value: token})
	response := httptest.NewRecorder()
	h.router.ServeHTTP(response, request)
	return response.Code
}

func cookieLogout(h *harness, token, csrf string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodDelete, "/api/v1/auth/session", nil)
	request.AddCookie(&http.Cookie{Name: sessionservice.CookieName, Value: token})
	request.Header.Set("X-CSRF-Token", csrf)
	request.Header.Set("Origin", "http://localhost:13737")
	response := httptest.NewRecorder()
	h.router.ServeHTTP(response, request)
	return response
}

// TestRotatingTheAPIKeyRejectsAnEarlierCookie is S13: rotating the key is the
// documented way to revoke every session, and a cookie minted before must stop
// working against the same database.
func TestRotatingTheAPIKeyRejectsAnEarlierCookie(t *testing.T) {
	h := newHarness(t)
	token, _, _, err := h.server.sessions.Create(context.Background(), testAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	if code := cookieRead(h, token); code != http.StatusOK {
		t.Fatalf("before rotation = %d", code)
	}
	rotatedKey := testAPIKey + "-rotated"
	h.server.cfg.APIKey = rotatedKey
	h.server.sessions = sessionservice.New(h.repo, rotatedKey, time.Hour, 24*time.Hour)
	if code := cookieRead(h, token); code != http.StatusUnauthorized {
		t.Fatalf("a cookie from the previous key = %d, want 401", code)
	}
}

// failingDeletes is the store with DeleteSession broken.
type failingDeletes struct{ *sqlite.Store }

func (failingDeletes) DeleteSession(context.Context, []byte) error {
	return errors.New("database is locked")
}

// TestLogoutReportsAFailedRevoke is S13: the delete error was dropped and the
// cookie cleared, so the browser believed it was signed out while the session
// stayed valid for any copy of the cookie.
func TestLogoutReportsAFailedRevoke(t *testing.T) {
	h := newHarness(t)
	healthy := h.server.sessions
	h.server.sessions = sessionservice.New(failingDeletes{h.repo}, testAPIKey, time.Hour, 24*time.Hour)
	token, csrf, _, err := h.server.sessions.Create(context.Background(), testAPIKey)
	if err != nil {
		t.Fatal(err)
	}

	response := cookieLogout(h, token, csrf)
	h.expectError(response, http.StatusServiceUnavailable, "session_revoke_failed")
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == sessionservice.CookieName {
			t.Fatal("a failed revoke still cleared the cookie the client needs to retry")
		}
	}
	if code := cookieRead(h, token); code != http.StatusOK {
		t.Fatalf("the session should still exist after a failed revoke: %d", code)
	}

	// The store recovers; the retry revokes it for real.
	h.server.sessions = healthy
	if response := cookieLogout(h, token, csrf); response.Code != http.StatusNoContent {
		t.Fatalf("retried logout = %d: %s", response.Code, response.Body.String())
	}
	if code := cookieRead(h, token); code != http.StatusUnauthorized {
		t.Fatalf("revoked session still works: %d", code)
	}
}
