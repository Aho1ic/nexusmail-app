//go:build sqlite_fts5

package http

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/domain"
	nexusmail "nexusmail/internal/mail"
	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/service/tempmail"
)

// gatewayFixture is the embedded gateway behind the v1 routes, with one active
// domain and one labelled mailbox on it.
type gatewayFixture struct {
	*harness
	mailbox domain.TempMailbox
	shares  *tempmail.ShareService
}

func setupGateway(t *testing.T) *gatewayFixture {
	t.Helper()
	h := setupInboundHarness(t)
	box, err := cryptobox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	shares := tempmail.NewShareService(h.repo, h.repo, h.repo, "http://localhost:13737")
	h.server.gateway.PolicyRepo = h.repo
	h.server.gateway.ShareRepo = h.repo
	h.server.gateway.ShareService = shares
	h.server.gateway.Box = box
	h.server.gateway.Verifier = tempmail.NewDomainVerifier(h.repo, h.repo, nil, nil, tempmail.VerifierConfig{})
	ctx := context.Background()
	dom := domain.TempDomain{Domain: "contract.test", BaseDomain: "contract.test", Kind: "exact", Status: "active", SupportsSingle: true}
	if err := h.repo.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(30 * time.Minute).UnixMilli()
	mailbox := domain.TempMailbox{DomainID: dom.ID, LocalPart: "rcpt", Address: "rcpt@contract.test", Label: "私人备注：银行注册专用", ExpiresAt: &exp}
	if err := h.repo.CreateTempMailbox(ctx, &mailbox); err != nil {
		t.Fatal(err)
	}
	return &gatewayFixture{harness: h, mailbox: mailbox, shares: shares}
}

