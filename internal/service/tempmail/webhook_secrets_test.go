//go:build sqlite_fts5

package tempmail

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/provider/notify"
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

// Review round 3, S11: whatever spelling the executor reads a secret header from, the splitter blanks it. Each input
// is checked against the executor's own decoding: if the executor would send the sentinel as a secret header's value,
// the sanitized list must not hold it.
func TestSplitWebhookHeaderSecretsMatchesTheExecutorsReading(t *testing.T) {
	inputs := []string{
		`[{"ID":"w1","Type":"webhook","CONFIG":{"Headers":[{"KEY":"Authorization","VALUE":"` + headerSentinel + `","SECRET":true}]}}]`,
		`[{"id":"w1","type":"webhook","config":{"url":"u","headers":[{"Key":"Authorization","Value":"` + headerSentinel + `","Secret":true}]}}]`,
		// A later element of the wrong type: encoding/json keeps what decoded before it.
		`[{"id":"w1","type":"webhook","config":{"headers":[{"key":"Authorization","value":"` + headerSentinel + `","secret":true},5]}}]`,
		// Two spellings of one key: the executor reads one of them; neither may keep the value.
		`[{"id":"w1","type":"webhook","config":{"headers":[],"HEADERS":[{"key":"Authorization","value":"` + headerSentinel + `","secret":true}]}}]`,
	}
	for _, input := range inputs {
		if !executorSendsSentinel(input) {
			t.Fatalf("test input does not exercise the executor: %s", input)
		}
		sanitized, extracted, changed := SplitWebhookHeaderSecrets(input)
		if !changed || strings.Contains(sanitized, headerSentinel) {
			t.Fatalf("input %s\nsanitized %s (changed=%v)", input, sanitized, changed)
		}
		if extracted["w1"][HeaderSecretKey("authorization")] != headerSentinel {
			t.Fatalf("input %s: extracted = %v", input, extracted)
		}
		if executorSendsSentinel(sanitized) {
			t.Fatalf("the executor still reads the value from %s", sanitized)
		}
		// The executor still finds the header, as a secret one to fill from the sealed map.
		var actions []PolicyAction
		if err := json.Unmarshal([]byte(sanitized), &actions); err != nil || len(actions) != 1 || actions[0].ID != "w1" {
			t.Fatalf("sanitized actions do not decode: %v %s", err, sanitized)
		}
		var config notify.WebhookActionConfig
		_ = json.Unmarshal(actions[0].Config, &config)
		if len(config.Headers) == 0 || !config.Headers[0].Secret || config.Headers[0].Value != "" {
			t.Fatalf("sanitized headers = %+v", config.Headers)
		}
	}
}

func executorSendsSentinel(actionsJSON string) bool {
	var actions []PolicyAction
	if err := json.Unmarshal([]byte(actionsJSON), &actions); err != nil {
		return false
	}
	for _, action := range actions {
		if action.Type != "webhook" {
			continue
		}
		var config notify.WebhookActionConfig
		_ = json.Unmarshal(action.Config, &config)
		for _, header := range resolveWebhookHeaders(config.Headers, nil) {
			if header.Secret && header.Value == headerSentinel {
				return true
			}
		}
	}
	return false
}

// A blob this deployment cannot open is an error for a writer, not an empty map to seal over.
func TestOpenPolicySecretsForUpdateRefusesAnUnreadableBlob(t *testing.T) {
	box, err := cryptobox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OpenPolicySecretsForUpdate(box, nil); err != nil || len(got) != 0 {
		t.Fatalf("empty blob = %v, %v", got, err)
	}
	if _, err := OpenPolicySecretsForUpdate(box, []byte("garbage")); !errors.Is(err, ErrPolicySecretsUnreadable) {
		t.Fatalf("garbage blob = %v", err)
	}
	if _, err := OpenPolicySecretsForUpdate(nil, []byte("sealed")); !errors.Is(err, ErrPolicySecretsUnreadable) {
		t.Fatalf("no box = %v", err)
	}
	if got := OpenPolicySecrets(box, []byte("garbage")); got == nil || len(got) != 0 {
		t.Fatalf("readers still get an empty map: %v", got)
	}
}
