//go:build sqlite_fts5

package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"nexusmail/internal/domain"
	"nexusmail/internal/service/tempmail"
)

// Worthless sentinels: if either shows up anywhere but the sealed blob, a secret
// header value leaked.
const (
	inlineHeaderSentinel = "sentinel-inline-header-7f3a9c"
	sealedHeaderSentinel = "sentinel-sealed-header-51be02"
)

func webhookActionsWithSecretHeaders(inlineValue string) []map[string]any {
	return []map[string]any{{
		"id":   "hook-1",
		"type": "webhook",
		"config": map[string]any{
			"url":    "https://hooks.example.test/in",
			"method": "POST",
			"headers": []map[string]any{
				{"key": "Authorization", "value": inlineValue, "secret": true},
				{"key": "X-Api-Key", "value": "", "secret": true},
				{"key": "X-Plain", "value": "plain-visible", "secret": false},
			},
			"timeout_ms": 5000,
		},
	}}
}

// captureLogs routes slog into a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buffer, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buffer
}

func assertNoSentinel(t *testing.T, where string, data []byte) {
	t.Helper()
	for _, sentinel := range []string{inlineHeaderSentinel, sealedHeaderSentinel} {
		if bytes.Contains(data, []byte(sentinel)) {
			t.Fatalf("%s contains secret header value %q", where, sentinel)
		}
	}
}

