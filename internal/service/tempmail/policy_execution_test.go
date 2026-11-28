//go:build sqlite_fts5

package tempmail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/ports"
	"nexusmail/internal/provider/notify"
	"nexusmail/internal/repository/sqlite"
	"nexusmail/internal/service/send"
	"nexusmail/internal/storage"
)

type recordingWebhook struct{ cfgs []notify.WebhookActionConfig }

func (f *recordingWebhook) Send(_ context.Context, cfg notify.WebhookActionConfig, _ string) (int, error) {
	f.cfgs = append(f.cfgs, cfg)
	return 200, nil
}

type recordingTelegram struct{ messages []string }

func (f *recordingTelegram) SendMessage(_ context.Context, _ string, _ int64, messageHTML string) error {
	f.messages = append(f.messages, messageHTML)
	return nil
}

type recordingForwarder struct{ inputs []send.ForwardInput }

func (f *recordingForwarder) Forward(_ context.Context, input send.ForwardInput) error {
	f.inputs = append(f.inputs, input)
	return nil
}

// addSeededMessage persists domain+mailbox+message through the real repo so lazy
// share creation can resolve the target row. temp_messages.raw_blob_id carries a
// foreign key, so callers must hand in a real stored blob. It returns the stored
// message with the fields the engine needs (DedupeKey/RawBlobID) re-attached,
// matching what the inbound pipeline hands to the policy queue in production.
func addSeededMessage(t *testing.T, repo *sqlite.Store, blobs *storage.Store, suffix string, digest []byte, blobID int64) domain.TempMessage {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	dom := domain.TempDomain{Domain: suffix + ".test", BaseDomain: suffix + ".test", Kind: "exact", Status: "active"}
	if err := repo.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}
	exp := now + 1800_000
	mb := domain.TempMailbox{DomainID: dom.ID, LocalPart: "p" + suffix, Address: "p" + suffix + "@" + suffix + ".test", ExpiresAt: &exp}
	if err := repo.CreateTempMailbox(ctx, &mb); err != nil {
		t.Fatal(err)
	}
	res, err := repo.IngestTempMessages(ctx, []ports.TempMessageInput{{Message: domain.TempMessage{
		MailboxID:  mb.ID,
		DedupeKey:  digest,
		Recipients: mb.Address,
		Subject:    "policy seed",
		BodyText:   "seeded body",
		RawBlobID:  blobID,
		Ingress:    "webhook",
		ReceivedAt: now,
	}}})
	if err != nil || len(res) == 0 {
		t.Fatalf("ingest: %v", err)
	}
	msg, err := repo.GetTempMessage(ctx, res[0].MessageID)
	if err != nil {
		t.Fatal(err)
	}
	msg.DedupeKey = digest
	msg.RawBlobID = blobID
	return msg
}

func TestPolicyEngineInvalidJSONFailsClosed(t *testing.T) {
	repo, blobStore, _, _ := setupTestServices(t)
	ctx := context.Background()
	box, err := cryptobox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	tg := &recordingTelegram{}
	wh := &recordingWebhook{}
	pe := NewPolicyEngine(repo, repo, repo, nil, blobStore, nil, box, "inst", false)
	pe.telegram = tg
	pe.webhook = wh

	// Broken conditions: the policy must be skipped, not evaluated as an
	// empty match-all list that fires the actions below it.
	badCond := domain.MailPolicy{
		Name: "bad-conditions", Enabled: true, ConditionMode: "all",
		ConditionsJSON: `{oops`,
		ActionsJSON:    `[{"id":"a1","type":"telegram","config":{"chat_ids":[7],"message":"should not run"}}]`,
	}
	if err := repo.CreateMailPolicy(ctx, &badCond); err != nil {
		t.Fatal(err)
	}
	// Broken actions with valid (match-all) conditions: nothing may execute.
	badAct := domain.MailPolicy{
		Name: "bad-actions", Enabled: true, ConditionMode: "all",
		ConditionsJSON: `[]`,
		ActionsJSON:    `{oops`,
	}
	if err := repo.CreateMailPolicy(ctx, &badAct); err != nil {
		t.Fatal(err)
	}

	pe.processMessage(ctx, domain.TempMessage{ID: 1, Recipients: "x@y.test", Subject: "s", ReceivedAt: time.Now().UnixMilli()})

	if len(tg.messages) != 0 || len(wh.cfgs) != 0 {
		t.Fatalf("fail-open: actions executed despite invalid JSON (tg=%v wh=%v)", tg.messages, wh.cfgs)
	}
	logs, err := repo.ListGatewayLogs(ctx, ports.GatewayLogFilter{Module: "policy"})
	if err != nil {
		t.Fatal(err)
	}
	invalid := 0
	for _, l := range logs.Items {
		if l.Status == "invalid" {
			invalid++
		}
	}
	if invalid != 2 {
		t.Fatalf("expected two invalid-policy logs, got %d (%+v)", invalid, logs.Items)
	}
}

