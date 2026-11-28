//go:build sqlite_fts5

package lmtp

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/mail"
	"path/filepath"
	"strings"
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

type lmtpFixture struct {
	repo *sqlite.Store
	addr string
}

// startLMTP runs the embedded receiver over a fresh store whose pipeline accepts
// messages up to maxInbound bytes.
func startLMTP(t *testing.T, maxInbound int64) *lmtpFixture {
	t.Helper()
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
	pipe := tempmail.NewInboundPipe(repo, repo, repo, repo, blobs, nil, nil, maxInbound, "inst", 30*time.Minute)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	srv := New(addr, pipe)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return &lmtpFixture{repo: repo, addr: addr}
}

func (f *lmtpFixture) dial(t *testing.T) *gosmtp.Client {
	t.Helper()
	var conn net.Conn
	var err error
	for attempt := 0; attempt < 50; attempt++ {
		if conn, err = net.Dial("tcp", f.addr); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	client := gosmtp.NewClientLMTP(conn)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Hello("localhost"); err != nil {
		t.Fatal(err)
	}
	return client
}

func (f *lmtpFixture) domain(t *testing.T, name, status string, catchAll bool) domain.TempDomain {
	t.Helper()
	dom := domain.TempDomain{Domain: name, BaseDomain: name, Kind: "exact", Status: status, SupportsSingle: true, CatchAll: catchAll}
	if err := f.repo.CreateTempDomain(context.Background(), &dom); err != nil {
		t.Fatal(err)
	}
	return dom
}

func (f *lmtpFixture) mailbox(t *testing.T, dom domain.TempDomain, local string) domain.TempMailbox {
	t.Helper()
	expires := time.Now().Add(30 * time.Minute).UnixMilli()
	mb := domain.TempMailbox{DomainID: dom.ID, LocalPart: local, Address: local + "@" + dom.Domain, ExpiresAt: &expires}
	if err := f.repo.CreateTempMailbox(context.Background(), &mb); err != nil {
		t.Fatal(err)
	}
	return mb
}

func (f *lmtpFixture) messageCount(t *testing.T, mailboxID int64) int {
	t.Helper()
	page, err := f.repo.ListTempMessages(context.Background(), ports.TempMessageFilter{MailboxID: &mailboxID})
	if err != nil {
		t.Fatal(err)
	}
	return len(page.Items)
}

func composeTo(t *testing.T, subject, body string, to ...string) []byte {
	t.Helper()
	recipients := make([]mail.Address, len(to))
	for i, address := range to {
		recipients[i] = mail.Address{Address: address}
	}
	raw, err := nexusmail.Compose(nexusmail.Outgoing{
		From: mail.Address{Address: "sender@example.com"}, To: recipients, Subject: subject, BodyText: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// send runs one DATA and returns the per-recipient refusals (nil when all were
// accepted).
func send(t *testing.T, client *gosmtp.Client, raw []byte) gosmtp.LMTPDataError {
	t.Helper()
	w, err := client.Data()
	if err != nil {
		t.Fatalf("DATA: %v", err)
	}
	if _, err := w.Write(raw); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, err = w.CloseWithLMTPResponse()
	if err == nil {
		return nil
	}
	var refused gosmtp.LMTPDataError
	if !errors.As(err, &refused) {
		t.Fatalf("end of DATA: %v", err)
	}
	return refused
}

// TestLMTPAcceptsCatchAllRecipients is the embedded receiver's half of catch-all.
// The pipeline creates a mailbox for any address on an enabled catch-all domain,
// but RCPT checked only for an existing live mailbox, so every such address was
// refused with 550 before the pipeline could see it.
func TestLMTPAcceptsCatchAllRecipients(t *testing.T) {
	f := startLMTP(t, 10<<20)
	f.domain(t, "catch.test", "active", true)
	f.domain(t, "off.test", "disabled", true)
	f.domain(t, "exact.test", "active", false)

	client := f.dial(t)
	if err := client.Mail("sender@example.com", nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Rcpt("anything@catch.test", nil); err != nil {
		t.Fatalf("RCPT to an enabled catch-all domain: %v", err)
	}
	if err := client.Rcpt("anything@off.test", nil); err == nil {
		t.Error("RCPT to a disabled catch-all domain was accepted")
	}
	if err := client.Rcpt("nobody@exact.test", nil); err == nil {
		t.Error("RCPT to an unknown address on a domain without catch-all was accepted")
	}
	if refused := send(t, client, composeTo(t, "catch-all", "hello", "anything@catch.test")); refused != nil {
		t.Fatalf("catch-all delivery refused: %v", refused)
	}
	created, err := f.repo.GetTempMailboxByAddress(context.Background(), "anything@catch.test")
	if err != nil {
		t.Fatalf("the catch-all mailbox was not created: %v", err)
	}
	if n := f.messageCount(t, created.ID); n != 1 {
		t.Fatalf("the catch-all mailbox holds %d messages, want 1", n)
	}
}

// TestLMTPRefusesAnOversizeMessageAndKeepsTheSession pins the size bound. The body
// was read whole with no ceiling before the pipeline refused it, and the refusal
// came back as 451 — a temporary failure the MTA retries until its queue lifetime
// runs out. It has to be a permanent 552, and the rest of the oversize body has to
// be consumed so the next transaction on the connection still parses.
func TestLMTPRefusesAnOversizeMessageAndKeepsTheSession(t *testing.T) {
	f := startLMTP(t, 4096)
	mb := f.mailbox(t, f.domain(t, "lmtp.test", "active", false), "user")

	client := f.dial(t)
	if err := client.Mail("sender@example.com", nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Rcpt(mb.Address, nil); err != nil {
		t.Fatal(err)
	}
	big := composeTo(t, "too big", string(bytes.Repeat([]byte("x"), 64<<10)), mb.Address)
	refused := send(t, client, big)
	if refusal := refused[mb.Address]; refusal == nil || refusal.Code != 552 {
		t.Fatalf("oversize message answered %v, want a 552 for %s", refused, mb.Address)
	}

	// The client keeps its recipient list across transactions until RSET.
	if err := client.Reset(); err != nil {
		t.Fatalf("RSET after the refused message: %v", err)
	}
	if err := client.Mail("sender@example.com", nil); err != nil {
		t.Fatalf("MAIL after the refused message: %v", err)
	}
	if err := client.Rcpt(mb.Address, nil); err != nil {
		t.Fatalf("RCPT after the refused message: %v", err)
	}
	if refused := send(t, client, composeTo(t, "small", "fits", mb.Address)); refused != nil {
		t.Fatalf("the next message on the session was refused: %v", refused)
	}
	if n := f.messageCount(t, mb.ID); n != 1 {
		t.Fatalf("mailbox holds %d messages, want only the small one", n)
	}
}

// TestLMTPRefusesRecipientsThatVanishBeforeData covers a mailbox that expires or is
// deleted between RCPT and the end of DATA. The pipeline leaves such a recipient
// out of its results, and the receiver read "no result" as success: the MTA was
// told 250 for mail that was never stored anywhere.
func TestLMTPRefusesRecipientsThatVanishBeforeData(t *testing.T) {
	f := startLMTP(t, 10<<20)
	dom := f.domain(t, "lmtp.test", "active", false)
	keep := f.mailbox(t, dom, "keep")
	gone := f.mailbox(t, dom, "gone")
	alone := f.mailbox(t, dom, "alone")

	client := f.dial(t)
	if err := client.Mail("sender@example.com", nil); err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{keep.Address, gone.Address} {
		if err := client.Rcpt(address, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.repo.DeleteTempMailbox(context.Background(), gone.ID); err != nil {
		t.Fatal(err)
	}
	refused := send(t, client, composeTo(t, "two", "hello", keep.Address, gone.Address))
	if refused[keep.Address] != nil {
		t.Errorf("the live recipient was refused: %v", refused[keep.Address])
	}
	if refusal := refused[gone.Address]; refusal == nil || refusal.Code != 550 {
		t.Errorf("the vanished recipient answered %v, want 550", refusal)
	}

	// Every recipient gone: the pipeline reports the message as undeliverable,
	// which is permanent too, not the 451 a lookup failure earns.
	if err := client.Reset(); err != nil {
		t.Fatal(err)
	}
	if err := client.Mail("sender@example.com", nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Rcpt(alone.Address, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.DeleteTempMailbox(context.Background(), alone.ID); err != nil {
		t.Fatal(err)
	}
	refused = send(t, client, composeTo(t, "one", "hello", alone.Address))
	if refusal := refused[alone.Address]; refusal == nil || refusal.Code != 550 {
		t.Errorf("the only, vanished recipient answered %v, want 550", refusal)
	}
}

// TestLMTPRefusesAMalformedMessagePermanently covers a message whose header the
// MIME parser cannot read. It was answered 451 with the parser's error as the reply
// text, so the MTA retried a message no retry can fix until its queue lifetime ran
// out, and the reply quoted the offending header line back over the wire.
func TestLMTPRefusesAMalformedMessagePermanently(t *testing.T) {
	f := startLMTP(t, 10<<20)
	mb := f.mailbox(t, f.domain(t, "lmtp.test", "active", false), "user")
	client := f.dial(t)
	if err := client.Mail("sender@example.com", nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Rcpt(mb.Address, nil); err != nil {
		t.Fatal(err)
	}
	refused := send(t, client, []byte("Subject 验证码 123456 no colon here\r\n\r\nbody\r\n"))
	refusal := refused[mb.Address]
	if refusal == nil || refusal.Code/100 != 5 {
		t.Fatalf("a malformed message answered %v, want a permanent 5xx", refusal)
	}
	if strings.Contains(refusal.Message, "123456") {
		t.Fatalf("the reply quotes the message: %q", refusal.Message)
	}
}