// deliver stores one message with an attachment through the inbound pipeline.
func (f *gatewayFixture) deliver(t *testing.T) domain.TempMessage {
	t.Helper()
	raw, err := nexusmail.Compose(nexusmail.Outgoing{
		From: mail.Address{Address: "sender@example.com"}, To: []mail.Address{{Address: f.mailbox.Address}},
		Subject: "with attachment", BodyText: "see attached",
		Attachments: []nexusmail.OutgoingAttachment{{Filename: "a.txt", ContentType: "text/plain", Data: strings.NewReader("attachment bytes")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	results, err := f.server.gateway.InboundPipe.Accept(context.Background(), tempmail.InboundEnvelope{From: "sender@example.com", To: []string{f.mailbox.Address}, Ingress: "webhook"}, bytes.NewReader(raw))
	if err != nil || len(results) != 1 {
		t.Fatalf("deliver: %v %+v", err, results)
	}
	message, err := f.repo.GetTempMessage(context.Background(), results[0].MessageID)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func (f *gatewayFixture) share(t *testing.T, kind string, target int64) string {
	t.Helper()
	created, err := f.shares.CreateShare(context.Background(), tempmail.CreateShareInput{Kind: kind, TargetID: target})
	if err != nil {
		t.Fatal(err)
	}
	return created.ShareURL[strings.LastIndex(created.ShareURL, "/")+1:]
}

// TestPublicMailboxShareShowsOnlyWhatTheVisitorNeeds is the anonymous half of the
// mailbox share. It answered with the whole TempMailbox row, so the owner's private
// label — written for the owner, often naming the service the address was made for
// — went to anyone holding the link, along with its source and extension history.
func TestPublicMailboxShareShowsOnlyWhatTheVisitorNeeds(t *testing.T) {
	f := setupGateway(t)
	token := f.share(t, "temp_mailbox", f.mailbox.ID)
	response := f.plain(http.MethodGet, "/api/v1/public/shares/"+token)
	if response.Code != http.StatusOK {
		t.Fatalf("public share = %d: %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "私人备注") {
		t.Fatalf("the mailbox's private label reached an anonymous visitor: %s", response.Body.String())
	}
	var view struct {
		Kind    string         `json:"kind"`
		Mailbox map[string]any `json:"mailbox"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Kind != "temp_mailbox" || view.Mailbox["address"] != f.mailbox.Address || view.Mailbox["expires_at"] == nil {
		t.Fatalf("the share lost what the visitor needs: %s", response.Body.String())
	}
	for _, private := range []string{"label", "source", "extend_count", "domain_id", "local_part"} {
		if _, ok := view.Mailbox[private]; ok {
			t.Errorf("the public mailbox carries %q: %s", private, response.Body.String())
		}
	}
}

// TestPublicAttachmentDownloadWritesNothing pins spec G6.3: a public endpoint does not
// write rows. The download looked the raw blob up through GetBlob, which touches
// last_accessed_at under writeMu — so every anonymous request took the write lock
// and contended with IMAP ingest.
func TestPublicAttachmentDownloadWritesNothing(t *testing.T) {
	f := setupGateway(t)
	message := f.deliver(t)
	token := f.share(t, "temp_message", message.ID)
	database, err := sql.Open("sqlite3", "file:"+filepath.Join(filepath.Dir(f.blobDir), "mail.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	touched := func() int64 {
		var at int64
		if err := database.QueryRow("SELECT last_accessed_at FROM blob_objects WHERE id = (SELECT raw_blob_id FROM temp_messages WHERE id = ?)", message.ID).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	before := touched()
	time.Sleep(5 * time.Millisecond)
	response := f.plain(http.MethodGet, fmt.Sprintf("/api/v1/public/shares/%s/messages/%d/attachments/0", token, message.ID))
	if response.Code != http.StatusOK || response.Body.String() != "attachment bytes" {
		t.Fatalf("public attachment = %d %q", response.Code, response.Body.String())
	}
	if after := touched(); after != before {
		t.Fatalf("an anonymous download wrote blob_objects.last_accessed_at (%d -> %d)", before, after)
	}
}

// TestPublicShareErrorsUseTheEnvelope covers the anonymous 404s, which answered
// {"error":{"code":"not_found"}} with no message and no request_id.
func TestPublicShareErrorsUseTheEnvelope(t *testing.T) {
	f := setupGateway(t)
	f.expectError(f.plain(http.MethodGet, "/api/v1/public/shares/not-a-token"), http.StatusNotFound, "not_found")
	f.expectError(f.plain(http.MethodGet, "/api/v1/public/shares/not-a-token/messages/1/attachments/0"), http.StatusNotFound, "not_found")
}

// TestGatewayErrorsUseTheEnvelope covers the authenticated gateway routes that wrote
// a bare {"error":{"code":"invalid_input"}}: OpenAPI promises message and request_id
// on every error, and a client keyed on them got neither.
func TestGatewayErrorsUseTheEnvelope(t *testing.T) {
	f := setupGateway(t)
	for _, request := range []struct{ method, path string }{
		{http.MethodPatch, "/api/v1/gateway/domains/abc"},
		{http.MethodDelete, "/api/v1/gateway/domains/abc"},
		{http.MethodPost, "/api/v1/gateway/domains/abc/check"},
		{http.MethodGet, "/api/v1/gateway/domains/abc/dns"},
		{http.MethodGet, "/api/v1/gateway/policies/abc"},
		{http.MethodDelete, "/api/v1/gateway/policies/abc"},
		{http.MethodPatch, "/api/v1/gateway/shares/abc"},
		{http.MethodDelete, "/api/v1/gateway/shares/abc"},
		{http.MethodPost, "/api/v1/gateway/shares/abc/rotate"},
	} {
		f.expectError(f.do(request.method, request.path, map[string]any{}), http.StatusBadRequest, "invalid_input")
	}
}

// TestPolicyCreateDefaultsConditionMode covers a body without condition_mode, which
// OpenAPI allows. The empty string reached the CHECK constraint and came back as a
// redacted 500; "all" is the column's own default. A value outside all|any is the
// caller's mistake and is a 400, not a 500.
func TestPolicyCreateDefaultsConditionMode(t *testing.T) {
	f := setupGateway(t)
	created := f.do(http.MethodPost, "/api/v1/gateway/policies", map[string]any{"name": "no mode"})
	if created.Code != http.StatusCreated {
		t.Fatalf("create without condition_mode = %d: %s", created.Code, created.Body.String())
	}
	if policy := decodeBody[policyResponseJSON](t, created); policy.ConditionMode != "all" {
		t.Fatalf("condition_mode = %q, want all", policy.ConditionMode)
	}
	f.expectError(f.do(http.MethodPost, "/api/v1/gateway/policies", map[string]any{"name": "bad mode", "condition_mode": "most"}), http.StatusBadRequest, "policy_invalid")
}

// TestPolicyPatchKeepsStopOnMatch covers a PATCH that does not mention
// stop_on_match. The body was decoded into a plain bool, so an omitted field read as
// false and every rename quietly turned "stop after this policy" off.
func TestPolicyPatchKeepsStopOnMatch(t *testing.T) {
	f := setupGateway(t)
	created := f.do(http.MethodPost, "/api/v1/gateway/policies", map[string]any{"name": "stopper", "condition_mode": "all", "stop_on_match": true})
	if created.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", created.Code, created.Body.String())
	}
	policy := decodeBody[policyResponseJSON](t, created)
	request := jsonRequest(t, http.MethodPatch, fmt.Sprintf("/api/v1/gateway/policies/%d", policy.ID), map[string]any{"name": "renamed"})
	request.Header.Set("If-Match", strconv.Itoa(policy.Revision))
	patched := f.doRaw(request)
	if patched.Code != http.StatusOK {
		t.Fatalf("patch = %d: %s", patched.Code, patched.Body.String())
	}
	if updated := decodeBody[policyResponseJSON](t, patched); updated.Name != "renamed" || !updated.StopOnMatch {
		t.Fatalf("after a rename the policy is %+v, want stop_on_match kept", updated)
	}
	stored, err := f.repo.GetMailPolicy(context.Background(), policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.StopOnMatch {
		t.Fatal("the stored policy lost stop_on_match")
	}
}

// TestShareUpdatesAnswerWithTheShare pins PATCH and rotate to OpenAPI: PATCH answers
// with the PublicShare, rotate with {share, share_url}. PATCH answered
// {"status":"ok"} and rotate left the share out, so a client had to refetch the
// whole list to show the new expiry or token prefix.
func TestShareUpdatesAnswerWithTheShare(t *testing.T) {
	f := setupGateway(t)
	created, err := f.shares.CreateShare(context.Background(), tempmail.CreateShareInput{Kind: "temp_mailbox", TargetID: f.mailbox.ID})
	if err != nil {
		t.Fatal(err)
	}
	patched := f.do(http.MethodPatch, fmt.Sprintf("/api/v1/gateway/shares/%d", created.Share.ID), map[string]any{"ttl_hours": 2})
	if patched.Code != http.StatusOK {
		t.Fatalf("patch share = %d: %s", patched.Code, patched.Body.String())
	}
	share := decodeBody[domain.PublicShare](t, patched)
	if share.ID != created.Share.ID || share.Kind != "temp_mailbox" || share.ExpiresAt == nil {
		t.Fatalf("patch answered %s, want the updated share", patched.Body.String())
	}

	rotated := f.do(http.MethodPost, fmt.Sprintf("/api/v1/gateway/shares/%d/rotate", created.Share.ID), nil)
	if rotated.Code != http.StatusOK {
		t.Fatalf("rotate = %d: %s", rotated.Code, rotated.Body.String())
	}
	result := decodeBody[struct {
		Share    domain.PublicShare `json:"share"`
		ShareURL string             `json:"share_url"`
	}](t, rotated)
	token := result.ShareURL[strings.LastIndex(result.ShareURL, "/")+1:]
	if result.Share.ID != created.Share.ID || result.Share.TokenPrefix == "" || !strings.HasPrefix(token, result.Share.TokenPrefix) {
		t.Fatalf("rotate answered %s, want the share with the new token's prefix", rotated.Body.String())
	}
	if result.Share.TokenPrefix == created.Share.TokenPrefix && token == created.ShareURL[strings.LastIndex(created.ShareURL, "/")+1:] {
		t.Fatal("rotate did not change the token")
	}
}

// TestInboundRateLimitIsTooManyRequests pins the per-domain bucket to spec §7.3: a
// sender over the limit gets 429 rate_limited — a reason to retry later — not the
// 409 it got, which reads as a final answer about the resource's state.
func TestInboundRateLimitIsTooManyRequests(t *testing.T) {
	f := setupGateway(t)
	secret := "01234567890123456789012345678901"
	f.server.cfg.InboundSecret = secret
	f.server.cfg.InboundMaxBytes = 10 << 20
	raw := []byte("From: sender@example.com\r\nTo: nobody@flood.test\r\nSubject: flood\r\n\r\nx\r\n")
	from, to := url.QueryEscape("sender@example.com"), url.QueryEscape("nobody@flood.test")
	// The bucket holds 600 and refills continuously (10 a second), so exactly 601 requests only hit the limit when
	// they all land within about 100 ms — not under the race detector. Send until the first refusal instead; the
	// cap still proves the limit is near 600 rather than absent.
	var last *httptest.ResponseRecorder
	for attempt := 0; attempt < 1200; attempt++ {
		now := strconv.FormatInt(time.Now().Unix(), 10)
		request := httptest.NewRequest(http.MethodPost, "/api/v1/inbound/webhook", bytes.NewReader(raw))
		request.Header.Set("Content-Type", "message/rfc822")
		request.Header.Set("X-Nexus-Timestamp", now)
		request.Header.Set("X-Nexus-Envelope-From", from)
		request.Header.Set("X-Nexus-Envelope-To", to)
		request.Header.Set("X-Nexus-Signature", generateInboundSig(secret, now, from, to, raw))
		last = httptest.NewRecorder()
		f.router.ServeHTTP(last, request)
		if last.Code == http.StatusTooManyRequests {
			break
		}
	}
	f.expectError(last, http.StatusTooManyRequests, "rate_limited")
}
