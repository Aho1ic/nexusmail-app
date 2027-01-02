package mobilebridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	stdmail "net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"nexusmail/internal/mail"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Drafts written by the app keep a copy in the account's own Drafts mailbox, so the person's other devices (and
// other mail apps) see them. Only the app's own drafts take part: their Message-ID ends in draftIDDomain, which the
// app gives every draft it creates. A draft another client wrote is never listed, rewritten or removed here.
const (
	draftIDDomain = "@nexusmail.local"
	// maxListedDrafts bounds one listing: the newest UIDs of the Drafts mailbox are examined, not all of them.
	maxListedDrafts = 500
	// maxDraftRichBytes bounds the app's formatting record carried in a header; a larger one is left out and the
	// other device opens the draft as plain text.
	maxDraftRichBytes = 48 << 10
	draftTimeout      = 2 * time.Minute
	draftRichHeader   = "X-NexusMail-Rich"
	draftQuoteHeader  = "X-NexusMail-Quote"
	// A draft may hold more files than one message carries (maxSubmissionAttachmentBytes): the self-hosted web page
	// writes such ones, and only sending refuses them. 34 MiB is about 46.5 MiB once base64-encoded, inside what a
	// device reads back (maxFetchBytes).
	maxDraftAttachments     = 100
	maxDraftAttachmentBytes = 34 << 20
)

type outgoingDraft struct {
	outgoingSubmission
	// Rich is the composer's formatting record (bold runs and where inline images sit), carried so the other
	// device opens the draft as it was written; images refer to their parts by Content-ID.
	Rich string `json:"rich,omitempty"`
	// Quote says where the original under an answer stands in Text. An older version of the app does not know it and has the whole
	// text as the person's own, as it always did.
	Quote *draftQuote `json:"quote,omitempty"`
}

// draftQuote divides a draft's text, in UTF-16 units: the person's own words end at Own, and the original begins at At.
type draftQuote struct {
	Own int `json:"own"`
	At  int `json:"at"`
	// HTML is the original as it was laid out (mail.DraftQuoteHTML); only read back, never given.
	HTML string `json:"html,omitempty"`
}

type savedDraft struct {
	Mailbox     string `json:"mailbox"`
	UIDValidity int64  `json:"uidValidity"`
	UID         int64  `json:"uid"`
}

type listedDraft struct {
	UID       int64  `json:"uid"`
	MessageID string `json:"messageId"`
	DateMs    int64  `json:"dateMs"`
	// TooLarge says that FetchDraftJSON will not read this copy, so that the app does not download it at every sync.
	TooLarge bool `json:"tooLarge"`
}

type draftListing struct {
	Mailbox     string        `json:"mailbox"`
	UIDValidity int64         `json:"uidValidity"`
	Drafts      []listedDraft `json:"drafts"`
	// Complete is false when the mailbox holds more messages than one listing reads; OldestUID is then the oldest
	// UID that was read, and a copy below it may still be there.
	Complete  bool  `json:"complete"`
	OldestUID int64 `json:"oldestUid"`
}

