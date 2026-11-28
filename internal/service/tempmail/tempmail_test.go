//go:build sqlite_fts5

package tempmail

import (
	"bytes"
	"context"
	"net/mail"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/domain"
	nexusmail "nexusmail/internal/mail"
	"nexusmail/internal/ports"
	"nexusmail/internal/repository/sqlite"
	"nexusmail/internal/storage"
)

type testPublisher struct {
	mu     sync.Mutex
	events []ports.Event
}

func (p *testPublisher) Publish(e ports.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, e)
}

func (p *testPublisher) countType(t string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, e := range p.events {
		if e.Type == t {
			n++
		}
	}
	return n
}

func setupTestServices(t *testing.T) (*sqlite.Store, *storage.Store, *Service, *testPublisher) {
	t.Helper()
	root := t.TempDir()
	repo, err := sqlite.Open(filepath.Join(root, "mail.db"))
	if err != nil {
		t.Fatalf("sqlite open: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	blobStore, err := storage.New(filepath.Join(root, "blobs"), 10<<20, repo)
	if err != nil {
		t.Fatalf("storage new: %v", err)
	}

	pub := &testPublisher{}
	svc := NewService(repo, repo, pub, ServiceConfig{
		DefaultTTL:  30 * time.Minute,
		ExtendStep:  30 * time.Minute,
		MaxLifetime: 24 * time.Hour,
	})

	return repo, blobStore, svc, pub
}

func TestTempMailboxServiceOperations(t *testing.T) {
	repo, _, svc, pub := setupTestServices(t)
	ctx := context.Background()

	// 1. Create a domain
	dom := domain.TempDomain{
		Domain:           "test.domain",
		BaseDomain:       "test.domain",
		Kind:             "exact",
		Ingress:          "direct",
		Status:           "active",
		SupportsSingle:   true,
		SupportsWildcard: true,
	}
	if err := repo.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}

	// 2. Create mailbox - random
	mb1, err := svc.CreateMailbox(ctx, CreateMailboxInput{
		DomainID: &dom.ID,
	})
	if err != nil {
		t.Fatalf("CreateMailbox random: %v", err)
	}
	if mb1.Address == "" || mb1.ExpiresAt == nil {
		t.Fatalf("unexpected mailbox: %+v", mb1)
	}
	if pub.countType("TEMP_MAILBOX_UPDATED") != 1 {
		t.Fatalf("expected 1 event, got %d", pub.countType("TEMP_MAILBOX_UPDATED"))
	}

	// 3. Create mailbox - reserved address rejection
	_, err = svc.CreateMailbox(ctx, CreateMailboxInput{
		DomainID:  &dom.ID,
		LocalPart: "admin",
	})
	if err == nil || !strings.Contains(err.Error(), "address_reserved") {
		t.Fatalf("expected address_reserved error, got %v", err)
	}

	// 4. Create mailbox - pinned (permanent)
	isPinned := true
	mbPinned, err := svc.CreateMailbox(ctx, CreateMailboxInput{
		DomainID:  &dom.ID,
		LocalPart: "permanent",
		Pinned:    &isPinned,
	})
	if err != nil {
		t.Fatalf("CreateMailbox pinned: %v", err)
	}
	if mbPinned.ExpiresAt != nil {
		t.Fatalf("expected nil ExpiresAt for pinned mailbox, got %v", mbPinned.ExpiresAt)
	}

	// 5. Extend normal mailbox
	extended, err := svc.ExtendMailbox(ctx, mb1.ID, nil)
	if err != nil {
		t.Fatalf("ExtendMailbox: %v", err)
	}
	if extended.ExtendCount != 1 {
		t.Fatalf("expected extend count 1, got %d", extended.ExtendCount)
	}

	// 6. Extend pinned mailbox should fail with conflict
	_, err = svc.ExtendMailbox(ctx, mbPinned.ID, nil)
	if err == nil || !strings.Contains(err.Error(), "mailbox_pinned") {
		t.Fatalf("expected mailbox_pinned conflict, got %v", err)
	}

	// 7. Update mailbox (pin it)
	updated, err := svc.UpdateMailbox(ctx, mb1.ID, UpdateMailboxInput{
		Pinned: &isPinned,
	})
	if err != nil {
		t.Fatalf("UpdateMailbox: %v", err)
	}
	if updated.ExpiresAt != nil {
		t.Fatalf("expected nil expires_at after pinning")
	}

	// 8. Delete mailbox
	if err := svc.DeleteMailbox(ctx, mb1.ID); err != nil {
		t.Fatalf("DeleteMailbox: %v", err)
	}
}

func TestInboundPipeAcceptAndDedupe(t *testing.T) {
	repo, blobStore, _, pub := setupTestServices(t)
	ctx := context.Background()

	dom := domain.TempDomain{
		Domain:         "inbound.domain",
		BaseDomain:     "inbound.domain",
		Kind:           "exact",
		Ingress:        "direct",
		Status:         "active",
		SupportsSingle: true,
		CatchAll:       true,
	}
	if err := repo.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}

	exp := time.Now().Add(30 * time.Minute).UnixMilli()
	mb := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: "inbound",
		Address:   "inbound@inbound.domain",
		ExpiresAt: &exp,
	}
	if err := repo.CreateTempMailbox(ctx, &mb); err != nil {
		t.Fatal(err)
	}

	var policyEnqueued []domain.TempMessage
	policyQueue := func(m domain.TempMessage) {
		policyEnqueued = append(policyEnqueued, m)
	}

	pipe := NewInboundPipe(repo, repo, repo, repo, blobStore, pub, policyQueue, 10<<20, "test-instance", 30*time.Minute)

	// Compose incoming raw message
	raw, err := nexusmail.Compose(nexusmail.Outgoing{
		From:     mail.Address{Address: "user@remote.com"},
		To:       []mail.Address{{Address: "inbound@inbound.domain"}},
		Subject:  "Your code is 654321",
		BodyText: "Hello, your verification code is 654321.",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. First accept
	results, err := pipe.Accept(ctx, InboundEnvelope{
		From:    "user@remote.com",
		To:      []string{"inbound@inbound.domain"},
		Ingress: "webhook",
	}, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	if len(results) != 1 || results[0].Status != "delivered" {
		t.Fatalf("unexpected results: %+v", results)
	}
	if pub.countType("TEMP_MAIL_RECEIVED") != 1 {
		t.Fatalf("expected 1 TEMP_MAIL_RECEIVED event, got %d", pub.countType("TEMP_MAIL_RECEIVED"))
	}
	if len(policyEnqueued) != 1 {
		t.Fatalf("expected 1 policy enqueued message, got %d", len(policyEnqueued))
	}

	// 2. Duplicate accept (same raw bytes)
	results2, err := pipe.Accept(ctx, InboundEnvelope{
		From:    "user@remote.com",
		To:      []string{"inbound@inbound.domain"},
		Ingress: "webhook",
	}, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Accept duplicate: %v", err)
	}
	if len(results2) != 1 || results2[0].Status != "duplicate" {
		t.Fatalf("expected duplicate status, got: %+v", results2)
	}

	// 3. Catch-all auto create
	results3, err := pipe.Accept(ctx, InboundEnvelope{
		From:    "user@remote.com",
		To:      []string{"catchall-user@inbound.domain"},
		Ingress: "webhook",
	}, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Accept catch-all: %v", err)
	}
	if len(results3) != 1 || results3[0].Status != "delivered" {
		t.Fatalf("expected delivered for catch-all, got: %+v", results3)
	}

	// Verify mailbox was created
	foundMb, err := repo.GetTempMailboxByAddress(ctx, "catchall-user@inbound.domain")
	if err != nil || foundMb.Source != "catch_all" {
		t.Fatalf("expected catch_all mailbox, got: %+v, err: %v", foundMb, err)
	}

	// 4. Loop header detection
	loopRaw, err := nexusmail.Compose(nexusmail.Outgoing{
		From:     mail.Address{Address: "user@remote.com"},
		To:       []mail.Address{{Address: "inbound@inbound.domain"}},
		Subject:  "Loop test",
		BodyText: "Body text",
		ExtraHeaders: map[string]string{
			"X-NexusMail-Loop": "test-instance",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	policyCountBefore := len(policyEnqueued)
	resultsLoop, err := pipe.Accept(ctx, InboundEnvelope{
		From:    "user@remote.com",
		To:      []string{"inbound@inbound.domain"},
		Ingress: "webhook",
	}, bytes.NewReader(loopRaw))
	if err != nil {
		t.Fatalf("Accept loop: %v", err)
	}
	if len(resultsLoop) != 1 || resultsLoop[0].Status != "delivered" {
		t.Fatalf("expected delivered for loop, got: %+v", resultsLoop)
	}
	if len(policyEnqueued) != policyCountBefore {
		t.Fatalf("loop message must NOT be enqueued into policy queue")
	}
}

func TestCleanerLifecycleSweep(t *testing.T) {
	repo, _, _, pub := setupTestServices(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	dom := domain.TempDomain{
		Domain:     "cleaner.domain",
		BaseDomain: "cleaner.domain",
		Kind:       "exact",
		Ingress:    "direct",
		Status:     "active",
	}
	if err := repo.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}

	// Expired mailbox
	past := now - 5000
	mbExpired := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: "expired",
		Address:   "expired@cleaner.domain",
		ExpiresAt: &past,
		CreatedAt: now - 3600000,
	}
	if err := repo.CreateTempMailbox(ctx, &mbExpired); err != nil {
		t.Fatal(err)
	}

	cleaner := NewCleaner(repo, repo, nil, repo, pub, 10*time.Millisecond, 30*24*time.Hour)
	cleaner.Tick(ctx)

	// Check expired mailbox is gone
	_, err := repo.GetTempMailbox(ctx, mbExpired.ID)
	if err == nil || !strings.Contains(err.Error(), "mailbox_not_found") {
		t.Fatalf("expected expired mailbox to be deleted by cleaner, got err %v", err)
	}

	if pub.countType("TEMP_MAILBOX_UPDATED") < 1 {
		t.Fatalf("expected TEMP_MAILBOX_UPDATED event on expire")
	}

	// Test Run cancellation
	cancelCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		cleaner.Run(cancelCtx)
		close(done)
	}()
	cancel()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("cleaner.Run did not stop on context cancellation")
	}
}

// TestInboundSenderFallsBackToTheEnvelope covers a From header the parser cannot
// read. The sender column then received the message's Subject — so the list showed
// the subject twice, a sender filter matched subject text, and a policy on "from"
// evaluated the subject. The envelope sender is the one address the message still
// has.
func TestInboundSenderFallsBackToTheEnvelope(t *testing.T) {
	repo, blobStore, _, pub := setupTestServices(t)
	ctx := context.Background()
	dom := domain.TempDomain{Domain: "sender.test", BaseDomain: "sender.test", Kind: "exact", Ingress: "direct", Status: "active", SupportsSingle: true}
	if err := repo.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(30 * time.Minute).UnixMilli()
	mb := domain.TempMailbox{DomainID: dom.ID, LocalPart: "box", Address: "box@sender.test", ExpiresAt: &exp}
	if err := repo.CreateTempMailbox(ctx, &mb); err != nil {
		t.Fatal(err)
	}
	pipe := NewInboundPipe(repo, repo, repo, repo, blobStore, pub, nil, 10<<20, "test-instance", 30*time.Minute)
	raw := "From: not an address at all <<<\r\nTo: box@sender.test\r\nSubject: Quarterly figures\r\n\r\nbody\r\n"
	results, err := pipe.Accept(ctx, InboundEnvelope{From: "bounce@origin.example", To: []string{mb.Address}, Ingress: "webhook"}, strings.NewReader(raw))
	if err != nil || len(results) != 1 {
		t.Fatalf("Accept: %v %+v", err, results)
	}
	stored, err := repo.GetTempMessage(ctx, results[0].MessageID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Sender != "bounce@origin.example" {
		t.Fatalf("sender = %q, want the envelope sender when From cannot be parsed", stored.Sender)
	}
}
