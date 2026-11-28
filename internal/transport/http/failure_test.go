//go:build sqlite_fts5

package http

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/ports"
	"nexusmail/internal/transport/gatewayv2"
)

// A dead database must produce a clean 500 on every read path, not a panic and not
// an empty 200 the client would render as "no mail".
func TestReadPathsFailCleanlyWithoutADatabase(t *testing.T) {
	h := newHarness(t)
	account := h.seedAccount()
	inbox := h.seedMailbox(account.ID, "INBOX", "inbox")
	id := h.seedMessage(account.ID, inbox.ID, 1, seedOptions{subject: "Before the outage"})
	if err := h.repo.Close(); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{
		"/api/v1/accounts",
		fmt.Sprintf("/api/v1/accounts/%d/mailboxes", account.ID),
		"/api/v1/messages",
		fmt.Sprintf("/api/v1/messages/%d", id),
		"/api/v1/drafts",
		"/api/v1/drafts/1",
	} {
		response := h.do(http.MethodGet, path, nil)
		if response.Code != http.StatusInternalServerError {
			t.Errorf("GET %s = %d, want 500 (body %s)", path, response.Code, response.Body.String())
			continue
		}
		envelope := decodeBody[errorEnvelope](t, response)
		if envelope.Error.Code != "internal_error" || envelope.Error.Message != "internal server error" {
			t.Errorf("GET %s envelope = %+v", path, envelope.Error)
		}
	}
}

// Write paths fail the same way, and the caller is told rather than being handed a
// success for a change that never landed.
func TestWritePathsFailCleanlyWithoutADatabase(t *testing.T) {
	h := newHarness(t)
	account := h.seedAccount()
	if err := h.repo.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/v1/accounts", map[string]any{"provider": "qq", "email": "a@qq.com", "auth": map[string]string{"password": "x"}}},
		{http.MethodPost, "/api/v1/drafts", map[string]any{"account_id": account.ID}},
		{http.MethodPost, "/api/v1/messages/mark-read", nil},
	} {
		response := h.do(tc.method, tc.path, tc.body)
		if response.Code != http.StatusInternalServerError {
			t.Errorf("%s %s = %d, want 500 (body %s)", tc.method, tc.path, response.Code, response.Body.String())
		}
	}
	// A failed account creation must not have been handed to the supervisor.
	if started, _, _, _ := h.provider.counts(); started != 0 {
		t.Fatal("an account that was not stored still started a sync")
	}
}

// Handler is what main.go serves, so it has to be the same router the tests drive.
func TestHandlerServesTheSameRoutes(t *testing.T) {
	h := newHarness(t)
	handler := h.server.Handler()
	if handler == nil {
		t.Fatal("Handler returned nil")
	}
	response := recordThrough(handler, http.MethodGet, "/healthz")
	if response.Code != http.StatusOK {
		t.Fatalf("healthz through Handler = %d", response.Code)
	}
	// And it is authenticated, so the wired handler is not a bare mux.
	if got := recordThrough(handler, http.MethodGet, "/api/v1/accounts").Code; got != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request through Handler = %d, want 401", got)
	}
}

// A spent quota is a decision the client acts on (wait until reset), not a
// server error. It must arrive as 429 with its own code so the app can show
// "quota used for today" rather than a generic failure, and the retry hint must
// not be mistaken for a transient outage.
func TestExhaustedQuotaMapsTo429WithItsOwnCode(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	writeError(c, ports.Exhaustedf("daily free quota exhausted"))

	response := recorder
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", response.Code)
	}
	envelope := decodeBody[errorEnvelope](t, response)
	if envelope.Error.Code != "quota_exhausted" {
		t.Errorf("code = %q, want quota_exhausted", envelope.Error.Code)
	}
	// The message is caller-facing and carries no internal detail.
	if envelope.Error.Message != "daily free quota exhausted" {
		t.Errorf("message = %q", envelope.Error.Message)
	}
}

// A full capacity scope is a temporary condition the client should back off and
// retry, so it stays a 503 — distinct from the 429 a spent quota produces. Losing
// that distinction would make the app tell a user to wait for a quota reset when
// the platform was simply at its bound.
func TestCapacityUnavailableMapsTo503(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	writeError(c, ports.Unavailablef("capacity_unavailable: scope domain:1 is full"))

	response := recorder
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Code)
	}
	envelope := decodeBody[errorEnvelope](t, response)
	if envelope.Error.Code != "provider_unavailable" {
		t.Errorf("code = %q, want provider_unavailable", envelope.Error.Code)
	}
}

// The ingress is reached by a Worker whose egress addresses are shared, and how often it
// calls is decided by whoever sends mail to the domain. A per-address request budget was
// therefore spendable by any outside sender: enough mail to a catch-all domain and real
// deliveries got 429. This pins that ordinary traffic — here, deliveries the route
// answers without a signature failure — is never throttled, however many arrive.
func TestGatewayIngressDoesNotThrottleTrafficThatDoesNotFailItsSignature(t *testing.T) {
	h := newHarness(t)
	for i := range 100 {
		response := h.do(http.MethodPost, gatewayv2.CanonicalPath, nil)
		if response.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d was throttled; only signature failures may count against a source", i+1)
		}
	}
}
