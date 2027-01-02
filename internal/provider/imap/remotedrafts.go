package imap

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"

	"nexusmail/internal/domain"
	mailparser "nexusmail/internal/mail"
	"nexusmail/internal/ports"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Remote draft synchronisation and the Sent APPEND.

func (s *Supervisor) SyncDraft(ctx context.Context, draftID int64) error {
	draft, attachments, err := s.repo.GetDraft(ctx, draftID)
	if err != nil {
		return err
	}
	if draft.Status != "draft" && draft.Status != "failed" && draft.Status != "unknown" {
		return nil
	}
	if draft.RemoteIncomplete {
		// Its row lacks what the provider's copy holds; replacing the copy with it
		// would drop that content (2026-12-01 R02).
		return nil
	}
	account, err := s.repo.GetAccount(ctx, draft.AccountID)
	if err != nil {
		return err
	}
	mailbox, err := s.draftMailbox(ctx, draft)
	if err != nil {
		return ports.Unavailablef("remote drafts mailbox is unavailable")
	}
	to, err := decodeDraftAddresses(draft.ToJSON)
	if err != nil {
		return err
	}
	cc, err := decodeDraftAddresses(draft.CCJSON)
	if err != nil {
		return err
	}
	bcc, err := decodeDraftAddresses(draft.BCCJSON)
	if err != nil {
		return err
	}
	outgoingAttachments := make([]mailparser.OutgoingAttachment, 0, len(attachments))
	var closers []interface{ Close() error }
	defer func() {
		for _, closer := range closers {
			_ = closer.Close()
		}
	}()
	for _, attachment := range attachments {
		blob, err := s.repo.GetBlob(ctx, attachment.BlobID)
		if err != nil {
			return err
		}
		reader, err := s.blobs.Open(ctx, blob)
		if err != nil {
			return err
		}
		closers = append(closers, reader)
		outgoingAttachments = append(outgoingAttachments, mailparser.OutgoingAttachment{Filename: attachment.Filename, ContentType: attachment.ContentType, Data: reader})
	}
	payload, err := mailparser.Compose(mailparser.Outgoing{
		MessageID: draft.RFCMessageID, From: mail.Address{Name: account.DisplayName, Address: account.Email},
		To: to, CC: cc, BCC: bcc, Subject: draft.Subject, BodyText: draft.BodyText, Attachments: outgoingAttachments,
		// A draft may have no recipient yet, and its Bcc must survive for the next device to edit it (2026-12-01 R90).
		Draft: true,
	})
	if err != nil {
		return err
	}
	rt, err := s.runtime(account.ID)
	if err != nil {
		return err
	}
	rt.lock()
	defer rt.unlock()
	client := rt.client.Load()
	if client == nil {
		return ports.Unavailablef("account is offline")
	}
	command := client.Append(mailbox.RemoteName, int64(len(payload)), &goimap.AppendOptions{Flags: []goimap.Flag{goimap.FlagDraft}, Time: time.Now()})
	if _, err := command.Write(payload); err != nil {
		_ = command.Close()
		return err
	}
	if err := command.Close(); err != nil {
		return err
	}
	appended, err := command.Wait()
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	if appended.UID == 0 {
		// No APPENDUID: a server without UIDPLUS does not say where the copy
		// landed. The zero that comes back used to be stored as the copy's UID, so
		// the next sync "replaced" UID 0 and every revision stayed in Drafts, and a
		// second draft collided with the first on the (mailbox, uid) unique index.
		// The copy is found by its Message-ID instead; if even that fails, no UID is
		// stored rather than a wrong one.
		uid, validity := replaceDraftCopies(client, mailbox.RemoteName, draft.RFCMessageID)
		return s.repo.RecordDraftPush(ctx, draft.ID, draft.UpdatedAt, mailbox.ID, validity, uid, now)
	}
	// The copy being replaced is in this mailbox only when the row says so: a UID
	// and UIDVALIDITY name a message within one mailbox, and an account may have
	// several drafts folders whose UIDVALIDITY happen to match (2026-12-18 R02).
	if draft.RemoteMailboxID != nil && *draft.RemoteMailboxID == mailbox.ID &&
		draft.RemoteUID != nil && draft.RemoteUIDValidity != nil && *draft.RemoteUIDValidity == appended.UIDValidity {
		if _, selectErr := client.Select(mailbox.RemoteName, nil).Wait(); selectErr == nil {
			// Best effort, as it always was: the new copy is in place either way.
			_ = deleteDraftCopies(client, goimap.UIDSetNum(goimap.UID(*draft.RemoteUID)))
		}
	}
	return s.repo.RecordDraftPush(ctx, draft.ID, draft.UpdatedAt, mailbox.ID, appended.UIDValidity, uint32(appended.UID), now)
}

