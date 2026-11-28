//go:build sqlite_fts5

package sqlite

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

func TestTempGatewayRepositoryCRUDAndQueries(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// 1. Domains
	dom := domain.TempDomain{
		Domain:         "test.example.com",
		BaseDomain:     "example.com",
		Kind:           "exact",
		Ingress:        "direct",
		Status:         "pending",
		SupportsSingle: true,
		MXHostsJSON:    "[]",
	}
	if err := store.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatalf("CreateTempDomain: %v", err)
	}
	if dom.ID <= 0 {
		t.Fatalf("expected positive domain id, got %d", dom.ID)
	}

	// Conflict test
	dupDom := dom
	if err := store.CreateTempDomain(ctx, &dupDom); err == nil || !strings.Contains(err.Error(), "domain_exists") {
		t.Fatalf("expected domain_exists conflict, got %v", err)
	}

	// Get by ID and Name
	fetchedDom, err := store.GetTempDomain(ctx, dom.ID)
	if err != nil {
		t.Fatalf("GetTempDomain: %v", err)
	}
	if fetchedDom.Domain != dom.Domain {
		t.Fatalf("expected domain %s, got %s", dom.Domain, fetchedDom.Domain)
	}

	fetchedByName, err := store.GetTempDomainByName(ctx, "TEST.example.com")
	if err != nil {
		t.Fatalf("GetTempDomainByName: %v", err)
	}
	if fetchedByName.ID != dom.ID {
		t.Fatalf("expected ID %d, got %d", dom.ID, fetchedByName.ID)
	}

	// Record check
	checkRes := ports.DomainCheckResult{
		Status:           "active",
		SupportsSingle:   true,
		SupportsWildcard: false,
		MXHostsJSON:      `["mail.example.com"]`,
		CheckedAt:        now,
		NextCheckAt:      now + 3600000,
	}
	if err := store.RecordTempDomainCheck(ctx, dom.ID, checkRes); err != nil {
		t.Fatalf("RecordTempDomainCheck: %v", err)
	}

	// 2. Mailboxes
	expires := now + 1800000 // 30m
	mb := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: "alice",
		Address:   "alice@test.example.com",
		Source:    "manual",
		Label:     "Alice inbox",
		ExpiresAt: &expires,
	}
	if err := store.CreateTempMailbox(ctx, &mb); err != nil {
		t.Fatalf("CreateTempMailbox: %v", err)
	}
	if mb.ID <= 0 {
		t.Fatalf("expected positive mailbox id, got %d", mb.ID)
	}

	// Address conflict
	dupMb := mb
	if err := store.CreateTempMailbox(ctx, &dupMb); err == nil || !strings.Contains(err.Error(), "address_taken") {
		t.Fatalf("expected address_taken conflict, got %v", err)
	}

	// LookupLiveTempMailboxes
	liveMap, err := store.LookupLiveTempMailboxes(ctx, []string{"ALICE@test.example.com", "unknown@test.example.com"}, now)
	if err != nil {
		t.Fatalf("LookupLiveTempMailboxes: %v", err)
	}
	if _, ok := liveMap["alice@test.example.com"]; !ok {
		t.Fatalf("expected alice to be found in live map")
	}
	if len(liveMap) != 1 {
		t.Fatalf("expected 1 result, got %d", len(liveMap))
	}

	// 3. Messages & Ingest
	blob := putBlob(t, store, "durable")
	otp := "123456"
	ingestInputs := []ports.TempMessageInput{
		{
			Message: domain.TempMessage{
				MailboxID:       mb.ID,
				DedupeKey:       []byte("dedupe-1"),
				RFCMessageID:    stringPtr("<msg1@remote>"),
				EnvelopeFrom:    "sender@remote",
				Sender:          "Remote Sender",
				Recipients:      mb.Address,
				Subject:         "Your Verification Code",
				Snippet:         "code is 123456",
				BodyText:        "Your verification code is 123456",
				BodyHTML:        "<p>Your verification code is 123456</p>",
				OTPCode:         &otp,
				AttachmentsJSON: "[]",
				RawBlobID:       blob.ID,
				SizeBytes:       500,
				Ingress:         "webhook",
				ReceivedAt:      now,
			},
		},
	}

	results, err := store.IngestTempMessages(ctx, ingestInputs)
	if err != nil {
		t.Fatalf("IngestTempMessages: %v", err)
	}
	if len(results) != 1 || results[0].Status != "delivered" {
		t.Fatalf("unexpected ingest result: %+v", results)
	}
	msgID := results[0].MessageID

	// Duplicate ingest
	dupResults, err := store.IngestTempMessages(ctx, ingestInputs)
	if err != nil {
		t.Fatalf("IngestTempMessages duplicate: %v", err)
	}
	if len(dupResults) != 1 || dupResults[0].Status != "duplicate" || dupResults[0].MessageID != msgID {
		t.Fatalf("unexpected duplicate result: %+v", dupResults)
	}

	// ListTempMailboxes summary check
	summaries, err := store.ListTempMailboxes(ctx, now)
	if err != nil {
		t.Fatalf("ListTempMailboxes: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("expected 1 mailbox summary, got %d", len(summaries))
	}
	if summaries[0].MessageCount != 1 || summaries[0].UnreadCount != 1 {
		t.Fatalf("expected 1 msg, 1 unread; got %d, %d", summaries[0].MessageCount, summaries[0].UnreadCount)
	}
	if summaries[0].LatestOTP == nil || *summaries[0].LatestOTP != "123456" {
		t.Fatalf("expected latest OTP 123456, got %v", summaries[0].LatestOTP)
	}

	// ListTempMessages & search
	page, err := store.ListTempMessages(ctx, ports.TempMessageFilter{
		MailboxID: &mb.ID,
		Query:     "verification",
	})
	if err != nil {
		t.Fatalf("ListTempMessages with FTS: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("expected 1 message in FTS query, got %d", len(page.Items))
	}

	// Set is_read
	if err := store.SetTempMessageRead(ctx, msgID, true); err != nil {
		t.Fatalf("SetTempMessageRead: %v", err)
	}
	readMsg, err := store.GetTempMessage(ctx, msgID)
	if err != nil || !readMsg.IsRead {
		t.Fatalf("expected is_read true, got %v, err %v", readMsg.IsRead, err)
	}

	// 4. Logs
	logEntry := domain.GatewayLog{
		Module:  "inbound",
		Level:   "info",
		Action:  "webhook_accept",
		Status:  "ok",
		Target:  mb.Address,
		Message: "Ingested 1 message",
	}
	if err := store.AppendGatewayLog(ctx, &logEntry); err != nil {
		t.Fatalf("AppendGatewayLog: %v", err)
	}

	logPage, err := store.ListGatewayLogs(ctx, ports.GatewayLogFilter{
		Module: "inbound",
		Query:  "webhook",
	})
	if err != nil {
		t.Fatalf("ListGatewayLogs: %v", err)
	}
	if len(logPage.Items) != 1 {
		t.Fatalf("expected 1 log item, got %d", len(logPage.Items))
	}
}

func TestExtendTempMailboxFourOutcomes(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	dom := domain.TempDomain{
		Domain:     "extend.example.com",
		BaseDomain: "example.com",
		Kind:       "exact",
		Ingress:    "direct",
		Status:     "active",
	}
	if err := store.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}

	// Case 1: Normal extend
	expires1 := now + 1800000 // 30m
	mbNormal := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: "normal",
		Address:   "normal@extend.example.com",
		ExpiresAt: &expires1,
		CreatedAt: now,
	}
	if err := store.CreateTempMailbox(ctx, &mbNormal); err != nil {
		t.Fatal(err)
	}

	extended, err := store.ExtendTempMailbox(ctx, mbNormal.ID, 30*time.Minute, 24*time.Hour, now)
	if err != nil {
		t.Fatalf("normal extend failed: %v", err)
	}
	if extended.ExtendCount != 1 || *extended.ExpiresAt != expires1+1800000 {
		t.Fatalf("unexpected extend result: count %d, expires %d", extended.ExtendCount, *extended.ExpiresAt)
	}

	// Case 2: Extend limit reached (capped at maxLifetime)
	mbCapped := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: "capped",
		Address:   "capped@extend.example.com",
		ExpiresAt: &expires1,
		CreatedAt: now - 2*time.Hour.Milliseconds(), // created 2h ago
	}
	if err := store.CreateTempMailbox(ctx, &mbCapped); err != nil {
		t.Fatal(err)
	}
	// Try extend with maxLifetime = 1h (already exceeded)
	_, err = store.ExtendTempMailbox(ctx, mbCapped.ID, 30*time.Minute, 1*time.Hour, now)
	if err == nil || !strings.Contains(err.Error(), "extend_limit_reached") {
		t.Fatalf("expected extend_limit_reached, got %v", err)
	}

	// Case 3: Pinned (long-term mailbox: expires_at is nil)
	mbPinned := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: "pinned",
		Address:   "pinned@extend.example.com",
		ExpiresAt: nil,
		CreatedAt: now,
	}
	if err := store.CreateTempMailbox(ctx, &mbPinned); err != nil {
		t.Fatal(err)
	}
	_, err = store.ExtendTempMailbox(ctx, mbPinned.ID, 30*time.Minute, 24*time.Hour, now)
	if err == nil || !strings.Contains(err.Error(), "mailbox_pinned") {
		t.Fatalf("expected mailbox_pinned, got %v", err)
	}

	// Case 4: Expired or not found
	expiredAt := now - 1000 // in the past
	mbExpired := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: "expired",
		Address:   "expired@extend.example.com",
		ExpiresAt: &expiredAt,
		CreatedAt: now - 3600000,
	}
	if err := store.CreateTempMailbox(ctx, &mbExpired); err != nil {
		t.Fatal(err)
	}
	_, err = store.ExtendTempMailbox(ctx, mbExpired.ID, 30*time.Minute, 24*time.Hour, now)
	if err == nil || !strings.Contains(err.Error(), "mailbox_not_found") {
		t.Fatalf("expected mailbox_not_found for expired mailbox, got %v", err)
	}

	_, err = store.ExtendTempMailbox(ctx, 999999, 30*time.Minute, 24*time.Hour, now)
	if err == nil || !strings.Contains(err.Error(), "mailbox_not_found") {
		t.Fatalf("expected mailbox_not_found for nonexistent mailbox, got %v", err)
	}
}

