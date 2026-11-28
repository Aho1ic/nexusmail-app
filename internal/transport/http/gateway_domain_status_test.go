//go:build sqlite_fts5

package http

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

// TestDomainStatusPatchAcceptsOnlyTheUserTransitions is the contract's `{status: active|disabled}`:
// pending and suspended are the verifier's to write, and any other value reached the table's CHECK
// constraint and came back as a redacted 500 instead of the caller's mistake.
func TestDomainStatusPatchAcceptsOnlyTheUserTransitions(t *testing.T) {
	f := setupGateway(t)
	domainID := f.mailbox.DomainID
	path := fmt.Sprintf("/api/v1/gateway/domains/%d", domainID)

	for _, status := range []string{"suspended", "pending", "frozen", ""} {
		f.expectError(f.do(http.MethodPatch, path, map[string]any{"status": status}), http.StatusBadRequest, "invalid_input")
	}
	stored, err := f.repo.GetTempDomain(context.Background(), domainID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "active" {
		t.Fatalf("a refused patch changed the status to %q", stored.Status)
	}

	for _, status := range []string{"disabled", "active"} {
		response := f.do(http.MethodPatch, path, map[string]any{"status": status})
		if response.Code != http.StatusOK {
			t.Fatalf("PATCH status=%s = %d: %s", status, response.Code, response.Body.String())
		}
		if got := decodeBody[map[string]any](t, response)["status"]; got != status {
			t.Errorf("PATCH status=%s answered status %v", status, got)
		}
	}

	// catch_all alone is still a valid patch.
	if response := f.do(http.MethodPatch, path, map[string]any{"catch_all": true}); response.Code != http.StatusOK {
		t.Fatalf("PATCH catch_all = %d: %s", response.Code, response.Body.String())
	}
}