// draftMailbox is where a draft's copy is written: the mailbox its last copy
// went to while that folder is still known, otherwise the account's drafts
// folder. Writing the new copy beside the old one lets it be replaced in place.
func (s *Supervisor) draftMailbox(ctx context.Context, draft domain.Draft) (domain.Mailbox, error) {
	if draft.RemoteMailboxID != nil {
		if mailbox, err := s.repo.GetMailbox(ctx, *draft.RemoteMailboxID); err == nil &&
			mailbox.AccountID == draft.AccountID && mailbox.Role == "drafts" {
			return mailbox, nil
		}
	}
	return s.repo.GetMailboxByRole(ctx, draft.AccountID, "drafts")
}

// replaceDraftCopies locates a draft's copies in its remote mailbox by Message-ID,
// keeps the newest — the one just appended, since UIDs only grow — and retires the
// rest. It returns the kept copy's UID and the mailbox's UIDVALIDITY, or zeros when
// the copy cannot be found, which the repository stores as "no remote UID".
func replaceDraftCopies(client *imapclient.Client, remoteName, messageID string) (uint32, uint32) {
	selected, err := client.Select(remoteName, nil).Wait()
	if err != nil {
		return 0, 0
	}
	uids, err := searchMessageID(client, messageID)
	if err != nil || len(uids) == 0 {
		return 0, 0
	}
	newest := slices.Max(uids)
	var older goimap.UIDSet
	for _, uid := range uids {
		if uid != newest {
			older.AddNum(uid)
		}
	}
	if len(older) > 0 {
		_ = deleteDraftCopies(client, older)
	}
	return uint32(newest), selected.UIDValidity
}

// searchMessageID lists the UIDs in the selected mailbox carrying messageID.
func searchMessageID(client *imapclient.Client, messageID string) ([]goimap.UID, error) {
	if strings.TrimSpace(messageID) == "" {
		return nil, nil
	}
	criteria := &goimap.SearchCriteria{Header: []goimap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: messageID}}}
	result, err := client.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return nil, err
	}
	return result.AllUIDs(), nil
}

// deleteDraftCopies flags copies in the selected mailbox \Deleted and, where the
// server can scope it, expunges exactly them. Without UIDPLUS they stay flagged: a
// plain EXPUNGE would also remove whatever else the user marked deleted there.
func deleteDraftCopies(client *imapclient.Client, uids goimap.UIDSet) error {
	if _, err := client.Store(uids, &goimap.StoreFlags{Op: goimap.StoreFlagsAdd, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}, nil).Collect(); err != nil {
		return err
	}
	if client.Caps().Has(goimap.CapUIDPlus) {
		_, err := client.UIDExpunge(uids).Collect()
		return err
	}
	return nil
}

func (s *Supervisor) DeleteRemoteDraft(ctx context.Context, draftID int64) error {
	draft, _, err := s.repo.GetDraft(ctx, draftID)
	if err != nil {
		return err
	}
	return s.DeleteRemoteDraftCopy(ctx, draft)
}

