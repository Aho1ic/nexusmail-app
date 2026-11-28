//go:build sqlite_fts5

package lmtp

import (
	"context"
	"net"
	"net/mail"
	"path/filepath"
	"testing"
	"time"

	"nexusmail/internal/domain"
	nexusmail "nexusmail/internal/mail"
	"nexusmail/internal/ports"
	"nexusmail/internal/repository/sqlite"
	"nexusmail/internal/service/tempmail"
	"nexusmail/internal/storage"

	gosmtp "github.com/emersion/go-smtp"
)

func TestLMTPEndToEndDelivery(t *testing.T) {
	root := t.TempDir()
	repo, err := sqlite.Open(filepath.Join(root, "mail.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	blobs, err := storage.New(filepath.Join(root, "blobs"), 10<<20, repo)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	dom := domain.TempDomain{
		Domain:         "lmtp.test",
		BaseDomain:     "lmtp.test",
		Kind:           "exact",
		Status:         "active",
		SupportsSingle: true,
	}
	if err := repo.CreateTempDomain(ctx, &dom); err != nil {
		t.Fatal(err)
	}

	exp := time.Now().Add(30 * time.Minute).UnixMilli()
	mb := domain.TempMailbox{
		DomainID:  dom.ID,
		LocalPart: "user",
		Address:   "user@lmtp.test",
		ExpiresAt: &exp,
	}
	if err := repo.CreateTempMailbox(ctx, &mb); err != nil {
		t.Fatal(err)
	}

	pipe := tempmail.NewInboundPipe(repo, repo, repo, repo, blobs, nil, nil, 10<<20, "inst", 30*time.Minute)

	// Pick random port for testing
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	srv := New(addr, pipe)
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	defer srv.Close()

	time.Sleep(50 * time.Millisecond)

	// Dial using go-smtp client in LMTP mode
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial lmtp: %v", err)
	}
	c := gosmtp.NewClientLMTP(conn)
	defer c.Close()
	if err := c.Hello("localhost"); err != nil {
		t.Fatalf("c.Hello: %v", err)
	}
	if err := c.Mail("sender@example.com", nil); err != nil {
		t.Fatalf("c.Mail: %v", err)
	}

	// Unknown recipient should fail with 550 at RCPT stage
	if err := c.Rcpt("unknown@lmtp.test", nil); err == nil {
		t.Fatal("expected error for unknown recipient at RCPT stage")
	}

	// Valid recipient should succeed
	if err := c.Rcpt("user@lmtp.test", nil); err != nil {
		t.Fatalf("c.Rcpt valid: %v", err)
	}

	// Deliver message body
	rawMail, err := nexusmail.Compose(nexusmail.Outgoing{
		From:     mail.Address{Address: "sender@example.com"},
		To:       []mail.Address{{Address: "user@lmtp.test"}},
		Subject:  "LMTP Test",
		BodyText: "Hello via LMTP",
	})
	if err != nil {
		t.Fatal(err)
	}

	w, err := c.Data()
	if err != nil {
		t.Fatalf("c.Data: %v", err)
	}
	if _, err := w.Write(rawMail); err != nil {
		t.Fatalf("write mail: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close data: %v", err)
	}

	_ = c.Quit()

	// Verify message in DB
	msgPage, err := repo.ListTempMessages(ctx, ports.TempMessageFilter{
		MailboxID: &mb.ID,
	})
	if err != nil {
		t.Fatalf("ListTempMessages: %v", err)
	}
	if len(msgPage.Items) != 1 {
		t.Fatalf("expected 1 message delivered via LMTP, got %d", len(msgPage.Items))
	}
	if msgPage.Items[0].Subject != "LMTP Test" {
		t.Fatalf("unexpected subject: %q", msgPage.Items[0].Subject)
	}
}