// TestPolicySecretHeadersNeverLeaveTheSealedBlob is S11 of review round 2: a
// header marked secret was stored in plaintext actions_json and returned to
// every policy reader, and the header_secrets reference OpenAPI describes was
// not implemented. Both ways of submitting a value are covered: inline in
// actions_json with "secret": true, and secrets.<action>.header_secrets.
func TestPolicySecretHeadersNeverLeaveTheSealedBlob(t *testing.T) {
	logs := captureLogs(t)
	f := setupGateway(t)

	created := f.do(http.MethodPost, "/api/v1/gateway/policies", map[string]any{
		"name":         "hook",
		"actions_json": webhookActionsWithSecretHeaders(inlineHeaderSentinel),
		"secrets": map[string]any{
			"hook-1": map[string]any{"header_secrets": map[string]string{"x-api-key": sealedHeaderSentinel}},
		},
	})
	if created.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", created.Code, created.Body.String())
	}
	assertNoSentinel(t, "create response", created.Body.Bytes())
	if !strings.Contains(created.Body.String(), "plain-visible") {
		t.Fatalf("a non-secret header was dropped: %s", created.Body.String())
	}
	policy := decodeBody[policyResponseJSON](t, created)
	if !policy.SecretConfigured {
		t.Fatal("secret_configured is false after storing two header secrets")
	}

	got := f.do(http.MethodGet, fmt.Sprintf("/api/v1/gateway/policies/%d", policy.ID), nil)
	assertNoSentinel(t, "get response", got.Body.Bytes())
	list := f.do(http.MethodGet, "/api/v1/gateway/policies", nil)
	assertNoSentinel(t, "list response", list.Body.Bytes())

	// The executor's view: both values are sealed under the action.
	stored, err := f.repo.GetMailPolicy(context.Background(), policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertNoSentinel(t, "stored actions_json", []byte(stored.ActionsJSON))
	sealed := tempmail.OpenPolicySecrets(f.server.gateway.Box, stored.SecretsCiphertext)
	if sealed["hook-1"][tempmail.HeaderSecretKey("Authorization")] != inlineHeaderSentinel ||
		sealed["hook-1"][tempmail.HeaderSecretKey("X-Api-Key")] != sealedHeaderSentinel {
		t.Fatalf("sealed map = %v", sealed)
	}

	// A rename keeps both; an empty header_secrets value clears just that one.
	patch := jsonRequest(t, http.MethodPatch, fmt.Sprintf("/api/v1/gateway/policies/%d", policy.ID), map[string]any{
		"name":    "renamed",
		"secrets": map[string]any{"hook-1": map[string]any{"header_secrets": map[string]string{"Authorization": ""}}},
	})
	patch.Header.Set("If-Match", strconv.Itoa(policy.Revision))
	patched := f.doRaw(patch)
	if patched.Code != http.StatusOK {
		t.Fatalf("patch = %d: %s", patched.Code, patched.Body.String())
	}
	assertNoSentinel(t, "patch response", patched.Body.Bytes())
	stored, err = f.repo.GetMailPolicy(context.Background(), policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	sealed = tempmail.OpenPolicySecrets(f.server.gateway.Box, stored.SecretsCiphertext)
	if _, ok := sealed["hook-1"][tempmail.HeaderSecretKey("Authorization")]; ok {
		t.Fatalf("an empty header_secrets value did not clear it: %v", sealed)
	}
	if sealed["hook-1"][tempmail.HeaderSecretKey("X-Api-Key")] != sealedHeaderSentinel {
		t.Fatalf("a rename lost the other header secret: %v", sealed)
	}

	// Removing the header from the action removes its sealed value too.
	updated := decodeBody[policyResponseJSON](t, patched)
	patch = jsonRequest(t, http.MethodPatch, fmt.Sprintf("/api/v1/gateway/policies/%d", policy.ID), map[string]any{
		"actions_json": []map[string]any{{"id": "hook-1", "type": "webhook", "config": map[string]any{"url": "https://hooks.example.test/in"}}},
	})
	patch.Header.Set("If-Match", strconv.Itoa(updated.Revision))
	if response := f.doRaw(patch); response.Code != http.StatusOK {
		t.Fatalf("patch without headers = %d: %s", response.Code, response.Body.String())
	}
	stored, err = f.repo.GetMailPolicy(context.Background(), policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sealed := tempmail.OpenPolicySecrets(f.server.gateway.Box, stored.SecretsCiphertext); len(sealed) != 0 {
		t.Fatalf("header secrets outlived their headers: %v", sealed)
	}

	// Nothing in the database files or the log, WAL included.
	dbFiles, _ := filepath.Glob(filepath.Join(filepath.Dir(f.blobDir), "mail.db*"))
	if len(dbFiles) == 0 {
		t.Fatal("no database files found to inspect")
	}
	for _, path := range dbFiles {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		assertNoSentinel(t, filepath.Base(path), data)
	}
	assertNoSentinel(t, "log output", logs.Bytes())
}

// TestPolicyResponseHidesLegacyInlineHeaderValue covers a row written before
// header values were sealed: until the startup migration seals it, reads must
// not return it.
func TestPolicyResponseHidesLegacyInlineHeaderValue(t *testing.T) {
	f := setupGateway(t)
	actions, err := json.Marshal(webhookActionsWithSecretHeaders(inlineHeaderSentinel))
	if err != nil {
		t.Fatal(err)
	}
	legacy := legacyPolicy(string(actions))
	if err := f.repo.CreateMailPolicy(context.Background(), &legacy); err != nil {
		t.Fatal(err)
	}
	got := f.do(http.MethodGet, fmt.Sprintf("/api/v1/gateway/policies/%d", legacy.ID), nil)
	if got.Code != http.StatusOK {
		t.Fatalf("get = %d: %s", got.Code, got.Body.String())
	}
	assertNoSentinel(t, "get response", got.Body.Bytes())
	assertNoSentinel(t, "list response", f.do(http.MethodGet, "/api/v1/gateway/policies", nil).Body.Bytes())
}

func legacyPolicy(actions string) domain.MailPolicy {
	return domain.MailPolicy{Name: "legacy", Enabled: true, ConditionMode: "all", ConditionsJSON: "[]", ActionsJSON: actions}
}

// Review round 3, S11: a policy whose sealed secrets do not open with this deployment's key keeps its ciphertext. A
// rename does not touch it; a write that would reseal is refused with a stable code and changes nothing.
func TestAnUnreadableSecretsBlobIsNeverSealedOver(t *testing.T) {
	f := setupGateway(t)
	legacy := legacyPolicy(`[{"id":"hook-1","type":"webhook","config":{"url":"https://hooks.example.test/in"}}]`)
	legacy.SecretsCiphertext = []byte("sealed-with-another-key")
	if err := f.repo.CreateMailPolicy(context.Background(), &legacy); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/v1/gateway/policies/%d", legacy.ID)
	stored, err := f.repo.GetMailPolicy(context.Background(), legacy.ID)
	if err != nil {
		t.Fatal(err)
	}

	rename := jsonRequest(t, http.MethodPatch, path, map[string]any{"name": "renamed"})
	rename.Header.Set("If-Match", strconv.Itoa(stored.Revision))
	if response := f.doRaw(rename); response.Code != http.StatusOK {
		t.Fatalf("rename = %d: %s", response.Code, response.Body.String())
	}
	stored, err = f.repo.GetMailPolicy(context.Background(), legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Name != "renamed" || string(stored.SecretsCiphertext) != "sealed-with-another-key" {
		t.Fatalf("after a rename: name %q, ciphertext %q", stored.Name, stored.SecretsCiphertext)
	}

	reseal := jsonRequest(t, http.MethodPatch, path, map[string]any{
		"secrets": map[string]any{"hook-1": map[string]any{"webhook_secret": "fresh"}},
	})
	reseal.Header.Set("If-Match", strconv.Itoa(stored.Revision))
	response := f.doRaw(reseal)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "policy_secrets_unreadable") {
		t.Fatalf("reseal = %d: %s", response.Code, response.Body.String())
	}
	after, err := f.repo.GetMailPolicy(context.Background(), legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if string(after.SecretsCiphertext) != "sealed-with-another-key" || after.Revision != stored.Revision {
		t.Fatalf("a refused write changed the policy: revision %d -> %d, ciphertext %q", stored.Revision, after.Revision, after.SecretsCiphertext)
	}
}