type fetchedDraftAttachment struct {
	Path        string `json:"path"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	ContentID   string `json:"contentId"`
	SizeBytes   int64  `json:"sizeBytes"`
}

type fetchedDraft struct {
	MessageID string `json:"messageId"`
	// From is the bare address the draft is from, so another device can tell which of the mailbox's aliases it was
	// written from.
	From        string                   `json:"from"`
	To          string                   `json:"to"`
	CC          string                   `json:"cc"`
	BCC         string                   `json:"bcc"`
	Subject     string                   `json:"subject"`
	Text        string                   `json:"text"`
	HTML        string                   `json:"html"`
	InReplyTo   string                   `json:"inReplyTo"`
	References  []string                 `json:"references"`
	Rich        string                   `json:"rich"`
	Attachments []fetchedDraftAttachment `json:"attachments"`
	Quote       *draftQuote              `json:"quote,omitempty"`
	Important   bool                     `json:"important,omitempty"`
}

// SaveDraft writes one of the app's drafts to the account's Drafts mailbox and removes the earlier copies of the same
// draft, so the mailbox holds one copy per draft. It returns where the copy now is, as JSON savedDraft: with an empty
// mailbox when the connection ended after the draft had gone out, for the copy may be there. An error means it is not.
func SaveDraft(imapConfig *ConnectConfig, imapSecret string, messageJSON string, handle *CancelHandle) (string, error) {
	if err := validateSubmissionConfig(imapConfig, imapSecret); err != nil {
		return "", err
	}
	if len(messageJSON) > maxSubmissionJSONBytes {
		return "", newError(CodeTooLarge, "draft is too large")
	}
	var message outgoingDraft
	decoder := json.NewDecoder(strings.NewReader(messageJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&message); err != nil || decoder.Decode(new(any)) != io.EOF {
		return "", newError(CodeInvalidArgument, "invalid draft")
	}
	if !isAppDraftID(message.MessageID) {
		return "", newError(CodeInvalidArgument, "invalid draft")
	}
	sender := imapConfig.Username
	if message.FromAddress != "" {
		sender = message.FromAddress
	}
	raw, err := composeDraft(sender, message)
	if err != nil {
		return "", err
	}
	if _, err := submissionRoots(imapConfig.RootCAPEM); err != nil {
		return "", err
	}
	ctx, cancel := draftContext(handle)
	defer cancel()
	var result savedDraft
	handedOver := false
	err = withDraftsMailbox(ctx, *imapConfig, imapSecret, func(client *imapclient.Client, mailbox string) error {
		command := client.Append(mailbox, int64(len(raw)), &goimap.AppendOptions{
			Flags: []goimap.Flag{goimap.FlagDraft, goimap.FlagSeen}, Time: time.Now(),
		})
		if _, err := command.Write(raw); err != nil {
			return err
		}
		handedOver = true
		if err := command.Close(); err != nil {
			return err
		}
		appended, err := command.Wait()
		if refusal := new(goimap.Error); errors.As(err, &refusal) {
			handedOver = false
		}
		if err != nil {
			return err
		}
		selected, err := client.Select(mailbox, nil).Wait()
		if err != nil {
			return err
		}
		copies, err := draftCopies(client, message.MessageID)
		if err != nil {
			return err
		}
		var appendedUID goimap.UID
		if appended != nil && appended.UIDValidity == selected.UIDValidity {
			appendedUID = appended.UID
		}
		keep, older := draftCopiesToRemove(copies, appendedUID)
		if keep == 0 {
			handedOver = false
			return errors.New("the saved draft is not in the drafts mailbox")
		}
		// The new copy is in place; an older one left behind is removed by the next save.
		_ = removeDraftCopies(client, older)
		result = savedDraft{Mailbox: mailbox, UIDValidity: int64(selected.UIDValidity), UID: int64(keep)}
		return nil
	})
	if err != nil && !handedOver {
		return "", draftError(err, ctx)
	}
	if err == nil && result.Mailbox == "" {
		return "", newError(CodeProtocol, "the account has no drafts mailbox")
	}
	encoded, _ := json.Marshal(result)
	return string(encoded), nil
}

// ListDraftsJSON reports the app's drafts in the account's Drafts mailbox, as JSON draftListing. An account without
// a Drafts mailbox answers with an empty mailbox name.
func ListDraftsJSON(imapConfig *ConnectConfig, imapSecret string, handle *CancelHandle) (string, error) {
	if err := validateSubmissionConfig(imapConfig, imapSecret); err != nil {
		return "", err
	}
	if _, err := submissionRoots(imapConfig.RootCAPEM); err != nil {
		return "", err
	}
	ctx, cancel := draftContext(handle)
	defer cancel()
	listing := draftListing{Drafts: []listedDraft{}}
	err := withDraftsMailbox(ctx, *imapConfig, imapSecret, func(client *imapclient.Client, mailbox string) error {
		selected, err := client.Select(mailbox, nil).Wait()
		if err != nil {
			return err
		}
		found, oldest, err := listAppDrafts(client, "")
		if err != nil {
			return err
		}
		listing = draftListing{
			Mailbox: mailbox, UIDValidity: int64(selected.UIDValidity), Drafts: found, Complete: oldest == 0, OldestUID: int64(oldest),
		}
		return nil
	})
	if err != nil {
		return "", draftError(err, ctx)
	}
	encoded, _ := json.Marshal(listing)
	return string(encoded), nil
}

// FetchDraftJSON reads one of the app's drafts, writes its attachments into attachmentDir (a clean absolute directory
// the app chose; files are named by their position), and returns the rest as JSON fetchedDraft.
func FetchDraftJSON(imapConfig *ConnectConfig, imapSecret string, mailbox string, uidValidity int64, uid int64, attachmentDir string, handle *CancelHandle) (string, error) {
	if err := validateSubmissionConfig(imapConfig, imapSecret); err != nil {
		return "", err
	}
	if mailbox == "" || uid <= 0 || uid > math.MaxUint32 || uidValidity <= 0 || uidValidity > math.MaxUint32 {
		return "", newError(CodeInvalidArgument, "invalid draft identity")
	}
	if attachmentDir == "" || !filepath.IsAbs(attachmentDir) || filepath.Clean(attachmentDir) != attachmentDir {
		return "", newError(CodeInvalidArgument, "destination must be a clean absolute path")
	}
	if _, err := submissionRoots(imapConfig.RootCAPEM); err != nil {
		return "", err
	}
	ctx, cancel := draftContext(handle)
	defer cancel()
	config := *imapConfig
	config.StallSeconds = 30
	client, guard, err := dialIMAP(ctx, config, imapSecret, nil)
	if err != nil {
		return "", draftError(err, ctx)
	}
	defer client.Close()
	guard.watch(ctx)
	defer guard.releaseWatch()
	selected, err := client.Select(mailbox, nil).Wait()
	if err != nil {
		return "", draftError(err, ctx)
	}
	if int64(selected.UIDValidity) != uidValidity {
		return "", newError(CodeProtocol, "mailbox epoch changed; refresh the drafts")
	}
	section := &goimap.FetchItemBodySection{Peek: true}
	items, err := client.Fetch(goimap.UIDSetNum(goimap.UID(uid)), &goimap.FetchOptions{
		UID: true, BodySection: []*goimap.FetchItemBodySection{section},
	}).Collect()
	if err != nil {
		return "", draftError(err, ctx)
	}
	if len(items) == 0 {
		return "", newError(CodeProtocol, "draft not found")
	}
	raw := items[0].FindBodySection(section)
	if len(raw) > maxFetchBytes {
		return "", newError(CodeTooLarge, "draft exceeds the parse limit")
	}
	draft, err := readDraft(raw, attachmentDir)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(draft)
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(encoded), nil
}

// DeleteDraft removes every copy of one of the app's drafts from the account's Drafts mailbox: the draft was sent or
// deleted on this device. Nothing else in the mailbox is touched. With upToUID, a copy after that one stays: another
// device wrote it, and the person never saw it here. Zero takes them all.
func DeleteDraft(imapConfig *ConnectConfig, imapSecret string, messageID string, upToUID int64, handle *CancelHandle) error {
	if err := validateSubmissionConfig(imapConfig, imapSecret); err != nil {
		return err
	}
	if !isAppDraftID(messageID) {
		return newError(CodeInvalidArgument, "invalid draft")
	}
	if _, err := submissionRoots(imapConfig.RootCAPEM); err != nil {
		return err
	}
	ctx, cancel := draftContext(handle)
	defer cancel()
	err := withDraftsMailbox(ctx, *imapConfig, imapSecret, func(client *imapclient.Client, mailbox string) error {
		if _, err := client.Select(mailbox, nil).Wait(); err != nil {
			return err
		}
		copies, err := draftCopies(client, messageID)
		if err != nil {
			return err
		}
		if upToUID > 0 {
			copies = slices.DeleteFunc(copies, func(uid goimap.UID) bool { return int64(uid) > upToUID })
		}
		return removeDraftCopies(client, copies)
	})
	if err != nil {
		return draftError(err, ctx)
	}
	return nil
}

func draftContext(handle *CancelHandle) (context.Context, context.CancelFunc) {
	base := context.Background()
	if handle != nil {
		base = handle.ctx
	}
	return context.WithTimeout(base, draftTimeout)
}

func draftError(err error, ctx context.Context) error {
	var bridge *BridgeError
	if errors.As(err, &bridge) {
		return err
	}
	return classify(err, ctx)
}

// withDraftsMailbox connects, finds the Drafts mailbox and runs work on it. Without one, work does not run and the
// call succeeds: there is nowhere to keep a copy.
func withDraftsMailbox(ctx context.Context, config ConnectConfig, secret string, work func(*imapclient.Client, string) error) error {
	config.StallSeconds = 30
	client, guard, err := dialIMAP(ctx, config, secret, nil)
	if err != nil {
		return err
	}
	defer client.Close()
	guard.watch(ctx)
	defer guard.releaseWatch()
	listed, err := client.List("", "*", listAllOptions(client)).Collect()
	if err != nil {
		return err
	}
	mailbox := roleMailbox(listed, goimap.MailboxAttrDrafts, "drafts")
	if mailbox == "" {
		return nil
	}
	return work(client, mailbox)
}

// isAppDraftID admits a Message-ID the app gave one of its drafts: "<id@nexusmail.local>".
func isAppDraftID(id string) bool {
	return validSubmissionMessageID(id) && strings.HasSuffix(strings.ToLower(id), draftIDDomain+">")
}

func sameMessageID(a, b string) bool {
	return strings.EqualFold(strings.Trim(strings.TrimSpace(a), "<>"), strings.Trim(strings.TrimSpace(b), "<>"))
}

// listAppDrafts reads the envelopes of the newest messages in the selected mailbox and keeps the app's drafts, or only
// the copies of one draft when messageID is set. Messages already flagged \Deleted are not drafts any more. When the
// mailbox holds more than maxListedDrafts messages, the oldest UID read is returned; zero means all were read.
func listAppDrafts(client *imapclient.Client, messageID string) ([]listedDraft, goimap.UID, error) {
	search, err := client.UIDSearch(&goimap.SearchCriteria{NotFlag: []goimap.Flag{goimap.FlagDeleted}}, nil).Wait()
	if err != nil {
		return nil, 0, err
	}
	uids := search.AllUIDs()
	sort.Slice(uids, func(i, j int) bool { return uids[i] > uids[j] })
	var oldest goimap.UID
	if len(uids) > maxListedDrafts {
		uids = uids[:maxListedDrafts]
		oldest = uids[len(uids)-1]
	}
	found := []listedDraft{}
	if len(uids) == 0 {
		return found, 0, nil
	}
	items, err := client.Fetch(goimap.UIDSetNum(uids...), &goimap.FetchOptions{
		UID: true, Envelope: true, InternalDate: true, RFC822Size: true,
	}).Collect()
	if err != nil {
		return nil, 0, err
	}
	for _, item := range items {
		if item.Envelope == nil || item.UID == 0 {
			continue
		}
		id := "<" + strings.Trim(item.Envelope.MessageID, "<>") + ">"
		if !isAppDraftID(id) || (messageID != "" && !sameMessageID(id, messageID)) {
			continue
		}
		found = append(found, listedDraft{
			UID: int64(item.UID), MessageID: id, DateMs: item.InternalDate.UnixMilli(), TooLarge: item.RFC822Size > fetchLimit,
		})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].UID > found[j].UID })
	return found, oldest, nil
}

func draftCopies(client *imapclient.Client, messageID string) ([]goimap.UID, error) {
	listed, _, err := listAppDrafts(client, messageID)
	if err != nil {
		return nil, err
	}
	uids := make([]goimap.UID, 0, len(listed))
	for _, draft := range listed {
		uids = append(uids, goimap.UID(draft.UID))
	}
	return uids, nil
}

// draftCopiesToRemove picks the copy this save keeps (the UID the server reported for the APPEND, else the newest:
// UIDs only grow) and the copies to remove: only those older than it. A newer copy was written by another device
// saving the same draft at the same moment; removing it would let the two saves delete each other's copy and leave
// none, which both devices would then read as the draft having been deleted. The newer copy stays, and the other
// device's save, or the next save from either, removes the older one.
func draftCopiesToRemove(copies []goimap.UID, appended goimap.UID) (keep goimap.UID, older []goimap.UID) {
	for _, uid := range copies {
		if uid == appended {
			keep = uid
			break
		}
		if uid > keep {
			keep = uid
		}
	}
	for _, uid := range copies {
		if uid < keep {
			older = append(older, uid)
		}
	}
	return keep, older
}

// removeDraftCopies flags these UIDs \Deleted and expunges exactly them. A server without UIDPLUS can only expunge
// everything flagged \Deleted in the mailbox, so it is asked to only when these are the only such messages; otherwise
// the copies stay flagged, which every client already treats as gone, and listings skip them.
func removeDraftCopies(client *imapclient.Client, uids []goimap.UID) error {
	if len(uids) == 0 {
		return nil
	}
	set := goimap.UIDSetNum(uids...)
	if err := client.Store(set, &goimap.StoreFlags{Op: goimap.StoreFlagsAdd, Silent: true, Flags: []goimap.Flag{goimap.FlagDeleted}}, nil).Close(); err != nil {
		return err
	}
	if client.Caps().Has(goimap.CapUIDPlus) {
		return client.UIDExpunge(set).Close()
	}
	flagged, err := client.UIDSearch(&goimap.SearchCriteria{Flag: []goimap.Flag{goimap.FlagDeleted}}, nil).Wait()
	if err != nil {
		return err
	}
	for _, uid := range flagged.AllUIDs() {
		if !set.Contains(uid) {
			return nil
		}
	}
	return client.Expunge().Close()
}

// composeDraft is composeSubmission for a draft: recipients may be missing, Bcc is kept in the header (a draft is
// read back, not delivered), and the formatting record rides in its own header.
func composeDraft(sender string, input outgoingDraft) ([]byte, error) {
	bad := func() ([]byte, error) { return nil, newError(CodeInvalidArgument, "invalid draft") }
	if len(input.Text) > maxSubmissionTextBytes || len(input.HTML) > maxSubmissionTextBytes || len(input.Subject) > 4096 || len(input.References) > 100 {
		return bad()
	}
	for _, header := range []string{sender, input.To, input.CC, input.BCC, input.Subject, input.InReplyTo} {
		if len(header) > maxSubmissionHeaderBytes || strings.ContainsFunc(header, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return bad()
		}
	}
	if input.InReplyTo != "" && !validSubmissionMessageID(input.InReplyTo) {
		return bad()
	}
	for _, id := range input.References {
		if !validSubmissionMessageID(id) {
			return bad()
		}
	}
	from, err := stdmail.ParseAddress(sender)
	if err != nil || !strings.Contains(from.Address, "@") {
		return bad()
	}
	if input.FromName != "" && len(input.FromName) <= 256 && !strings.ContainsFunc(input.FromName, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		from.Name = input.FromName
	}
	// A recipient list the user has not finished typing is kept as it parses; one that does not parse yet is dropped
	// from the copy rather than refusing to save the draft.
	lists := make([][]stdmail.Address, 3)
	for i, header := range []string{input.To, input.CC, input.BCC} {
		if strings.TrimSpace(header) == "" {
			continue
		}
		addresses, err := stdmail.ParseAddressList(header)
		if err != nil {
			continue
		}
		for _, address := range addresses {
			if strings.Contains(address.Address, "@") && len(address.Address) <= 254 {
				lists[i] = append(lists[i], *address)
			}
		}
	}
	for _, attachment := range input.Attachments {
		if attachment.ContentID != "" && (input.HTML == "" || !validContentID(attachment.ContentID)) {
			return bad()
		}
	}
	attachments, closeAttachments, err := openSubmissionAttachments(input.Attachments, maxDraftAttachments, maxDraftAttachmentBytes)
	if err != nil {
		return nil, err
	}
	defer closeAttachments()
	rich := ""
	if len(input.Rich) <= maxDraftRichBytes && json.Valid([]byte(input.Rich)) {
		rich = input.Rich
	}
	quote := ""
	if input.Quote != nil {
		if input.Quote.Own < 0 || input.Quote.At < input.Quote.Own || input.Quote.At > maxSubmissionTextBytes {
			return bad()
		}
		quote = strconv.Itoa(input.Quote.Own) + " " + strconv.Itoa(input.Quote.At)
	}
	raw, err := mail.Compose(mail.Outgoing{
		MessageID: input.MessageID, From: *from, To: lists[0], CC: lists[1], BCC: lists[2],
		Subject: input.Subject, BodyText: input.Text, BodyHTML: input.HTML, InReplyTo: input.InReplyTo, References: input.References,
		Attachments: attachments, Draft: true, DraftRich: rich, DraftQuote: quote, Important: input.Important,
	})
	if err != nil {
		return bad()
	}
	return raw, nil
}

// draftText is the text as the author left it, blank lines around it included. A server that stores the draft in a form
// of its own may end the text with one more line. The formatting record tells: it has the text's length in UTF-16 units,
// and fits no other text. Without one a last line end is dropped, or it would come back once more from every device.
func draftText(parsed mail.Parsed, rich string) string {
	if strings.TrimSpace(parsed.RawText) != parsed.Text {
		return parsed.Text
	}
	trimmed := strings.TrimSuffix(parsed.RawText, "\n")
	var record struct {
		Length int `json:"length"`
	}
	if rich != "" && json.Unmarshal([]byte(rich), &record) == nil {
		for _, text := range []string{parsed.RawText, trimmed, parsed.Text} {
			if len(utf16.Encode([]rune(text))) == record.Length {
				return text
			}
		}
	}
	return trimmed
}

// readDraft parses one of the app's drafts and writes its attachments into dir as "1", "2"….
func readDraft(raw []byte, dir string) (fetchedDraft, error) {
	parsed, err := mail.Parse(bytes.NewReader(raw))
	if err != nil {
		return fetchedDraft{}, newError(CodeProtocol, "draft cannot be parsed")
	}
	draft := fetchedDraft{
		MessageID: "<" + strings.Trim(parsed.MessageID, "<>") + ">",
		From:      draftSender(parsed.From),
		To:        draftAddresses(parsed.To), CC: draftAddresses(parsed.CC), BCC: draftAddresses(parsed.BCC),
		Subject: parsed.Subject, HTML: parsed.HTML, InReplyTo: parsed.InReplyTo,
		References: parsed.References, Attachments: []fetchedDraftAttachment{},
	}
	if draft.References == nil {
		draft.References = []string{}
	}
	if !isAppDraftID(draft.MessageID) {
		return fetchedDraft{}, newError(CodeInvalidArgument, "not one of the app's drafts")
	}
	if header, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(raw))).ReadMIMEHeader(); err == nil {
		encoded := strings.Join(strings.Fields(header.Get(draftRichHeader)), "")
		if decoded, err := base64.StdEncoding.DecodeString(encoded); err == nil && len(decoded) <= maxDraftRichBytes && json.Valid(decoded) {
			draft.Rich = string(decoded)
		}
		draft.Quote = readDraftQuote(header.Get(draftQuoteHeader))
	}
	draft.Important = mail.IsImportant(raw)
	draft.Text = draftText(parsed, draft.Rich)
	if draft.Quote != nil {
		if draft.Quote.At > len(utf16.Encode([]rune(draft.Text))) {
			// Another program has written in the text since: it is no longer known which words are whose.
			draft.Quote = nil
		} else {
			draft.Quote.HTML = mail.DraftQuoteHTML(parsed.HTML)
		}
	}
	headers, err := mail.ListAttachments(bytes.NewReader(raw))
	if err != nil {
		return fetchedDraft{}, newError(CodeProtocol, "draft attachments cannot be read")
	}
	if len(headers) == 0 {
		return draft, nil
	}
	if len(headers) > maxDraftAttachments {
		return fetchedDraft{}, newError(CodeTooLarge, "too many attachments")
	}
	bodies, err := mail.AttachmentBodies(bytes.NewReader(raw))
	if err != nil || len(bodies) != len(headers) {
		return fetchedDraft{}, newError(CodeProtocol, "draft attachments cannot be read")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fetchedDraft{}, newError(CodeInternal, "could not write the attachments")
	}
	for index, header := range headers {
		path := filepath.Join(dir, strconv.Itoa(index+1))
		if err := writeFileAtomically(path, bodies[index]); err != nil {
			return fetchedDraft{}, newError(CodeInternal, "could not write the attachments")
		}
		draft.Attachments = append(draft.Attachments, fetchedDraftAttachment{
			Path: path, Filename: header.Filename, ContentType: header.ContentType, ContentID: header.ContentID,
			SizeBytes: int64(len(bodies[index])),
		})
	}
	return draft, nil
}

// readDraftQuote reads "own at"; nil for anything else.
func readDraftQuote(value string) *draftQuote {
	fields := strings.Fields(value)
	if len(fields) != 2 {
		return nil
	}
	own, err := strconv.Atoi(fields[0])
	at, second := strconv.Atoi(fields[1])
	if err != nil || second != nil || own < 0 || at < own {
		return nil
	}
	return &draftQuote{Own: own, At: at}
}

// draftAddresses writes a list back as the composer shows it: "Name <address>", the name quoted when it would not
// parse bare.
func draftAddresses(list []*stdmail.Address) string {
	parts := make([]string, 0, len(list))
	for _, address := range list {
		if address == nil || address.Address == "" {
			continue
		}
		name := strings.TrimSpace(address.Name)
		switch {
		case name == "":
			parts = append(parts, address.Address)
		case strings.ContainsAny(name, `,;<>"@()[]:\.`):
			parts = append(parts, strconv.Quote(name)+" <"+address.Address+">")
		default:
			parts = append(parts, name+" <"+address.Address+">")
		}
	}
	return strings.Join(parts, ", ")
}

// draftSender is the first From address, bare; empty when the draft has none.
func draftSender(from []*stdmail.Address) string {
	if len(from) == 0 || from[0] == nil {
		return ""
	}
	return from[0].Address
}
