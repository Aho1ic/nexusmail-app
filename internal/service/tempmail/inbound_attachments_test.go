//go:build sqlite_fts5

package tempmail

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/domain"
	nexusmail "nexusmail/internal/mail"
	"nexusmail/internal/ports"
)

func TestInboundAttachmentMetadata(t *testing.T) {
	tests := []struct {
		name          string
		mime          string
		hasAttachment bool
	}{
		{
			name: "plain text",
			mime: "Content-Type: text/plain; charset=utf-8\r\n\r\nMessage body.",
		},
		{
			name: "HTML",
			mime: "Content-Type: text/html; charset=utf-8\r\n\r\n<p>Message body.</p>",
		},
		{
			name: "multipart alternative",
			mime: "Content-Type: multipart/alternative; boundary=parts\r\n\r\n" +
				"--parts\r\nContent-Type: text/plain\r\n\r\nMessage body.\r\n" +
				"--parts\r\nContent-Type: text/html\r\n\r\n<p>Message body.</p>\r\n--parts--\r\n",
		},
		{
			name: "with attachment",
			mime: "Content-Type: multipart/mixed; boundary=parts\r\n\r\n" +
				"--parts\r\nContent-Type: text/plain\r\n\r\nMessage body.\r\n" +
				"--parts\r\nContent-Type: text/plain\r\n" +
				"Content-Disposition: attachment; filename=note.txt\r\n" +
				"Content-Transfer-Encoding: base64\r\n\r\naGVsbG8=\r\n--parts--\r\n",
			hasAttachment: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, blobs, svc, pub := setupTestServices(t)
			ctx := context.Background()
			dom := domain.TempDomain{
				Domain: "inbound.domain", BaseDomain: "inbound.domain", Kind: "exact",
				Ingress: "direct", Status: "active", SupportsSingle: true,
			}
			if err := repo.CreateTempDomain(ctx, &dom); err != nil {
				t.Fatal(err)
			}
			mailbox, err := svc.CreateMailbox(ctx, CreateMailboxInput{DomainID: &dom.ID, LocalPart: "inbox"})
			if err != nil {
				t.Fatal(err)
			}

			var queued []domain.TempMessage
			pipe := NewInboundPipe(repo, repo, repo, repo, blobs, pub, func(msg domain.TempMessage) {
				queued = append(queued, msg)
			}, 10<<20, "test-instance", 30*time.Minute)
			raw := "From: sender@example.test\r\nTo: inbox@inbound.domain\r\n" +
				"Subject: Attachment metadata\r\nMIME-Version: 1.0\r\n" + tt.mime
			results, err := pipe.Accept(ctx, InboundEnvelope{
				From: "sender@example.test", To: []string{mailbox.Address}, Ingress: "webhook",
			}, strings.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			if len(results) != 1 || results[0].Status != "delivered" {
				t.Fatalf("unexpected delivery result: %+v", results)
			}

			stored, err := repo.GetTempMessage(ctx, results[0].MessageID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.HasAttachments != tt.hasAttachment {
				t.Fatalf("has_attachments = %v, want %v", stored.HasAttachments, tt.hasAttachment)
			}
			var attachments []nexusmail.AttachmentHeader
			if err := json.Unmarshal([]byte(stored.AttachmentsJSON), &attachments); err != nil {
				t.Fatalf("decode attachment metadata: %v", err)
			}
			if !tt.hasAttachment {
				if stored.AttachmentsJSON != "[]" {
					t.Fatalf("empty attachment metadata = %q, want []", stored.AttachmentsJSON)
				}
			} else {
				want := nexusmail.AttachmentHeader{Index: 0, Filename: "note.txt", ContentType: "text/plain", SizeBytes: 5}
				if len(attachments) != 1 || attachments[0] != want {
					t.Fatalf("unexpected attachment metadata: %+v", attachments)
				}
			}
			if stored.BodyText == "" && stored.BodyHTML == "" {
				t.Fatal("message body was lost during ingestion")
			}
			if len(queued) != 1 || queued[0].AttachmentsJSON != stored.AttachmentsJSON {
				t.Fatal("policy queue and stored attachment metadata differ")
			}
			page, err := repo.ListTempMessages(ctx, ports.TempMessageFilter{MailboxID: &mailbox.ID})
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Items) != 1 || page.Items[0].AttachmentsJSON != stored.AttachmentsJSON {
				t.Fatal("list and detail attachment metadata differ")
			}
		})
	}
}
