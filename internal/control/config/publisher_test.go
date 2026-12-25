package config

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// The tests here are mostly about refusals: configuration that would execute, configuration that would reach a
// private address, and a rollout that would move a resource which already exists.

// memConfig implements Store.
type memConfig struct {
	versions map[Kind]SigVersion
	history  map[int64]SigVersion
	acks     map[int64][]string
}

func newMemConfig() *memConfig {
	return &memConfig{versions: map[Kind]SigVersion{}, history: map[int64]SigVersion{}, acks: map[int64][]string{}}
}

func (m *memConfig) CurrentVersion(_ context.Context, kind Kind) (SigVersion, error) {
	version, ok := m.versions[kind]
	if !ok {
		return SigVersion{}, ErrVersionNotFound
	}
	return version, nil
}

func (m *memConfig) SaveVersion(_ context.Context, version SigVersion) error {
	m.versions[version.Kind] = version
	m.history[version.Version] = version
	return nil
}

func (m *memConfig) LatestVersionNumber(context.Context) (int64, error) {
	var latest int64
	for number := range m.history {
		latest = max(latest, number)
	}
	return latest, nil
}

func (m *memConfig) Version(_ context.Context, version int64) (SigVersion, error) {
	record, ok := m.history[version]
	if !ok {
		return SigVersion{}, ErrVersionNotFound
	}
	return record, nil
}

func (m *memConfig) RecordACK(_ context.Context, nodeID string, version int64, _ int64) error {
	m.acks[version] = append(m.acks[version], nodeID)
	return nil
}

func (m *memConfig) ACKs(_ context.Context, version int64) ([]string, error) {
	return m.acks[version], nil
}

// stubSigner signs deterministically.
type stubSigner struct{}

func (stubSigner) Sign(version int64, body []byte) (string, error) {
	return "sig-" + string(rune('0'+version%10)) + "-" + string(rune('0'+len(body)%10)), nil
}

