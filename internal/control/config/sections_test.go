package config

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestTemporaryMailIsClosedOnlyByADocumentThatSaysSo(t *testing.T) {
	open := TemporaryMail{AcceptNew: true}
	for name, tc := range map[string]struct {
		body string
		want TemporaryMail
	}{
		"no section":            {`{"nodes":[]}`, open},
		"section is null":       {`{"temporary_mail":null}`, open},
		"section says nothing":  {`{"temporary_mail":{}}`, open},
		"accept_new is null":    {`{"temporary_mail":{"accept_new":null,"notice":"维护"}}`, open},
		"accept_new is a word":  {`{"temporary_mail":{"accept_new":"no","notice":"维护"}}`, open},
		"section is a list":     {`{"temporary_mail":[false]}`, open},
		"not JSON":              {`{"temporary_mail":`, open},
		"nothing":               {``, open},
		"open":                  {`{"temporary_mail":{"accept_new":true,"notice":""}}`, open},
		"closed":                {`{"temporary_mail":{"accept_new":false,"notice":"今晚维护"}}`, TemporaryMail{Notice: "今晚维护"}},
		"closed, unknown field": {`{"temporary_mail":{"accept_new":false,"notice":"今晚维护","until":5}}`, TemporaryMail{Notice: "今晚维护"}},
	} {
		if got := ParseTemporaryMail([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestATemporaryMailSectionIsCheckedWithItsRoutesDocument(t *testing.T) {
	validate := func(section any) error {
		return ValidateDocument(Document{Kind: KindRoutes, Body: map[string]any{
			"nodes":          []any{map[string]any{"id": "n1", "region": "cn", "base_origin": "https://a.example.com"}},
			"temporary_mail": section,
		}})
	}
	longest := strings.Repeat("修", MaxNoticeRunes)
	for name, section := range map[string]any{
		"open":                 map[string]any{"accept_new": true},
		"open with a notice":   map[string]any{"accept_new": true, "notice": "已恢复"},
		"closed with a notice": map[string]any{"accept_new": false, "notice": longest},
	} {
		if err := validate(section); err != nil {
			t.Errorf("%s was refused: %v", name, err)
		}
	}
	for name, section := range map[string]any{
		"not an object":      "closed",
		"null":               nil,
		"no accept_new":      map[string]any{"notice": "维护"},
		"accept_new as text": map[string]any{"accept_new": "false", "notice": "维护"},
		"closed, no notice":  map[string]any{"accept_new": false},
		"closed, blank":      map[string]any{"accept_new": false, "notice": " \u3000"},
		"notice not text":    map[string]any{"accept_new": true, "notice": 5},
		"notice too long":    map[string]any{"accept_new": false, "notice": longest + "修"},
		"notice with a link": map[string]any{"accept_new": false, "notice": "见 weixin://pay"},
		"notice of 2 lines":  map[string]any{"accept_new": false, "notice": "维护\n稍后"},
		"line separator":     map[string]any{"accept_new": false, "notice": "维护\u2028稍后"},
		"escape":             map[string]any{"accept_new": false, "notice": "\x1b[2J维护"},
	} {
		if err := validate(section); !errors.Is(err, ErrSchemaInvalid) {
			t.Errorf("%s gave %v, want ErrSchemaInvalid", name, err)
		}
	}
}

// aClientConfig is a document that uses every field.
func aClientConfig() ClientConfig {
	return ClientConfig{
		Schema:    ClientConfigSchema,
		Platforms: map[string]ClientPlatform{"ios": {MinimumBuild: 900}, "macos": {}},
		Switches: []ClientSwitch{
			{Name: "official_translation", Enabled: false},
			{Name: "temporary_mail", Enabled: true, Percentage: 100},
		},
		Notices: []ClientNotice{{
			ID: "n-1", Text: map[string]string{"zh": "今晚 23:00–23:10 维护。", "en": "Maintenance tonight."},
			Audience: "all", StartsAtMs: 1_800_000_000_000, EndsAtMs: 1_800_000_600_000,
		}},
	}
}

func bodyOf(t *testing.T, document ClientConfig) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(encoded, &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestAClientConfigIsAcceptedAndItsEdgesAreRefused(t *testing.T) {
	if err := ValidateDocument(Document{Kind: KindApps, Body: bodyOf(t, aClientConfig())}); err != nil {
		t.Fatalf("a full document was refused: %v", err)
	}
	// Nothing in it is a document too, and its empty parts are written as empty lists: an app that meets null where a
	// list belongs drops the document.
	empty := bodyOf(t, ClientConfig{Schema: ClientConfigSchema})
	if err := ValidateDocument(Document{Kind: KindApps, Body: empty}); err != nil {
		t.Fatalf("an empty document was refused: %v", err)
	}
	if encoded, _ := json.Marshal(ClientConfig{Schema: 1}); strings.Contains(string(encoded), "null") {
		t.Errorf("an empty document is written as %s", encoded)
	}

	many := make([]ClientNotice, maxClientNotices+1)
	for i := range many {
		many[i] = aClientConfig().Notices[0]
		many[i].ID = fmt.Sprint("n-", i)
	}
	for name, change := range map[string]func(*ClientConfig){
		"an unknown schema":        func(c *ClientConfig) { c.Schema = 2 },
		"no schema":                func(c *ClientConfig) { c.Schema = 0 },
		"an unknown platform":      func(c *ClientConfig) { c.Platforms["android"] = ClientPlatform{} },
		"a negative build":         func(c *ClientConfig) { c.Platforms["ios"] = ClientPlatform{MinimumBuild: -1} },
		"an unknown switch":        func(c *ClientConfig) { c.Switches[0].Name = "personal_mail" },
		"a switch given twice":     func(c *ClientConfig) { c.Switches[0].Name = c.Switches[1].Name },
		"a percentage below 0":     func(c *ClientConfig) { c.Switches[0].Percentage = -1 },
		"a percentage above 100":   func(c *ClientConfig) { c.Switches[0].Percentage = 101 },
		"too many notices":         func(c *ClientConfig) { c.Notices = many },
		"a notice without an id":   func(c *ClientConfig) { c.Notices[0].ID = "" },
		"an id that is too long":   func(c *ClientConfig) { c.Notices[0].ID = strings.Repeat("n", 65) },
		"two notices with one id":  func(c *ClientConfig) { c.Notices = append(c.Notices, c.Notices[0]) },
		"a notice without Chinese": func(c *ClientConfig) { delete(c.Notices[0].Text, "zh") },
		"a notice in French":       func(c *ClientConfig) { c.Notices[0].Text["fr"] = "Bonjour" },
		"a notice with a link":     func(c *ClientConfig) { c.Notices[0].Text["en"] = "see https://example.com" },
		"a notice that is long":    func(c *ClientConfig) { c.Notices[0].Text["en"] = strings.Repeat("a", MaxNoticeRunes+1) },
		"an unknown audience":      func(c *ClientConfig) { c.Notices[0].Audience = "ipad" },
		"a notice without a start": func(c *ClientConfig) { c.Notices[0].StartsAtMs = 0 },
		"an end at the start":      func(c *ClientConfig) { c.Notices[0].EndsAtMs = c.Notices[0].StartsAtMs },
	} {
		document := aClientConfig()
		change(&document)
		if err := ValidateDocument(Document{Kind: KindApps, Body: bodyOf(t, document)}); !errors.Is(err, ErrSchemaInvalid) {
			t.Errorf("%s gave %v, want ErrSchemaInvalid", name, err)
		}
	}
	for _, part := range []string{"platforms", "switches", "notices"} {
		for name, change := range map[string]func(map[string]any){
			"missing": func(body map[string]any) { delete(body, part) },
			"null":    func(body map[string]any) { body[part] = nil },
			"text":    func(body map[string]any) { body[part] = "none" },
		} {
			body := bodyOf(t, aClientConfig())
			change(body)
			if err := ValidateDocument(Document{Kind: KindApps, Body: body}); !errors.Is(err, ErrSchemaInvalid) {
				t.Errorf("%s %s gave %v, want ErrSchemaInvalid", part, name, err)
			}
		}
	}
}

// publicSignerFor makes a key from a repeated byte, so a test can hold two different ones.
func publicSignerFor(t *testing.T, fill byte) *PublicSigner {
	t.Helper()
	signer, err := NewPublicSigner(base64.StdEncoding.EncodeToString([]byte(strings.Repeat(string(rune(fill)), 32))))
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func TestAPublicSignatureCoversTheKindTheVersionAndEveryByte(t *testing.T) {
	signer := publicSignerFor(t, 'a')
	key, body := signer.PublicKey(), []byte(`{"schema":1}`)
	signature := signer.Sign(KindApps, 12, body)
	if !VerifyPublic(key, KindApps, 12, body, signature) {
		t.Fatal("a signature did not verify with its own key")
	}
	raw, _ := base64.StdEncoding.DecodeString(signature)
	raw[0] ^= 1
	flipped := base64.StdEncoding.EncodeToString(raw)
	for name, ok := range map[string]bool{
		"another kind":     VerifyPublic(key, KindRoutes, 12, body, signature),
		"another version":  VerifyPublic(key, KindApps, 13, body, signature),
		"one more space":   VerifyPublic(key, KindApps, 12, []byte(`{"schema": 1}`), signature),
		"digit moved over": VerifyPublic(key, KindApps, 1, []byte("2\n"+string(body)), signature),
		"a flipped bit":    VerifyPublic(key, KindApps, 12, body, flipped),
		"no signature":     VerifyPublic(key, KindApps, 12, body, ""),
		"not base64":       VerifyPublic(key, KindApps, 12, body, "***"),
		"another key":      VerifyPublic(publicSignerFor(t, 'b').PublicKey(), KindApps, 12, body, signature),
		"no key":           VerifyPublic("", KindApps, 12, body, signature),
		"half a key":       VerifyPublic(base64.StdEncoding.EncodeToString([]byte("short")), KindApps, 12, body, signature),
	} {
		if ok {
			t.Errorf("%s verified", name)
		}
	}
}

// The app checks these signatures with another library in another language. The same key, document and signature are in
// apple/…/ClientConfigurationTests.swift (theSignatureTheControlPlaneMakes); change them only together.
func TestTheSignatureInstalledAppsAreTestedWith(t *testing.T) {
	signer, err := NewPublicSigner("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := signer.PublicKey(), "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg="; got != want {
		t.Errorf("public key = %s, want %s", got, want)
	}
	got := signer.Sign(KindApps, 7, []byte(`{"schema":1,"platforms":{},"switches":[],"notices":[]}`))
	if want := "5/Zl859S9xGq1cqB46xDYJ0Pah6oZ2KroQ2QWcEWarpiKvzzm8c6+Yjq2YDS/ANPZaei8wBTtKBzX17SKJLsBg=="; got != want {
		t.Errorf("signature = %s, want %s", got, want)
	}
}

func TestAPublicSignerNeedsAWholeSeed(t *testing.T) {
	for _, seed := range []string{
		"", "not base64 at all", base64.StdEncoding.EncodeToString([]byte("16 bytes of seed")),
		base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 64))),
	} {
		if _, err := NewPublicSigner(seed); err == nil {
			t.Errorf("a seed of %d characters was accepted", len(seed))
		} else if seed != "" && strings.Contains(err.Error(), seed) {
			t.Error("the refusal repeats the key")
		}
	}
	// A trailing newline is how a key file ends.
	if _, err := NewPublicSigner(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32))) + "\n"); err != nil {
		t.Errorf("a seed read from a file was refused: %v", err)
	}
}