// DeleteRemoteDraftCopy removes the provider's copy of a draft described by its
// row as it was read, so the caller can delete the row first and still reach the
// copy. Looked up by id after the local delete, the row was gone, the lookup said
// "not found", and that was taken for "the provider has no copy": the copy stayed
// in Drafts and the next sync brought the draft back (2026-12-01 R15).
func (s *Supervisor) DeleteRemoteDraftCopy(ctx context.Context, draft domain.Draft) error {
	// A draft synced to a server that never reported its UID still has a remote
	// copy, recorded only by the mailbox; it is found by Message-ID below.
	if draft.RemoteMailboxID == nil {
		return nil
	}
	// The copy is in the mailbox the row recorded, not in whichever folder holds
	// the drafts role now: with two drafts folders the same UID and UIDVALIDITY
	// could name another draft (2026-12-18 R02).
	mailbox, err := s.repo.GetMailbox(ctx, *draft.RemoteMailboxID)
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if mailbox.AccountID != draft.AccountID {
		return nil
	}
	rt, err := s.runtime(draft.AccountID)
	if err != nil {
		return err
	}
	rt.lock()
	defer rt.unlock()
	client := rt.client.Load()
	if client == nil {
		return ports.Unavailablef("account is offline")
	}
	selected, err := client.Select(mailbox.RemoteName, nil).Wait()
	if err != nil {
		return err
	}
	if draft.RemoteUID == nil {
		found, err := searchMessageID(client, draft.RFCMessageID)
		if err != nil || len(found) == 0 {
			return err
		}
		return deleteDraftCopies(client, goimap.UIDSetNum(found...))
	}
	if draft.RemoteUIDValidity != nil && selected.UIDValidity != *draft.RemoteUIDValidity {
		return nil
	}
	return deleteDraftCopies(client, goimap.UIDSetNum(goimap.UID(*draft.RemoteUID)))
}

func (s *Supervisor) storeRemoteDraft(ctx context.Context, mailbox domain.Mailbox, fetched *imapclient.FetchMessageBuffer, raw []byte) (bool, int64, error) {
	if fetched.Envelope == nil {
		return false, 0, nil
	}
	parsed := mailparser.Parsed{}
	if len(raw) > 0 {
		value, err := mailparser.Parse(bytes.NewReader(raw))
		if err != nil {
			return false, 0, err
		}
		parsed = value
	}
	// Drafts written here are stored with the brackets, and the envelope gives the id without them.
	rfcID := mailparser.BracketID(fetched.Envelope.MessageID)
	if rfcID == "" {
		rfcID = fmt.Sprintf("<remote-%d-%d-%d-%d@nexusmail.local>", mailbox.AccountID, mailbox.ID, mailbox.UIDValidity, fetched.UID)
	}
	to := parsed.To
	cc := parsed.CC
	bcc := parsed.BCC
	if len(to) == 0 {
		to = imapAddresses(fetched.Envelope.To)
	}
	if len(cc) == 0 {
		cc = imapAddresses(fetched.Envelope.Cc)
	}
	remoteTime := fetched.InternalDate.UnixMilli()
	if remoteTime <= 0 {
		remoteTime = time.Now().UnixMilli()
	}
	mailboxID, validity, uid := mailbox.ID, mailbox.UIDValidity, uint32(fetched.UID)
	draft := domain.Draft{
		AccountID: mailbox.AccountID, RFCMessageID: rfcID, Revision: 1,
		ToJSON: encodeMailAddresses(to), CCJSON: encodeMailAddresses(cc), BCCJSON: encodeMailAddresses(bcc),
		Subject: fetched.Envelope.Subject, BodyText: parsed.Text, Status: "draft", RemoteSyncState: "synced",
		RemoteMailboxID: &mailboxID, RemoteUIDValidity: &validity, RemoteUID: &uid, RemoteUpdatedAt: &remoteTime,
		// The row holds recipients, subject and text only. A copy with attachments,
		// one too large to fetch inline (no body at all), or one whose structure the
		// server could not give, is shown but never saved over or sent from here
		// (2026-12-01 R02).
		RemoteIncomplete: (len(raw) == 0 && fetched.RFC822Size > 0) || fetched.BodyStructure == nil || hasAttachmentParts(fetched.BodyStructure),
		CreatedAt:        remoteTime, UpdatedAt: remoteTime,
	}
	if parsed.Subject != "" {
		draft.Subject = parsed.Subject
	}
	reconciled, changed, err := s.repo.ReconcileRemoteDraft(ctx, &draft)
	return changed, reconciled.ID, err
}

// hasAttachmentParts reports whether a message's structure has a part ingest would
// list as an attachment: one with a filename or a Content-Disposition.
func hasAttachmentParts(structure goimap.BodyStructure) bool {
	if structure == nil {
		return false
	}
	found := false
	structure.Walk(func(_ []int, part goimap.BodyStructure) bool {
		if single, ok := part.(*goimap.BodyStructureSinglePart); ok && (single.Filename() != "" || single.Disposition() != nil) {
			found = true
		}
		return !found
	})
	return found
}

