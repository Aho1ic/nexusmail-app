//go:build sqlite_fts5

package tempmail

import (
	"context"
	"nexusmail/internal/domain"
	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/ports"
	"strings"
	"testing"
	"time"
)

func TestPolicyMatchingAndDryRun(t *testing.T) {
	msg := domain.TempMessage{
		ID:           101,
		EnvelopeFrom: "billing@company.com",
		Sender:       "Company Billing <billing@company.com>",
		Recipients:   "user@test.com",
		Subject:      "Important: Your verification code is 884422",
		BodyText:     "Please enter code 884422 to verify.",
		OTPCode:      stringPtr("884422"),
		ReceivedAt:   time.Now().UnixMilli(),
	}

	// 1. All match
	conds := []PolicyCondition{
		{Field: "from", Operator: "contains", Value: "company.com"},
		{Field: "has_otp", Operator: "equals", Value: "true"},
		{Field: "subject", Operator: "starts_with", Value: "Important"},
	}
	matched, results := EvaluateConditions(conds, "all", msg)
	if !matched || len(results) != 3 {
		t.Fatalf("expected all matched, got %v (%+v)", matched, results)
	}

	// 2. Any match with one failing
	condsAny := []PolicyCondition{
		{Field: "subject", Operator: "contains", Value: "NonExistent"},
		{Field: "has_otp", Operator: "equals", Value: "true"},
	}
	matchedAny, _ := EvaluateConditions(condsAny, "any", msg)
	if !matchedAny {
		t.Fatal("expected any matched")
	}

	// 3. Regex operator
	condsRegex := []PolicyCondition{
		{Field: "content", Operator: "regex", Value: `code\s+\d{6}`},
	}
	matchedRegex, _ := EvaluateConditions(condsRegex, "all", msg)
	if !matchedRegex {
		t.Fatal("expected regex matched")
	}
}

// Every text contains, starts and ends with nothing. A condition added and never filled in matched all mail, and a
// forward action behind it sent all of it on.
func TestBlankConditionNeverMatchesByItself(t *testing.T) {
	msg := domain.TempMessage{EnvelopeFrom: "a@b.test", Recipients: "me@x.test", Subject: "Hello", BodyText: "text"}
	for _, operator := range []string{"contains", "equals", "starts_with", "ends_with", "regex"} {
		for _, value := range []string{"", "  "} {
			for _, mode := range []string{"all", "any"} {
				if matched, _ := EvaluateConditions([]PolicyCondition{{Field: "subject", Operator: operator, Value: value}}, mode, msg); matched {
					t.Errorf("%s %q (%s) matched", operator, value, mode)
				}
			}
		}
	}
	// Beside one that was filled in it stays what it was when all of them must match, so a policy that has worked with a
	// forgotten condition in it goes on doing the same after an update, no more and no less.
	filled := PolicyCondition{Field: "from_domain", Operator: "equals", Value: "b.test"}
	other := domain.TempMessage{EnvelopeFrom: "a@c.test", Subject: "Hello"}
	for operator, want := range map[string]bool{"contains": true, "starts_with": true, "ends_with": true, "regex": true, "equals": false} {
		conditions := []PolicyCondition{{Field: "subject", Operator: operator}, filled}
		if matched, _ := EvaluateConditions(conditions, "all", msg); matched != want {
			t.Errorf("blank %s beside a condition that matches: matched = %v, want %v", operator, matched, want)
		}
		for _, mode := range []string{"all", "any"} {
			if matched, _ := EvaluateConditions(conditions, mode, other); matched {
				t.Errorf("blank %s beside a condition that does not match (%s) matched", operator, mode)
			}
		}
	}
	// A yes or no condition without a value has always meant no, and still does.
	if matched, _ := EvaluateConditions([]PolicyCondition{{Field: "has_otp", Operator: "equals"}}, "all", msg); !matched {
		t.Error("has_otp without a value no longer means no code")
	}
	// No conditions at all is the written way to match everything.
	if matched, _ := EvaluateConditions(nil, "all", msg); !matched {
		t.Error("a policy without conditions no longer matches")
	}
}

func TestTemplateContextRendering(t *testing.T) {
	msg := domain.TempMessage{
		ID:           42,
		EnvelopeFrom: "alice@example.com",
		Recipients:   "bob@example.com",
		Subject:      `Important "Alert" & Notice`,
		OTPCode:      stringPtr("123456"),
		ReceivedAt:   time.Now().UnixMilli(),
	}

	ctx := ExtractTemplateContext(msg, "https://example.com/s/xyz")

	// HTML escaping
	tmplHTML := "<b>{{subject}}</b>: OTP is {{otp}}, share: {{share_url}}"
	renderedHTML := RenderTemplate(tmplHTML, "html", ctx)
	if strings.Contains(renderedHTML, `"Alert"`) {
		t.Fatalf("expected HTML escaping for quotes: %s", renderedHTML)
	}
	if !strings.Contains(renderedHTML, "&amp;") {
		t.Fatalf("expected &amp; in: %s", renderedHTML)
	}

	// JSON escaping
	tmplJSON := `{"subject":"{{subject}}","from":"{{from}}"}`
	renderedJSON := RenderTemplate(tmplJSON, "json", ctx)
	if !strings.Contains(renderedJSON, `\"Alert\"`) {
		t.Fatalf("expected JSON escaping in: %s", renderedJSON)
	}
}

func TestPolicyEngineLoopProtectionAndBlacklist(t *testing.T) {
	repo, blobStore, _, _ := setupTestServices(t)
	ctx := context.Background()

	box, _ := cryptobox.New(make([]byte, 32))
	pe := NewPolicyEngine(repo, repo, repo, nil, blobStore, nil, box, "test-instance", false)

	// L2: Loop detected skips evaluation
	loopMsg := domain.TempMessage{
		ID:           1,
		Recipients:   "user@test.com",
		LoopDetected: true,
	}
	pe.processMessage(ctx, loopMsg)

	logs, err := repo.ListGatewayLogs(ctx, ports.GatewayLogFilter{Module: "policy"})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs.Items) != 1 || logs.Items[0].Status != "loop_detected" {
		t.Fatalf("expected loop_detected log entry: %+v", logs.Items)
	}
}
