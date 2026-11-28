package ports

import (
	"encoding/json"
	"testing"
)

// TestDomainCheckResultUsesTheTempDomainWireNames pins the body of POST /api/v1/gateway/domains/{id}/check.
// The handler answers with this struct as is, and before it had tags the client received Go field names
// (`Status`, `SupportsSingle`) for a resource whose every other response is snake_case.
func TestDomainCheckResultUsesTheTempDomainWireNames(t *testing.T) {
	failure := "nxdomain"
	body, err := json.Marshal(DomainCheckResult{
		Status: "pending", SupportsSingle: true, SupportsWildcard: false, MXHostsJSON: "[]",
		ConsecutiveFailures: 2, CheckedAt: 1, NextCheckAt: 2, LastError: &failure,
	})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"status", "supports_single", "supports_wildcard", "mx_hosts_json",
		"consecutive_failures", "last_checked_at", "next_check_at", "last_error",
	} {
		if _, ok := fields[name]; !ok {
			t.Errorf("the check result has no %q: %s", name, body)
		}
	}
	if len(fields) != 8 {
		t.Errorf("the check result has %d fields, want 8: %s", len(fields), body)
	}
}