func TestExplainQueryPlanTempFeedAndExpiry(t *testing.T) {
	store := openTestStore(t)

	// 1. Temp messages mailbox feed query plan
	mailboxID := int64(1)
	cursorR := time.Now().UnixMilli()
	cursorID := int64(10)
	query := `SELECT id, mailbox_id, dedupe_key, subject, received_at FROM temp_messages
		WHERE mailbox_id = ? AND (received_at < ? OR (received_at = ? AND id < ?))
		ORDER BY received_at DESC, id DESC LIMIT ?`

	plan := explainPlan(t, store, query, []any{mailboxID, cursorR, cursorR, cursorID, 20})
	joined := strings.Join(plan, "\n")
	for _, line := range plan {
		if strings.Contains(line, "TEMP B-TREE") {
			t.Errorf("temp feed plan uses temp b-tree:\n%s", joined)
		}
	}
	if !strings.Contains(joined, "idx_temp_messages_mailbox_feed") {
		t.Errorf("temp feed plan does not use idx_temp_messages_mailbox_feed:\n%s", joined)
	}

	// 2. Expiry scan query plan
	expiryQuery := `SELECT id FROM temp_mailboxes WHERE expires_at IS NOT NULL AND expires_at <= ? ORDER BY expires_at ASC LIMIT ?`
	expiryPlan := explainPlan(t, store, expiryQuery, []any{time.Now().UnixMilli(), 200})
	expiryJoined := strings.Join(expiryPlan, "\n")
	if !strings.Contains(expiryJoined, "idx_temp_mailboxes_expiry") {
		t.Errorf("expiry scan does not use idx_temp_mailboxes_expiry:\n%s", expiryJoined)
	}
}

