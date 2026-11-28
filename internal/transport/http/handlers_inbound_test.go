//go:build sqlite_fts5

package http

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"strconv"
	"testing"
	"time"

	"nexusmail/internal/domain"
	nexusmail "nexusmail/internal/mail"
	"nexusmail/internal/service/tempmail"
)

func generateInboundSig(secret, ts, from, to string, body []byte) string {
	bodyHash := sha256.Sum256(body)
	bodyHashHex := hex.EncodeToString(bodyHash[:])
	base := fmt.Sprintf("v1\n%s\n%s\n%s\n%s", ts, from, to, bodyHashHex)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(base))
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

func setupInboundHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	tempSvc := tempmail.NewService(h.repo, h.repo, nil, tempmail.ServiceConfig{
		DefaultTTL:  30 * time.Minute,
		ExtendStep:  30 * time.Minute,
		MaxLifetime: 24 * time.Hour,
	})
	inboundPipe := tempmail.NewInboundPipe(h.repo, h.repo, h.repo, h.repo, h.blobs, nil, nil, 10<<20, "test-instance", 30*time.Minute)
	h.server.gateway = GatewayDeps{
		TempService: tempSvc,
		InboundPipe: inboundPipe,
		DomainRepo:  h.repo,
		MessageRepo: h.repo,
		LogRepo:     h.repo,
	}
	return h
}

func TestInboundWebhookSignatureMatrix(t *testing.T) {
	h := setupInboundHarness(t)
	secret := "01234567890123456789012345678901"
	h.server.cfg.InboundSecret = secret
	h.server.cfg.InboundMaxBytes = 10 << 20

	ctx := context.Background()
	dom := domain.TempDomain{
		Domain:         "inbound.test",
		BaseDomain:     "inbound.test",
		Kind:           "exact",
		Status:         "active",
		SupportsSingle: true,
	}
	if err := h.repo.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}

	exp := time.Now().Add(30 * time.Minute).UnixMilli()
	mb := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: "rcpt",
		Address:   "rcpt@inbound.test",
		ExpiresAt: &exp,
	}
	if err := h.repo.CreateTempMailbox(ctx, &mb); err != nil {
		t.Fatal(err)
	}

	rawMail, err := nexusmail.Compose(nexusmail.Outgoing{
		From:     mail.Address{Address: "sender@example.com"},
		To:       []mail.Address{{Address: "rcpt@inbound.test"}},
		Subject:  "Test",
		BodyText: "Hello inbound",
	})
	if err != nil {
		t.Fatal(err)
	}

	fromHdr := url.QueryEscape("sender@example.com")
	toHdr := url.QueryEscape("rcpt@inbound.test")
	nowSec := strconv.FormatInt(time.Now().Unix(), 10)

	// 1. Success case
	sig := generateInboundSig(secret, nowSec, fromHdr, toHdr, rawMail)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/inbound/webhook", bytes.NewReader(rawMail))
	req.Header.Set("Content-Type", "message/rfc822")
	req.Header.Set("X-Nexus-Timestamp", nowSec)
	req.Header.Set("X-Nexus-Envelope-From", fromHdr)
	req.Header.Set("X-Nexus-Envelope-To", toHdr)
	req.Header.Set("X-Nexus-Signature", sig)
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d: %s", w.Code, w.Body.String())
	}

	// 2. Duplicate case
	reqDup := httptest.NewRequest(http.MethodPost, "/api/v1/inbound/webhook", bytes.NewReader(rawMail))
	reqDup.Header.Set("Content-Type", "message/rfc822")
	reqDup.Header.Set("X-Nexus-Timestamp", nowSec)
	reqDup.Header.Set("X-Nexus-Envelope-From", fromHdr)
	reqDup.Header.Set("X-Nexus-Envelope-To", toHdr)
	reqDup.Header.Set("X-Nexus-Signature", sig)
	wDup := httptest.NewRecorder()
	h.router.ServeHTTP(wDup, reqDup)
	if wDup.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for duplicate, got %d: %s", wDup.Code, wDup.Body.String())
	}

	// 3. Invalid signature
	reqBad := httptest.NewRequest(http.MethodPost, "/api/v1/inbound/webhook", bytes.NewReader(rawMail))
	reqBad.Header.Set("Content-Type", "message/rfc822")
	reqBad.Header.Set("X-Nexus-Timestamp", nowSec)
	reqBad.Header.Set("X-Nexus-Envelope-From", fromHdr)
	reqBad.Header.Set("X-Nexus-Envelope-To", toHdr)
	reqBad.Header.Set("X-Nexus-Signature", "v1=badbadbad")
	wBad := httptest.NewRecorder()
	h.router.ServeHTTP(wBad, reqBad)
	if wBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for bad signature, got %d", wBad.Code)
	}

	// 4. Expired timestamp (> 300s)
	oldSec := strconv.FormatInt(time.Now().Unix()-400, 10)
	sigOld := generateInboundSig(secret, oldSec, fromHdr, toHdr, rawMail)
	reqOld := httptest.NewRequest(http.MethodPost, "/api/v1/inbound/webhook", bytes.NewReader(rawMail))
	reqOld.Header.Set("Content-Type", "message/rfc822")
	reqOld.Header.Set("X-Nexus-Timestamp", oldSec)
	reqOld.Header.Set("X-Nexus-Envelope-From", fromHdr)
	reqOld.Header.Set("X-Nexus-Envelope-To", toHdr)
	reqOld.Header.Set("X-Nexus-Signature", sigOld)
	wOld := httptest.NewRecorder()
	h.router.ServeHTTP(wOld, reqOld)
	if wOld.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired timestamp, got %d", wOld.Code)
	}

	// 5. Tampered envelope (header To changed)
	tamperedTo := url.QueryEscape("other@inbound.test")
	reqTamper := httptest.NewRequest(http.MethodPost, "/api/v1/inbound/webhook", bytes.NewReader(rawMail))
	reqTamper.Header.Set("Content-Type", "message/rfc822")
	reqTamper.Header.Set("X-Nexus-Timestamp", nowSec)
	reqTamper.Header.Set("X-Nexus-Envelope-From", fromHdr)
	reqTamper.Header.Set("X-Nexus-Envelope-To", tamperedTo)
	reqTamper.Header.Set("X-Nexus-Signature", sig)
	wTamper := httptest.NewRecorder()
	h.router.ServeHTTP(wTamper, reqTamper)
	if wTamper.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for tampered envelope, got %d", wTamper.Code)
	}

	// 6. Unknown recipient
	unknownTo := url.QueryEscape("unknown@inbound.test")
	sigUnknown := generateInboundSig(secret, nowSec, fromHdr, unknownTo, rawMail)
	reqUnknown := httptest.NewRequest(http.MethodPost, "/api/v1/inbound/webhook", bytes.NewReader(rawMail))
	reqUnknown.Header.Set("Content-Type", "message/rfc822")
	reqUnknown.Header.Set("X-Nexus-Timestamp", nowSec)
	reqUnknown.Header.Set("X-Nexus-Envelope-From", fromHdr)
	reqUnknown.Header.Set("X-Nexus-Envelope-To", unknownTo)
	reqUnknown.Header.Set("X-Nexus-Signature", sigUnknown)
	wUnknown := httptest.NewRecorder()
	h.router.ServeHTTP(wUnknown, reqUnknown)
	if wUnknown.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown recipient, got %d", wUnknown.Code)
	}

	// 7. Unconfigured secret
	h.server.cfg.InboundSecret = ""
	reqUnconf := httptest.NewRequest(http.MethodPost, "/api/v1/inbound/webhook", bytes.NewReader(rawMail))
	wUnconf := httptest.NewRecorder()
	h.router.ServeHTTP(wUnconf, reqUnconf)
	if wUnconf.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when inbound not configured, got %d", wUnconf.Code)
	}
}