func TestPolicyEngineLazyShareCreatedOncePerMessage(t *testing.T) {
	repo, blobStore, _, _ := setupTestServices(t)
	ctx := context.Background()
	box, err := cryptobox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := blobStore.Put(ctx, strings.NewReader("lazy-share-seed-raw"), "durable")
	if err != nil {
		t.Fatal(err)
	}
	msg := addSeededMessage(t, repo, blobStore, "lazyshare", []byte("digest-placeholder"), blob.ID)

	shareSvc := NewShareService(repo, repo, repo, "https://share.test")
	tg := &recordingTelegram{}
	pe := NewPolicyEngine(repo, repo, repo, shareSvc, blobStore, nil, box, "inst", false)
	pe.telegram = tg

	byTemplate := domain.MailPolicy{
		Name: "share-template", Enabled: true, ConditionMode: "all", ConditionsJSON: `[]`,
		ActionsJSON: `[{"id":"s1","type":"telegram","config":{"chat_ids":[1],"message":"新邮件 {{share_url}}"}}]`,
	}
	byFlag := domain.MailPolicy{
		Name: "share-flag", Enabled: true, ConditionMode: "all", ConditionsJSON: `[]`,
		ActionsJSON: `[{"id":"s2","type":"telegram","config":{"chat_ids":[2],"message":"新邮件","include_share_link":true}}]`,
	}
	if err := repo.CreateMailPolicy(ctx, &byTemplate); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateMailPolicy(ctx, &byFlag); err != nil {
		t.Fatal(err)
	}

	pe.processMessage(ctx, msg)

	if len(tg.messages) != 2 {
		t.Fatalf("expected two telegram sends, got %v", tg.messages)
	}
	shares, err := repo.ListPublicShares(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(shares) != 1 {
		t.Fatalf("expected exactly one lazy share for the message, got %d", len(shares))
	}
	tokenA := shareTokenIn(tg.messages[0])
	tokenB := shareTokenIn(tg.messages[1])
	if tokenA == "" || tokenA != tokenB {
		t.Fatalf("both actions must reference the same share token: %q vs %q", tokenA, tokenB)
	}
}

// TestPolicyEngineTelegramShareLinkIsTelegramHTML pins the appended link to the
// markup Telegram accepts. parse_mode=HTML has no <br>: the Bot API refuses the
// whole message with "Unsupported start tag", so ticking include_share_link meant
// the notification was never delivered at all.
func TestPolicyEngineTelegramShareLinkIsTelegramHTML(t *testing.T) {
	repo, blobStore, _, _ := setupTestServices(t)
	ctx := context.Background()
	box, err := cryptobox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := blobStore.Put(ctx, strings.NewReader("share-link-markup-raw"), "durable")
	if err != nil {
		t.Fatal(err)
	}
	msg := addSeededMessage(t, repo, blobStore, "tgmarkup", []byte("digest-placeholder"), blob.ID)
	tg := &recordingTelegram{}
	pe := NewPolicyEngine(repo, repo, repo, NewShareService(repo, repo, repo, "https://share.test"), blobStore, nil, box, "inst", false)
	pe.telegram = tg
	policy := domain.MailPolicy{
		Name: "share-link", Enabled: true, ConditionMode: "all", ConditionsJSON: `[]`,
		ActionsJSON: `[{"id":"t1","type":"telegram","config":{"chat_ids":[1],"message":"新邮件","include_share_link":true}}]`,
	}
	if err := repo.CreateMailPolicy(ctx, &policy); err != nil {
		t.Fatal(err)
	}
	pe.processMessage(ctx, msg)
	if len(tg.messages) != 1 {
		t.Fatalf("expected one telegram send, got %v", tg.messages)
	}
	sent := tg.messages[0]
	if strings.Contains(strings.ToLower(sent), "<br") {
		t.Fatalf("the message carries <br>, which Telegram's HTML mode refuses: %q", sent)
	}
	if !strings.Contains(sent, "\n<a href=\"https://share.test/s/") {
		t.Fatalf("the share link is not on its own line as a Telegram link: %q", sent)
	}
}

func shareTokenIn(s string) string {
	i := strings.Index(s, "/s/")
	if i < 0 {
		return ""
	}
	rest := s[i+3:]
	if j := strings.IndexAny(rest, `"<`); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

func TestPolicyEngineForwardModeShapes(t *testing.T) {
	repo, blobStore, _, _ := setupTestServices(t)
	ctx := context.Background()
	box, err := cryptobox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte("From: sender@remote.test\r\nTo: p.fwdmode@fwdmode.test\r\nSubject: fwd\r\n\r\nbody text\r\n")
	digest := sha256.Sum256(raw)
	blob, err := blobStore.Put(ctx, bytes.NewReader(raw), "durable")
	if err != nil {
		t.Fatal(err)
	}
	msg := addSeededMessage(t, repo, blobStore, "fwdmode", digest[:], blob.ID)

	ff := &recordingForwarder{}
	pe := NewPolicyEngine(repo, repo, repo, nil, blobStore, ff, box, "inst", false)

	inline := domain.MailPolicy{
		Name: "fwd-inline", Enabled: true, ConditionMode: "all", ConditionsJSON: `[]`,
		ActionsJSON: `[{"id":"f1","type":"forward","config":{"account_id":7,"to":["final@elsewhere.test"],"mode":"inline_text"}}]`,
	}
	attach := domain.MailPolicy{
		Name: "fwd-attach", Enabled: true, ConditionMode: "all", ConditionsJSON: `[]`,
		ActionsJSON: `[{"id":"f2","type":"forward","config":{"account_id":7,"to":["final@elsewhere.test"],"mode":"attach_original"}}]`,
	}
	if err := repo.CreateMailPolicy(ctx, &inline); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateMailPolicy(ctx, &attach); err != nil {
		t.Fatal(err)
	}

	pe.processMessage(ctx, msg)

	if len(ff.inputs) != 2 {
		t.Fatalf("expected two forward executions, got %d", len(ff.inputs))
	}
	var withRaw, withoutRaw int
	for _, in := range ff.inputs {
		if len(in.RawRFC822) > 0 {
			withRaw++
			if string(in.RawRFC822) != string(raw) {
				t.Fatalf("attach_original must embed the exact raw bytes: %q", in.RawRFC822)
			}
		} else {
			withoutRaw++
		}
	}
	if withRaw != 1 || withoutRaw != 1 {
		t.Fatalf("mode must gate the .eml attachment: attach=%d inline=%d", withRaw, withoutRaw)
	}
}
