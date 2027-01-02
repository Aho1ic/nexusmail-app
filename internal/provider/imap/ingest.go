package imap

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"nexusmail/internal/domain"
	mailparser "nexusmail/internal/mail"
	"nexusmail/internal/ports"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Turning a fetched IMAP message into rows: header decoding, address formatting,
// and the batched write.

// pendingMessage is one row ready to be flushed by the supervisor at the end
// of a UID chunk. input is the message + mailbox mapping; attachments are
// kept here so the batch can persist them with the same writeMu section.
type pendingMessage struct {
	input       ports.MessageInput
	attachments []domain.Attachment
	fetched     *imapclient.FetchMessageBuffer
	uid         uint32
}

// buildFetchedMessage turns an IMAP FetchMessageBuffer into the shape the
// repository ingests. It does no I/O: the supervisor collects a chunk and
// flushes it under one transaction.
//
// A message without an Envelope is one whose header the server never handed over
// (see fetchSingleMessage). It is stored with what is known, its date and size.
func (s *Supervisor) buildFetchedMessage(mailbox domain.Mailbox, fetched *imapclient.FetchMessageBuffer) (ports.MessageInput, []domain.Attachment) {
	envelope := fetched.Envelope
	if envelope == nil {
		envelope = &goimap.Envelope{}
	}
	rfcID := strings.TrimSpace(envelope.MessageID)
	dedupeSource := rfcID + "\x00" + strconv.FormatInt(fetched.RFC822Size, 10)
	if rfcID == "" {
		dedupeSource = fmt.Sprintf("%d:%d:%d:%d", mailbox.ID, mailbox.UIDValidity, fetched.UID, fetched.RFC822Size)
	}
	digest := sha256.Sum256([]byte(dedupeSource))
	from := addresses(envelope.From)
	to := addresses(envelope.To)
	cc := addresses(envelope.Cc)
	// Reply-To is kept structured: a reply goes there when it is set, and the
	// composer used to dig an address out of the sender's display text instead,
	// so replies to lists and support desks reached the wrong mailbox
	// (2026-12-01 R12).
	replyTo := addresses(envelope.ReplyTo)
	fromJSON, _ := json.Marshal(from)
	replyToJSON, _ := json.Marshal(replyTo)
	toJSON, _ := json.Marshal(to)
	ccJSON, _ := json.Marshal(cc)
	now := time.Now().UnixMilli()
	received := fetched.InternalDate.UnixMilli()
	if received == 0 {
		received = now
	}
	message := domain.Message{
		AccountID: mailbox.AccountID, Direction: "incoming", DedupeKey: digest[:], Subject: envelope.Subject,
		Sender: strings.Join(from, " "), Recipients: strings.Join(append(to, cc...), " "), FromJSON: string(fromJSON), ToJSON: string(toJSON), CCJSON: string(ccJSON),
		BCCJSON: "[]", ReplyToJSON: string(replyToJSON), ReferencesJSON: "[]", BodyState: "metadata", SizeBytes: fetched.RFC822Size,
		ReceivedAt: received, IsRead: hasFlag(fetched.Flags, goimap.FlagSeen), IsStarred: hasFlag(fetched.Flags, goimap.FlagFlagged), CreatedAt: now, UpdatedAt: now,
	}
	if rfcID != "" {
		message.RFCMessageID = &rfcID
	}
	if !envelope.Date.IsZero() {
		value := envelope.Date.UnixMilli()
		message.SentAt = &value
	}
	flagValues := make([]string, len(fetched.Flags))
	for i, flag := range fetched.Flags {
		flagValues[i] = string(flag)
	}
	var attachments []domain.Attachment
	if fetched.BodyStructure != nil {
		fetched.BodyStructure.Walk(func(path []int, part goimap.BodyStructure) bool {
			single, ok := part.(*goimap.BodyStructureSinglePart)
			if !ok {
				return true
			}
			disposition := single.Disposition()
			var dispositionParams map[string]string
			if disposition != nil {
				dispositionParams = disposition.Params
			}
			filename := mailparser.AttachmentFilename(dispositionParams, single.Params)
			if filename == "" && disposition == nil {
				return true
			}
			dispositionValue := "attachment"
			if disposition != nil && strings.EqualFold(disposition.Value, "inline") {
				dispositionValue = "inline"
			}
			partValues := make([]string, len(path))
			for i, value := range path {
				partValues[i] = strconv.Itoa(value)
			}
			att := domain.Attachment{PartID: strings.Join(partValues, "."), Filename: filename, ContentType: single.MediaType(), Disposition: dispositionValue, SizeBytes: int64(single.Size), FetchState: "metadata", CreatedAt: now, UpdatedAt: now}
			if single.ID != "" {
				value := single.ID
				att.ContentID = &value
			}
			attachments = append(attachments, att)
			// The paperclip in the message list means "this mail carries a file you
			// can download", so an inline part does not raise it: a CID image the
			// body references — a signature logo, a tracking pixel — is part of how
			// the mail is rendered, not something the user has to save, and counting
			// those would mark most marketing mail as having attachments. Inline
			// parts are still stored above, because the reading pane resolves the
			// body's cid: references through them.
			if dispositionValue == "attachment" {
				message.HasAttachments = true
			}
			return true
		})
	}
	return ports.MessageInput{
		Message:      &message,
		MailboxID:    mailbox.ID,
		UID:          uint32(fetched.UID),
		Flags:        flagValues,
		InternalDate: fetched.InternalDate,
	}, attachments
}