func (s *Supervisor) AppendSent(ctx context.Context, accountID int64, payload []byte) error {
	mailbox, err := s.repo.GetMailboxByRole(ctx, accountID, "sent")
	if err != nil {
		return ports.Unavailablef("remote sent mailbox is unavailable")
	}
	rt, err := s.runtime(accountID)
	if err != nil {
		return err
	}
	lost, err := s.fileSentCopy(rt, mailbox, payload)
	if !lost {
		return err
	}
	// Not finding out is no reason to lose the copy, and two are better than none: it is written without another look, on a
	// connection of its own, because the command loop reads every folder on its next one first.
	client, err := s.connect(ctx, rt.account, nil, s.commandStallOrDefault())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	return appendSeen(client, mailbox.RemoteName, payload)
}

// fileSentCopy writes the copy over the command connection. Some mailboxes are set to file what they send themselves,
// whatever the preset says, so it looks for that first and then leaves a second one out. lost reports that the look has cost
// the connection, or the writing over it, and that nothing was written.
func (s *Supervisor) fileSentCopy(rt *runtime, mailbox domain.Mailbox, payload []byte) (lost bool, err error) {
	rt.lock()
	defer rt.unlock()
	client := rt.client.Load()
	if client == nil {
		return false, ports.Unavailablef("account is offline")
	}
	// Closing is all that ends a command nobody answers. The command loop notices and connects again.
	timer := time.AfterFunc(s.sentLookOrDefault(), func() { _ = client.Close() })
	there, err := holdsSentCopy(client, mailbox, payload)
	inTime := timer.Stop()
	var answer *goimap.Error
	refused := errors.As(err, &answer) && (answer.Type == goimap.StatusResponseTypeNo || answer.Type == goimap.StatusResponseTypeBad)
	switch {
	case there:
		return false, nil
	case !inTime || err != nil && !refused:
		return true, nil
	}
	err = appendSeen(client, mailbox.RemoteName, payload)
	// A server may take nothing into a mailbox this connection has opened read-only: QQ seems to (appendSubmissionSent in mobilebridge).
	// It has said no, so nothing was written, and another connection may be let.
	refused = errors.As(err, &answer) && (answer.Type == goimap.StatusResponseTypeNo || answer.Type == goimap.StatusResponseTypeBad)
	return refused, err
}

func appendSeen(client *imapclient.Client, remoteName string, payload []byte) error {
	command := client.Append(remoteName, int64(len(payload)), &goimap.AppendOptions{Flags: []goimap.Flag{goimap.FlagSeen}, Time: time.Now()})
	_, writeErr := command.Write(payload)
	closeErr := command.Close()
	// Asked for also when nothing could be written: a server may refuse before it has taken the message, and only the answer says so.
	if _, err := command.Wait(); err != nil {
		return err
	}
	return cmp.Or(writeErr, closeErr)
}

// holdsSentCopy reports whether the Sent mailbox has the message payload is a copy of already. What the search names is read
// before it is believed: one server matches part of an ID, and another answers with mail that has nothing of it.
func holdsSentCopy(client *imapclient.Client, mailbox domain.Mailbox, payload []byte) (bool, error) {
	id := mailparser.ParseHeader(payload).MessageID
	if id == "" {
		return false, nil
	}
	if _, err := client.Select(mailbox.RemoteName, &goimap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return false, err
	}
	uids, err := searchMessageID(client, id)
	if err != nil || len(uids) == 0 {
		return false, err
	}
	slices.Sort(uids)
	header := &goimap.FetchItemBodySection{Specifier: goimap.PartSpecifierHeader, Peek: true}
	items, err := client.Fetch(goimap.UIDSetNum(uids[max(0, len(uids)-sentLookHits):]...), &goimap.FetchOptions{
		UID: true, BodySection: []*goimap.FetchItemBodySection{header},
	}).Collect()
	return slices.ContainsFunc(items, func(item *imapclient.FetchMessageBuffer) bool {
		return strings.EqualFold(mailparser.ParseHeader(item.FindBodySection(header)).MessageID, id)
	}), err
}

func decodeDraftAddresses(raw string) ([]mail.Address, error) {
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, err
	}
	result := make([]mail.Address, 0, len(values))
	for _, value := range values {
		address, err := mail.ParseAddress(value)
		if err != nil {
			return nil, err
		}
		result = append(result, *address)
	}
	return result, nil
}
