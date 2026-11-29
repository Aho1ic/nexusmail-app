//go:build sqlite_fts5

package tempmail

import (
	"context"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/platform/cryptobox"
)

const headerSentinel = "sentinel-executor-header-c0ffee"

const legacyWebhookActions = `[{"id":"w1","type":"webhook","config":{"url":"https://hooks.example.test/in","method":"POST",` +
	`"headers":[{"key":"authorization","value":"` + headerSentinel + `","secret":true},` +
	`{"key":"X-Unset","value":"","secret":true},{"key":"X-Plain","value":"p","secret":false}],"retries":2}}]`

func TestSplitWebhookHeaderSecretsKeepsEverythingElse(t *testing.T) {
	sanitized, extracted, changed := SplitWebhookHeaderSecrets(legacyWebhookActions)
	if !changed || strings.Contains(sanitized, headerSentinel) {
		t.Fatalf("changed=%v sanitized=%s", changed, sanitized)
	}
	if extracted["w1"][HeaderSecretKey("Authorization")] != headerSentinel {
		t.Fatalf("extracted = %v", extracted)
	}
	// Unknown config keys and non-secret headers survive the rewrite.
	if !strings.Contains(sanitized, `"retries":2`) || !strings.Contains(sanitized, `"value":"p"`) {
		t.Fatalf("rewrite lost data: %s", sanitized)
	}
	if again, _, changed := SplitWebhookHeaderSecrets(sanitized); changed || again != sanitized {
		t.Fatal("a sanitized list was rewritten again")
	}
	if out, _, changed := SplitWebhookHeaderSecrets(`{oops`); changed || out != `{oops` {
		t.Fatal("unparseable actions were altered")
	}
}

// TestMovePlaintextHeaderSecretsSealsLegacyRows: rows an older version wrote
// still hold the value in actions_json; startup seals it once, and the engine
// sends it from the sealed map.
func TestMovePlaintextHeaderSecretsSealsLegacyRows(t *testing.T) {
	repo, blobStore, _, _ := setupTestServices(t)
	ctx := context.Background()
	box, err := cryptobox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	policy := domain.MailPolicy{Name: "legacy", Enabled: true, ConditionMode: "all", ConditionsJSON: `[]`, ActionsJSON: legacyWebhookActions}
	if err := repo.CreateMailPolicy(ctx, &policy); err != nil {
		t.Fatal(err)
	}

	moved, err := MovePlaintextHeaderSecrets(ctx, repo, box)
	if err != nil || moved != 1 {
		t.Fatalf("moved = %d, %v", moved, err)
	}
	stored, err := repo.GetMailPolicy(ctx, policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored.ActionsJSON, headerSentinel) {
		t.Fatalf("actions_json still holds the value: %s", stored.ActionsJSON)
	}
	if OpenPolicySecrets(box, stored.SecretsCiphertext)["w1"][HeaderSecretKey("Authorization")] != headerSentinel {
		t.Fatal("the value was not sealed")
	}
	if moved, err := MovePlaintextHeaderSecrets(ctx, repo, box); err != nil || moved != 0 {
		t.Fatalf("second run moved %d, %v", moved, err)
	}

	wh := &recordingWebhook{}
	pe := NewPolicyEngine(repo, repo, repo, nil, blobStore, nil, box, "inst", false)
	pe.webhook = wh
	pe.processMessage(ctx, domain.TempMessage{ID: 1, Recipients: "x@y.test", Subject: "s", ReceivedAt: time.Now().UnixMilli()})
	if len(wh.cfgs) != 1 {
		t.Fatalf("webhook sends = %d", len(wh.cfgs))
	}
	got := map[string]string{}
	for _, header := range wh.cfgs[0].Headers {
		got[header.Key] = header.Value
	}
	if got["authorization"] != headerSentinel {
		t.Fatalf("the sealed value was not injected: %v", got)
	}
	if _, ok := got["X-Unset"]; ok {
		t.Fatalf("a secret header without a value was sent blank: %v", got)
	}
	if got["X-Plain"] != "p" {
		t.Fatalf("a plain header was dropped: %v", got)
	}
}