func newConfigFixture(t *testing.T, now time.Time) (*Publisher, *memConfig) {
	t.Helper()
	store := newMemConfig()
	publisher, err := NewPublisher(store, Config{Signer: stubSigner{}, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("new publisher: %v", err)
	}
	return publisher, store
}

// TestConfigurationCannotCarryExecutableContent is §14.7's "不支持任意 JS/Go/正则执行规则". A script, an
// expression or a regular expression in a document must be refused, including when nested.
func TestConfigurationCannotCarryExecutableContent(t *testing.T) {
	for _, key := range []string{"script", "expression", "regex", "code", "handler", "exec", "template"} {
		body := map[string]any{
			"flags": []any{map[string]any{
				"name":  "a_flag",
				"value": true,
				// Nested one level down, which is where a script would be hidden.
				"nested": map[string]any{key: "process.exit(1)"},
			}},
		}
		err := ValidateDocument(Document{Kind: KindFeatures, Body: body})
		if !errors.Is(err, ErrScriptNotAllowed) {
			t.Errorf("key %q gave %v, want ErrScriptNotAllowed", key, err)
		}
	}
}

// TestAFlagValueMustBeAScalar: an object or array value would be a place to put behaviour.
func TestAFlagValueMustBeAScalar(t *testing.T) {
	body := map[string]any{
		"flags": []any{map[string]any{"name": "x", "value": map[string]any{"do": "something"}}},
	}
	if err := ValidateDocument(Document{Kind: KindFeatures, Body: body}); !errors.Is(err, ErrSchemaInvalid) {
		t.Fatalf("err = %v, want ErrSchemaInvalid", err)
	}
}

// TestPrivateAndMetadataURLsAreRefused is §15.5's SSRF coverage, including the alternate representations a
// parser might accept.
func TestPrivateAndMetadataURLsAreRefused(t *testing.T) {
	unsafe := []string{
		"http://127.0.0.1/hook",
		"http://localhost/hook",
		"http://10.0.0.5/hook",
		"http://192.168.1.1/hook",
		"http://172.16.0.1/hook",
		"http://169.254.169.254/latest/meta-data/", // the cloud metadata endpoint
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://[::1]/hook",
		"http://[fd00::1]/hook",
		"http://2130706433/hook", // 127.0.0.1 as a single decimal
		"http://0x7f.1/hook",     // 127.0.0.1 in hex
		"http://0177.0.0.1/hook", // 127.0.0.1 in octal
		"http://100.64.0.1/hook", // carrier-grade NAT
		"file:///etc/passwd",
		"gopher://127.0.0.1/",
	}
	for _, raw := range unsafe {
		if err := CheckOutboundURL(raw); !errors.Is(err, ErrUnsafeURL) {
			t.Errorf("CheckOutboundURL(%q) = %v, want ErrUnsafeURL", raw, err)
		}
	}
}

// TestPublicURLsAreAccepted: the guard must not refuse everything, or it would be turned off.
func TestPublicURLsAreAccepted(t *testing.T) {
	for _, raw := range []string{
		"https://ingress.example.com/hook",
		"https://203.0.113.10/hook",
		"https://[2606:4700::1111]/hook",
	} {
		if err := CheckOutboundURL(raw); err != nil {
			t.Errorf("CheckOutboundURL(%q) = %v, want nil", raw, err)
		}
	}
}

// TestAnAlertChannelWithAPrivateTargetIsRefusedAtPublication: the check happens when the document is validated,
// so an unsafe endpoint cannot be published and then used by a node that trusts the config.
func TestAnAlertChannelWithAPrivateTargetIsRefusedAtPublication(t *testing.T) {
	body := map[string]any{
		"channels": []any{map[string]any{"name": "ops", "target": "http://169.254.169.254/hook"}},
	}
	if err := ValidateDocument(Document{Kind: KindAlerts, Body: body}); !errors.Is(err, ErrSchemaInvalid) {
		t.Fatalf("err = %v, want ErrSchemaInvalid", err)
	}
}

// TestARouteNodeOriginIsChecked: a node entry pointing at a private address would be handed to every node.
func TestARouteNodeOriginIsChecked(t *testing.T) {
	body := map[string]any{
		"nodes": []any{map[string]any{"id": "n1", "region": "eu", "base_origin": "http://10.0.0.1"}},
	}
	if err := ValidateDocument(Document{Kind: KindRoutes, Body: body}); !errors.Is(err, ErrSchemaInvalid) {
		t.Fatalf("err = %v, want ErrSchemaInvalid", err)
	}
}

// TestALiteralSecretIsRefused: every installed app reads an apps document without signing in, so it holds the fields it
// is made of and nothing else. A secret, an address or any other key somebody adds is refused, not published.
func TestALiteralSecretIsRefused(t *testing.T) {
	document := func() map[string]any {
		return map[string]any{"schema": 1, "platforms": map[string]any{}, "switches": []any{}, "notices": []any{}}
	}
	if err := ValidateDocument(Document{Kind: KindApps, Body: document()}); err != nil {
		t.Fatalf("a document that says nothing was refused: %v", err)
	}
	for key, value := range map[string]any{
		"secret":      "sk-live-abcdef",
		"api_key":     "secretref:apns-key-1",
		"endpoint":    "https://api.example.com",
		"apps":        []any{map[string]any{"bundle_id": "com.example"}},
		"description": "a note to nobody",
	} {
		body := document()
		body[key] = value
		if err := ValidateDocument(Document{Kind: KindApps, Body: body}); !errors.Is(err, ErrSchemaInvalid) {
			t.Errorf("%s at the top gave %v, want ErrSchemaInvalid", key, err)
		}
		body = document()
		body["switches"] = []any{map[string]any{"name": "temporary_mail", "enabled": true, "percentage": 100, key: value}}
		if err := ValidateDocument(Document{Kind: KindApps, Body: body}); !errors.Is(err, ErrSchemaInvalid) {
			t.Errorf("%s inside a switch gave %v, want ErrSchemaInvalid", key, err)
		}
	}
}

// TestAKeyIsRefusedByItsWordsNotItsLetters: "description" contains the letters of "script" and names nothing to run.
func TestAKeyIsRefusedByItsWordsNotItsLetters(t *testing.T) {
	validate := func(key string) error {
		return ValidateDocument(Document{Kind: KindFeatures, Body: map[string]any{
			"flags": []any{map[string]any{"name": "a_flag", "value": true, key: "text"}},
		}})
	}
	for _, key := range []string{"description", "subscription_note", "manuscript", "barcode", "medieval", "contemplate"} {
		if err := validate(key); err != nil {
			t.Errorf("%q was refused: %v", key, err)
		}
	}
	for _, key := range []string{
		"script", "scripts", "Script", "post_script", "post-script", "script.body", "script2", "postScript", "PostScript",
		"evalExpression", "javascript", "JavaScript", "SQLQuery", "runSQL", "error_code", "ERROR_CODE", "onEventHandler",
	} {
		if err := validate(key); !errors.Is(err, ErrScriptNotAllowed) {
			t.Errorf("%q gave %v, want ErrScriptNotAllowed", key, err)
		}
	}
}

// TestABudgetPolicyCannotDeleteContent: §14.7 forbids reaching a threshold by deleting mail silently.
func TestABudgetPolicyCannotDeleteContent(t *testing.T) {
	body := map[string]any{
		"monthly_budget_minor": 50000,
		"threshold_policy":     "delete_oldest",
	}
	if err := ValidateDocument(Document{Kind: KindBudgets, Body: body}); !errors.Is(err, ErrSchemaInvalid) {
		t.Fatalf("err = %v, want ErrSchemaInvalid", err)
	}
	// The two acceptable policies are accepted.
	for _, policy := range []string{"refuse_new", "alert_only"} {
		ok := map[string]any{"monthly_budget_minor": 50000, "threshold_policy": policy}
		if err := ValidateDocument(Document{Kind: KindBudgets, Body: ok}); err != nil {
			t.Errorf("policy %q was refused: %v", policy, err)
		}
	}
}

// TestPublishingRequiresADryRunAndAConfirmation is §17.3's sequence made enforceable.
func TestPublishingRequiresADryRunAndAConfirmation(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	publisher, _ := newConfigFixture(t, now)
	ctx := context.Background()
	body := map[string]any{"flags": []any{map[string]any{"name": "x", "value": true}}}

	// No dry run.
	if _, err := publisher.Publish(ctx, PublishInput{Kind: KindFeatures, Body: body, CreatedBy: "ops", Confirmed: true}); !errors.Is(err, ErrACKRequired) {
		t.Errorf("no dry run: %v, want ErrACKRequired", err)
	}
	// A dry run but no confirmation.
	if _, err := publisher.Publish(ctx, PublishInput{Kind: KindFeatures, Body: body, CreatedBy: "ops", DryRun: json.RawMessage(`{}`)}); !errors.Is(err, ErrACKRequired) {
		t.Errorf("no confirmation: %v, want ErrACKRequired", err)
	}
	// Both.
	published, err := publisher.Publish(ctx, PublishInput{
		Kind: KindFeatures, Body: body, CreatedBy: "ops", DryRun: json.RawMessage(`{"change":"initial"}`), Confirmed: true,
	})
	if err != nil {
		t.Fatalf("a well-formed publish was refused: %v", err)
	}
	if published.Version != 1 || published.Signature == "" {
		t.Errorf("published = %+v, want version 1 with a signature", published)
	}
}

// 2026-12-01 R39: version numbers are unique across kinds. Counted per kind, the first budgets document
// after features version 1 was given version 1 again, which the table's primary key refuses.
func TestTheFirstVersionOfASecondKindGetsTheNextNumber(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	publisher, _ := newConfigFixture(t, now)
	ctx := context.Background()
	publish := func(kind Kind, body map[string]any) SigVersion {
		t.Helper()
		published, err := publisher.Publish(ctx, PublishInput{
			Kind: kind, Body: body, CreatedBy: "ops", DryRun: json.RawMessage(`{"change":"initial"}`), Confirmed: true,
		})
		if err != nil {
			t.Fatalf("publish %s: %v", kind, err)
		}
		return published
	}
	features := publish(KindFeatures, map[string]any{"flags": []any{map[string]any{"name": "x", "value": true}}})
	budgets := publish(KindBudgets, map[string]any{"monthly_budget_minor": 50000, "threshold_policy": "alert_only"})
	again := publish(KindFeatures, map[string]any{"flags": []any{map[string]any{"name": "x", "value": false}}})
	if features.Version != 1 || budgets.Version != 2 || again.Version != 3 {
		t.Fatalf("versions = %d, %d, %d; want 1, 2, 3", features.Version, budgets.Version, again.Version)
	}
}

// TestDryRunReportsTheChangeAndThatExistingResourcesDoNotMove is the acceptance criterion about route changes.
func TestDryRunReportsTheChangeAndThatExistingResourcesDoNotMove(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	publisher, _ := newConfigFixture(t, now)
	ctx := context.Background()

	first := map[string]any{"nodes": []any{map[string]any{"id": "n1", "region": "eu", "base_origin": "https://a.example.com"}}}
	if _, err := publisher.Publish(ctx, PublishInput{
		Kind: KindRoutes, Body: first, CreatedBy: "ops", DryRun: json.RawMessage(`{"change":"initial"}`), Confirmed: true,
	}); err != nil {
		t.Fatalf("publish first: %v", err)
	}

	second := map[string]any{"nodes": []any{
		map[string]any{"id": "n1", "region": "eu", "base_origin": "https://a.example.com"},
		map[string]any{"id": "n2", "region": "us", "base_origin": "https://b.example.com"},
	}}
	impact, err := publisher.DryRun(ctx, KindRoutes, second)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	// The estimate states that a route change does not relocate a mailbox that already exists.
	if impact["existing_resources_moved"] != false {
		t.Errorf("the estimate claims existing resources move: %v", impact["existing_resources_moved"])
	}
	if note, _ := impact["existing_resources_note"].(string); !strings.Contains(note, "keep") {
		t.Errorf("the note does not say existing resources keep their node: %q", note)
	}
	// And it is labelled an estimate.
	if impact["is_estimate"] != true {
		t.Error("the dry run does not label itself an estimate")
	}
}

// TestCohortIsStableAndNotAFingerprint is §14.7's "稳定随机 cohort,不用永久硬件指纹".
func TestCohortIsStableAndNotAFingerprint(t *testing.T) {
	cohort := Cohort{Percentage: 25, SubjectKind: "gateway"}
	// The same subject always lands in the same bucket, on every computation.
	first := cohort.Includes("gateway-42")
	for range 10 {
		if cohort.Includes("gateway-42") != first {
			t.Fatal("the cohort is not stable for one subject")
		}
	}
	// The extremes are unconditional.
	if !(Cohort{Percentage: 100, SubjectKind: "gateway"}).Includes("anything") {
		t.Error("a 100% cohort excluded a subject")
	}
	if (Cohort{Percentage: 0, SubjectKind: "gateway"}).Includes("anything") {
		t.Error("a 0% cohort included a subject")
	}
	// And the selection is over a subject, not a device: passing a device id is the mistake the API's
	// SubjectKind names prevent, and an unknown kind is refused.
	if err := (Cohort{Percentage: 10, SubjectKind: "device"}).Validate(); !errors.Is(err, ErrGradualInvalid) {
		t.Errorf("a device subject kind gave %v, want ErrGradualInvalid", err)
	}
}

// TestCohortPercentageIsBounded.
func TestCohortPercentageIsBounded(t *testing.T) {
	for _, percentage := range []int{-1, 101} {
		if err := (Cohort{Percentage: percentage, SubjectKind: "gateway"}).Validate(); !errors.Is(err, ErrGradualInvalid) {
			t.Errorf("percentage %d gave %v, want ErrGradualInvalid", percentage, err)
		}
	}
}

// TestACKOfASupersededVersionIsRefused: the fleet's reported state must not describe a version nobody runs.
func TestACKOfASupersededVersionIsRefused(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	publisher, _ := newConfigFixture(t, now)
	ctx := context.Background()
	body := func(origin string) map[string]any {
		return map[string]any{"nodes": []any{map[string]any{"id": "n1", "region": "eu", "base_origin": origin}}}
	}

	if _, err := publisher.Publish(ctx, PublishInput{Kind: KindRoutes, Body: body("https://a.example.com"), CreatedBy: "ops", DryRun: json.RawMessage(`{}`), Confirmed: true}); err != nil {
		t.Fatalf("first: %v", err)
	}
	second, err := publisher.Publish(ctx, PublishInput{Kind: KindRoutes, Body: body("https://b.example.com"), CreatedBy: "ops", DryRun: json.RawMessage(`{}`), Confirmed: true})
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if err := publisher.ACK(ctx, "node-1", 1); !errors.Is(err, ErrVersionSuperseded) {
		t.Fatalf("an ack of a superseded version gave %v, want ErrVersionSuperseded", err)
	}
	if err := publisher.ACK(ctx, "node-1", second.Version); err != nil {
		t.Fatalf("an ack of the current version was refused: %v", err)
	}
}

// TestRollbackPublishesForwardRatherThanRewritingHistory: a rollback keeps every version readable.
func TestRollbackPublishesForwardRatherThanRewritingHistory(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	publisher, store := newConfigFixture(t, now)
	ctx := context.Background()
	body := func(origin string) map[string]any {
		return map[string]any{"nodes": []any{map[string]any{"id": "n1", "region": "eu", "base_origin": origin}}}
	}

	first, err := publisher.Publish(ctx, PublishInput{Kind: KindRoutes, Body: body("https://a.example.com"), CreatedBy: "ops", DryRun: json.RawMessage(`{}`), Confirmed: true})
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if _, err := publisher.Publish(ctx, PublishInput{Kind: KindRoutes, Body: body("https://b.example.com"), CreatedBy: "ops", DryRun: json.RawMessage(`{}`), Confirmed: true}); err != nil {
		t.Fatalf("second: %v", err)
	}
	rolledBack, err := publisher.Rollback(ctx, first.Version, "ops")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	// The rollback is a new version, so the history still contains both earlier ones.
	if rolledBack.Version != 3 {
		t.Errorf("rollback version = %d, want 3", rolledBack.Version)
	}
	for _, version := range []int64{1, 2, 3} {
		if _, err := store.Version(ctx, version); err != nil {
			t.Errorf("version %d is no longer readable: %v", version, err)
		}
	}
	// And its body is the first version's.
	if !strings.Contains(string(rolledBack.Body), "https://a.example.com") {
		t.Errorf("the rollback body is %s, want the first version's", rolledBack.Body)
	}
}

// TestAnInitialPublicationReportsItselfAsSuch.
func TestAnInitialPublicationReportsItselfAsSuch(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	publisher, _ := newConfigFixture(t, now)
	impact, err := publisher.DryRun(context.Background(), KindFeatures, map[string]any{
		"flags": []any{map[string]any{"name": "x", "value": true}},
	})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if impact["change"] != "initial publication" {
		t.Errorf("change = %v, want an initial publication", impact["change"])
	}
}

// TestNodeTokensAreBoundToTheirNode: a token cannot be used by another node.
func TestNodeTokensAreBoundToTheirNode(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	token := NewNodeToken(secret, "node-1")
	if !VerifyNodeToken(secret, "node-1", token) {
		t.Fatal("a node's own token did not verify")
	}
	if VerifyNodeToken(secret, "node-2", token) {
		t.Fatal("a token verified for another node")
	}
	if VerifyNodeToken([]byte("another-secret-another-secret-1234"), "node-1", token) {
		t.Fatal("a token verified under another key")
	}
}

// TestThePublisherRequiresASigner: an unsigned version cannot be verified by a node.
func TestThePublisherRequiresASigner(t *testing.T) {
	if _, err := NewPublisher(newMemConfig(), Config{}); err == nil {
		t.Fatal("a publisher was built without a signer")
	}
	if _, err := NewPublisher(nil, Config{Signer: stubSigner{}}); err == nil {
		t.Fatal("a publisher was built without a store")
	}
}

// TestResolvedAddrGuardCoversRebinding: the URL check cannot see a name that resolves differently at fetch
// time, so the guard exists as a separate obligation.
func TestResolvedAddrGuardCoversRebinding(t *testing.T) {
	private := netip.MustParseAddr("10.0.0.1")
	if err := ResolvedAddrGuard(private); !errors.Is(err, ErrUnsafeURL) {
		t.Fatalf("err = %v, want ErrUnsafeURL for a rebound private address", err)
	}
	public := netip.MustParseAddr("203.0.113.10")
	if err := ResolvedAddrGuard(public); err != nil {
		t.Fatalf("a public address was refused: %v", err)
	}
}