func publishApps(ctx context.Context, publisher *Publisher, body map[string]any) (SigVersion, error) {
	return publisher.Publish(ctx, PublishInput{
		Kind: KindApps, Body: body, CreatedBy: "ops", DryRun: json.RawMessage(`{"change":"initial"}`), Confirmed: true,
	})
}

func TestAppsArePublishedOnlyWithTheKeyInstalledAppsTrust(t *testing.T) {
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	publisher, store := newConfigFixture(t, now)
	ctx := context.Background()
	if _, err := publishApps(ctx, publisher, bodyOf(t, aClientConfig())); !errors.Is(err, ErrNoPublicKey) {
		t.Fatalf("publishing without the key gave %v, want ErrNoPublicKey", err)
	}
	if len(store.history) != 0 {
		t.Fatal("a document no app can check was stored")
	}
	// The other kinds are for the gateway, which checks the other signature.
	features, err := publisher.Publish(ctx, PublishInput{
		Kind: KindFeatures, Body: map[string]any{"flags": []any{}}, CreatedBy: "ops",
		DryRun: json.RawMessage(`{}`), Confirmed: true,
	})
	if err != nil || features.PublicSignature != "" {
		t.Fatalf("features = %+v, %v; want a version without a public signature", features, err)
	}
}

// TestARollbackOfAnAppsDocumentIsSignedAgain: the version is part of what is signed, so the old signature would not
// verify for the version a rollback publishes, and an app that holds a newer one would refuse the old number.
func TestARollbackOfAnAppsDocumentIsSignedAgain(t *testing.T) {
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	signer := publicSignerFor(t, 'k')
	publisher, err := NewPublisher(newMemConfig(), Config{Signer: stubSigner{}, Public: signer, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := publishApps(ctx, publisher, bodyOf(t, aClientConfig()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishApps(ctx, publisher, bodyOf(t, ClientConfig{Schema: ClientConfigSchema})); err != nil {
		t.Fatal(err)
	}
	again, err := publisher.Rollback(ctx, first.Version, "ops")
	if err != nil {
		t.Fatal(err)
	}
	if again.Version != 3 || string(again.Body) != string(first.Body) {
		t.Fatalf("rollback = version %d, %s; want version 3 with the first body", again.Version, again.Body)
	}
	for _, version := range []SigVersion{first, again} {
		if !VerifyPublic(signer.PublicKey(), KindApps, version.Version, version.Body, version.PublicSignature) {
			t.Errorf("version %d does not verify", version.Version)
		}
	}
	if VerifyPublic(signer.PublicKey(), KindApps, again.Version, again.Body, first.PublicSignature) {
		t.Error("the first version's signature verifies for the rollback")
	}
}