// flushPending commits a chunk of built messages under a single writeMu and
// announces the rows it created. Attachments are written in the same
// single-transaction section; MessageID on each attachment is patched to the id
// the repository assigned.
//
// existing marks a chunk of mail the user already had — a first import or a
// UIDVALIDITY rebuild — as opposed to mail that just arrived. Announcing either
// kind one NEW_EMAIL per row is what flooded clients: the hub drops a socket whose
// 64-event buffer overflows, so a 100-row chunk cut the watching client off, and
// the browser raised a desktop notification for every message. Existing mail is
// therefore one quiet MESSAGE_UPDATED per chunk, and new mail beyond newMailBurst
// is one NEW_EMAIL. A fresh verification code is announced on its own either way:
// it is the one thing in a batch that cannot wait for the user to look.
//
// The batch events carry {"bulk": true, "count", "account_id", "mailbox_id"} and no
// message_id, the shape MarkRead already publishes.
func (s *Supervisor) flushPending(ctx context.Context, mailbox domain.Mailbox, pending []pendingMessage, existing bool) error {
	inputs := make([]ports.MessageInput, len(pending))
	for i, item := range pending {
		inputs[i] = item.input
	}
	ids, created, err := s.repo.BatchCreateOrUpdateMessages(ctx, inputs)
	if err != nil {
		return err
	}
	// Patch attachment rows with the now-known message ids, then batch upsert.
	var attachments []domain.Attachment
	for i, item := range pending {
		if len(item.attachments) == 0 {
			continue
		}
		for j := range item.attachments {
			item.attachments[j].MessageID = ids[i]
		}
		attachments = append(attachments, item.attachments...)
	}
	if len(attachments) > 0 {
		if err := s.repo.BatchUpsertAttachments(ctx, attachments); err != nil {
			return err
		}
	}
	createdCount := 0
	for _, isNew := range created {
		if isNew {
			createdCount++
		}
	}
	oneByOne := !existing && createdCount <= newMailBurst
	batched := 0
	for i, item := range pending {
		if !created[i] {
			continue
		}
		data := map[string]any{"message_id": ids[i], "account_id": mailbox.AccountID, "mailbox_id": mailbox.ID}
		// The body is still empty at this point, so only the subject can be
		// scanned. It catches the common "【服务】验证码 123456" shape without
		// waiting for the prefetch; fetchBody re-runs detection on the full
		// text and replaces this notification.
		hasCode := false
		if item.fetched.Envelope != nil && withinOTPWindow(item.fetched.InternalDate) {
			if code, ok := mailparser.DetectOTP(item.fetched.Envelope.Subject, "", ""); ok {
				data["otp_code"] = code
				data["otp_subject"] = item.fetched.Envelope.Subject
				hasCode = true
			}
		}
		if oneByOne || hasCode {
			s.events.Publish(ports.Event{Type: "NEW_EMAIL", Data: data})
			continue
		}
		batched++
	}
	if batched > 0 {
		kind := "NEW_EMAIL"
		if existing {
			kind = "MESSAGE_UPDATED"
		}
		s.events.Publish(ports.Event{Type: kind, Data: map[string]any{
			"bulk": true, "count": batched, "account_id": mailbox.AccountID, "mailbox_id": mailbox.ID,
		}})
	}
	return nil
}

func imapAddresses(input []goimap.Address) []*mail.Address {
	result := make([]*mail.Address, 0, len(input))
	for _, value := range input {
		if value.Addr() != "" {
			result = append(result, &mail.Address{Name: value.Name, Address: value.Addr()})
		}
	}
	return result
}

func encodeMailAddresses(input []*mail.Address) string {
	values := make([]string, 0, len(input))
	for _, value := range input {
		values = append(values, formatAddress(value.Name, value.Address))
	}
	encoded, _ := json.Marshal(values)
	return string(encoded)
}

// specialsInDisplayName are the RFC 5322 "specials" that force a display name to
// be quoted. A bare UTF-8 name needs no quoting, which is what keeps the stored
// form readable.
const specialsInDisplayName = `()<>[]:;@\,."`

// formatAddress renders "Name <addr>" without RFC 2047 encoding. net/mail's
// Address.String() cannot be used here: it re-encodes every non-ASCII display
// name into an encoded-word, so a name go-imap had already decoded came back out
// as a literal "=?utf-8?q?...?=" — visible in the UI and indexed that way by
// FTS5, which also made the readable name unsearchable. Quoting still follows
// RFC 5322 so the result round-trips through mail.ParseAddress when a draft
// built from these values is sent.
func formatAddress(name, address string) string {
	// Whitespace is collapsed to single spaces. A CR or LF here is either a folded
	// header the decoder left behind or an injection attempt; it has to go, but as a
	// space rather than by deletion, so the two sides of the break do not fuse into
	// one word. This value is parsed back and written into an outgoing draft.
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return address
	}
	if strings.ContainsAny(name, specialsInDisplayName) {
		var quoted strings.Builder
		quoted.Grow(len(name) + 2)
		quoted.WriteByte('"')
		for _, r := range name {
			if r == '"' || r == '\\' {
				quoted.WriteByte('\\')
			}
			quoted.WriteRune(r)
		}
		quoted.WriteByte('"')
		name = quoted.String()
	}
	return name + " <" + address + ">"
}

func addresses(input []goimap.Address) []string {
	result := make([]string, 0, len(input))
	for _, value := range input {
		if value.Addr() != "" {
			result = append(result, formatAddress(value.Name, value.Addr()))
		}
	}
	return result
}

func hasFlag(flags []goimap.Flag, target goimap.Flag) bool {
	for _, flag := range flags {
		if flag == target {
			return true
		}
	}
	return false
}