func TestInboundDeliverMultipleRecipients(t *testing.T) {
	h := setupInboundHarness(t)
	secret := "01234567890123456789012345678901"
	h.server.cfg.InboundSecret = secret
	h.server.cfg.InboundMaxBytes = 10 << 20

	ctx := context.Background()
	dom := domain.TempDomain{
		Domain:         "multi.test",
		BaseDomain:     "multi.test",
		Kind:           "exact",
		Status:         "active",
		SupportsSingle: true,
	}
	if err := h.repo.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}

	exp := time.Now().Add(30 * time.Minute).UnixMilli()
	mb1 := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: "user1",
		Address:   "user1@multi.test",
		ExpiresAt: &exp,
	}
	if err := h.repo.CreateTempMailbox(ctx, &mb1); err != nil {
		t.Fatal(err)
	}

	rawMail, err := nexusmail.Compose(nexusmail.Outgoing{
		From:     mail.Address{Address: "sender@example.com"},
		To:       []mail.Address{{Address: "user1@multi.test"}, {Address: "user2@multi.test"}},
		Subject:  "Multi Test",
		BodyText: "Hello multi",
	})
	if err != nil {
		t.Fatal(err)
	}

	fromHdr := url.QueryEscape("sender@example.com")
	toHdr := url.QueryEscape("user1@multi.test") + "," + url.QueryEscape("user2@multi.test")
	nowSec := strconv.FormatInt(time.Now().Unix(), 10)
	sig := generateInboundSig(secret, nowSec, fromHdr, toHdr, rawMail)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/inbound/deliver", bytes.NewReader(rawMail))
	req.Header.Set("Content-Type", "message/rfc822")
	req.Header.Set("X-Nexus-Timestamp", nowSec)
	req.Header.Set("X-Nexus-Envelope-From", fromHdr)
	req.Header.Set("X-Nexus-Envelope-To", toHdr)
	req.Header.Set("X-Nexus-Signature", sig)
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for deliver, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Results []struct {
			Recipient string `json:"recipient"`
			Status    string `json:"status"`
			Code      int    `json:"code"`
		} `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal deliver response: %v", err)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("expected 1 result (for user1, since user2 unknown), got %d", len(resp.Results))
	}
	if resp.Results[0].Recipient != "user1@multi.test" || resp.Results[0].Code != 250 {
		t.Fatalf("unexpected deliver result: %+v", resp.Results[0])
	}
}

func TestGatewayAPIProtectedEndpoints(t *testing.T) {
	h := setupInboundHarness(t)

	// 1. Unauthenticated request to /api/v1/gateway/mailboxes should be 401
	req := httptest.NewRequest(http.MethodGet, "/api/v1/gateway/mailboxes", nil)
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated request, got %d", w.Code)
	}

	// 2. Authenticated request using API key
	reqAuth := httptest.NewRequest(http.MethodGet, "/api/v1/gateway/mailboxes", nil)
	reqAuth.Header.Set("X-API-Key", testAPIKey)
	wAuth := httptest.NewRecorder()
	h.router.ServeHTTP(wAuth, reqAuth)
	if wAuth.Code != http.StatusOK {
		t.Fatalf("expected 200 for authenticated request, got %d: %s", wAuth.Code, wAuth.Body.String())
	}
	if wAuth.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", wAuth.Header().Get("Cache-Control"))
	}
}