func TestConcurrentTempAndIMAPWritesNeverContend(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// Seed domain & mailbox
	dom := domain.TempDomain{
		Domain:     "concur.example.com",
		BaseDomain: "example.com",
		Kind:       "exact",
		Ingress:    "direct",
		Status:     "active",
	}
	if err := store.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}

	exp := now + 3600000
	mb := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: "concur",
		Address:   "concur@concur.example.com",
		ExpiresAt: &exp,
	}
	if err := store.CreateTempMailbox(ctx, &mb); err != nil {
		t.Fatal(err)
	}

	account, mailbox := seedAccountMailbox(t, store)

	var wg sync.WaitGroup
	errCh := make(chan error, 40)

	// Worker 1: IMAP batch ingest
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 15 {
			inputs := []ports.MessageInput{
				{
					Message: &domain.Message{
						AccountID:  account.ID,
						Direction:  "incoming",
						DedupeKey:  []byte(fmt.Sprintf("imap-%d", i)),
						Subject:    fmt.Sprintf("IMAP Subject %d", i),
						Sender:     "imap@example.com",
						Recipients: "user@example.com",
						ReceivedAt: now + int64(i),
						BodyState:  "ready",
						Snippet:    "snippet",
					},
					MailboxID:    mailbox.ID,
					UID:          uint32(100 + i),
					InternalDate: time.Now(),
				},
			}
			if _, _, err := store.BatchCreateOrUpdateMessages(ctx, inputs); err != nil {
				errCh <- fmt.Errorf("imap write %d: %w", i, err)
			}
		}
	}()

	// Worker 2: Temp mail ingest
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 15 {
			blob := putBlob(t, store, "durable")
			inputs := []ports.TempMessageInput{
				{
					Message: domain.TempMessage{
						MailboxID:    mb.ID,
						DedupeKey:    []byte(fmt.Sprintf("temp-%d", i)),
						EnvelopeFrom: "temp@example.com",
						Sender:       "temp@example.com",
						Recipients:   mb.Address,
						Subject:      fmt.Sprintf("Temp Subject %d", i),
						RawBlobID:    blob.ID,
						Ingress:      "webhook",
						ReceivedAt:   now + int64(i),
					},
				},
			}
			if _, err := store.IngestTempMessages(ctx, inputs); err != nil {
				errCh <- fmt.Errorf("temp ingest %d: %w", i, err)
			}
		}
	}()

	// Worker 3: Cleaner / DeleteExpiredTempMailboxes
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 15 {
			if _, err := store.DeleteExpiredTempMailboxes(ctx, now-1000, 10); err != nil {
				errCh <- fmt.Errorf("cleaner sweep: %w", err)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("concurrent write error: %v", err)
	}
}

func stringPtr(s string) *string { return &s }

// TestTempSearchFindsCJKSubstrings is the gateway half of the CJK search fix: the
// temp message feed and the system log carry the same unicode61 indexes as the
// main feed, so a three-character Chinese term in the middle of a run — the shape
// of almost every OTP mail ("您的验证码是…") and of the gateway's own log lines —
// found nothing.
func TestTempSearchFindsCJKSubstrings(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	dom := domain.TempDomain{Domain: "cjk.example.com", BaseDomain: "example.com", Kind: "exact", Ingress: "direct", Status: "active", SupportsSingle: true, MXHostsJSON: "[]"}
	if err := store.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}
	mb := domain.TempMailbox{DomainID: dom.ID, LocalPart: "otp", Address: "otp@cjk.example.com", Source: "manual"}
	if err := store.CreateTempMailbox(ctx, &mb); err != nil {
		t.Fatal(err)
	}
	blob := putBlob(t, store, "durable")
	if _, err := store.IngestTempMessages(ctx, []ports.TempMessageInput{{Message: domain.TempMessage{
		MailboxID: mb.ID, DedupeKey: []byte("cjk-dedupe"), EnvelopeFrom: "noreply@example.net", Sender: "某某平台",
		Recipients: mb.Address, Subject: "登录提醒", Snippet: "您的验证码是123456", BodyText: "您的验证码是123456，五分钟内有效",
		AttachmentsJSON: "[]", RawBlobID: blob.ID, SizeBytes: 64, Ingress: "webhook", ReceivedAt: now,
	}}}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"验证码", "五分钟内"} {
		page, err := store.ListTempMessages(ctx, ports.TempMessageFilter{MailboxID: &mb.ID, Query: query})
		if err != nil {
			t.Fatalf("ListTempMessages %q: %v", query, err)
		}
		if len(page.Items) != 1 {
			t.Errorf("temp message query %q found %d messages, want 1", query, len(page.Items))
		}
	}

	if err := store.AppendGatewayLog(ctx, &domain.GatewayLog{Module: "domain", Level: "warn", Action: "domain_check", Status: "failed", Target: dom.Domain, Message: "域名巡检失败：未找到MX记录"}); err != nil {
		t.Fatal(err)
	}
	logs, err := store.ListGatewayLogs(ctx, ports.GatewayLogFilter{Query: "巡检失败"})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs.Items) != 1 {
		t.Errorf("log query found %d entries, want 1", len(logs.Items))
	}
}
