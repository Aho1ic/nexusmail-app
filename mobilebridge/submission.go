package mobilebridge

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	stdmail "net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"nexusmail/internal/mail"
	"nexusmail/internal/mailcore/smtpclient"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

const (
	maxSubmissionRecipients  = 100
	maxSubmissionTextBytes   = 8 << 20
	maxSubmissionJSONBytes   = maxSubmissionTextBytes*6 + (128 << 10)
	maxSubmissionHeaderBytes = 16 << 10
	submissionTimeout        = 5 * time.Minute
	// Attachments travel as file paths, not bytes. 18 MiB of raw files grows to
	// about 24.6 MiB once base64-encoded, inside the 25 MB that Gmail and most
	// providers accept per message.
	maxSubmissionAttachments     = 20
	maxSubmissionAttachmentBytes = 18 << 20
)

type outgoingSubmission struct {
	MessageID string `json:"messageId"`
	// FromName is the account's display name; empty sends the bare address.
	FromName string `json:"fromName,omitempty"`
	// FromAddress is the account's address when the SMTP login is something else (a login name without the
	// domain); empty uses the login, which for every preset is the address.
	FromAddress string `json:"fromAddress,omitempty"`
	// EnvelopeFrom is the SMTP MAIL FROM when it differs from the From header: the mailbox's own address while the
	// From line is one of its aliases, since providers such as 163 refuse a MAIL FROM other than the login and
	// bounces belong to the same mailbox anyway. Empty uses the From address, as before.
	EnvelopeFrom string `json:"envelopeFrom,omitempty"`
	To           string `json:"to"`
	CC           string `json:"cc"`
	BCC          string `json:"bcc"`
	Subject      string `json:"subject"`
	Text         string `json:"text"`
	// HTML is the formatted rendition of Text; empty sends plain text only.
	HTML       string   `json:"html,omitempty"`
	InReplyTo  string   `json:"inReplyTo"`
	References []string `json:"references"`
	// Attachments are files the app wrote into its own container; Submit reads
	// them once while composing and never writes or deletes them.
	Attachments []outgoingAttachment `json:"attachments,omitempty"`
	// CalendarReply is the app's answer to a meeting invitation, an iCalendar object with METHOD:REPLY, sent beside
	// the text as text/calendar (iMIP). Empty for every other message.
	CalendarReply string `json:"calendarReply,omitempty"`
	// Receipt makes the message a read receipt (RFC 8098), with Text as its words. It takes no HTML, files, calendar,
	// In-Reply-To or References of its own.
	Receipt *outgoingReceipt `json:"receipt,omitempty"`
	// ReplyTo is the address answers go to when it is not the sender's; empty for the usual case.
	ReplyTo string `json:"replyTo,omitempty"`
	// Important marks the message as one that should not wait.
	Important bool `json:"important,omitempty"`

	// sentAt dates a copy that is composed after the message went (FileSent); zero is now.
	sentAt time.Time
}

type outgoingReceipt struct {
	// FinalRecipient is the person's address the message was sent to.
	FinalRecipient string `json:"finalRecipient"`
	// OriginalMessageID is the Message-ID of the message that was read, angle brackets included, or empty.
	OriginalMessageID string `json:"originalMessageId"`
}

type outgoingAttachment struct {
	Path        string `json:"path"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	// ContentID is set only for an image the HTML shows inline through "cid:".
	ContentID string `json:"contentId,omitempty"`
}

type submissionResult struct {
	Outcome           string `json:"outcome"`
	MessageID         string `json:"messageId"`
	SentArchiveFailed bool   `json:"sentArchiveFailed"`
	Stage             string `json:"stage"`
	// SMTPCode is the SMTP reply code; for the gmail-api stages it is the HTTP status.
	SMTPCode int `json:"smtpCode"`
	// Recipient is the place, from 1, of the recipient the server refused, counted over to, cc and bcc in that order.
	Recipient int `json:"recipient,omitempty"`
	// Via is "gmail-api" when the message went, or was tried, through the Gmail API instead of SMTP.
	Via string `json:"via"`
	// Filing is how the person's own copy came to the Sent mailbox, or did not, when that took more than one plain try: the ends of
	// the tries in their order (filingEnd), such as "refused-no,ok". For the diagnostics; nothing a server said is in it.
	Filing string `json:"filing,omitempty"`
}

// Submit performs one SMTP submission and, when required, appends the exact
// accepted MIME document to a Sent mailbox returned by IMAP LIST, with one header
// of its own in front: Bcc, which names whom nobody but the sender may know of.
// Credentials remain separate from JSON and are retained only for the duration of
// this call.
//
// With gmailAPIFallback, a Gmail account signed in with Google whose SMTP
// connection never opened (stage connect: no SMTP command reached the server)
// sends the same message through the Gmail API over HTTPS instead, which also
// files it in Sent. No other SMTP failure falls back.
//
// Only invalid arguments return an error. Once network work begins the JSON
// verdict is authoritative, including cancellation: discarding an "unknown" or
// "sent" result would let the caller accidentally send the message twice.
func Submit(smtpConfig *ConnectConfig, smtpSecret string, imapConfig *ConnectConfig, imapSecret string, serverSavesSent bool, gmailAPIFallback bool, messageJSON string, handle *CancelHandle) (string, error) {
	if err := validateSubmissionConfig(smtpConfig, smtpSecret); err != nil {
		return "", err
	}
	var keep func(context.Context, string, []byte) (string, string)
	if !serverSavesSent {
		if err := validateSubmissionConfig(imapConfig, imapSecret); err != nil {
			return "", err
		}
		// Validate both trust anchors before crossing SMTP's commit point.
		if _, err := submissionRoots(imapConfig.RootCAPEM); err != nil {
			return "", err
		}
		keep = func(ctx context.Context, messageID string, mime []byte) (string, string) {
			filing, filed := appendSubmissionSent(ctx, *imapConfig, imapSecret, messageID, mime)
			if !filed {
				return "sent-archive", filing
			}
			return "", filing
		}
	}
	return submit(smtpConfig, smtpSecret, messageJSON, "", gmailAPIFallback, keep, handle)
}

// SubmitSavingCopy sends as Submit does, for a mailbox whose server keeps no Sent mailbox (one read over POP3): in
// place of an IMAP APPEND, the document Submit would append is written to copyPath (mode 0600), for the device's own
// Sent folder. bccSelf, when not empty, is one more envelope recipient that no header names: the account's own
// address, so that its other devices receive the message too. A copy that could not be written reports
// sentArchiveFailed with the stage "sent-copy"; the message itself was sent.
func SubmitSavingCopy(smtpConfig *ConnectConfig, smtpSecret string, messageJSON string, bccSelf string, copyPath string, handle *CancelHandle) (string, error) {
	if err := validateSubmissionConfig(smtpConfig, smtpSecret); err != nil {
		return "", err
	}
	if copyPath == "" || !filepath.IsAbs(copyPath) {
		return "", newError(CodeInvalidArgument, "copy path must be absolute")
	}
	if bccSelf != "" {
		address, err := stdmail.ParseAddress(bccSelf)
		if err != nil || !strings.Contains(address.Address, "@") || len(address.Address) > 254 {
			return "", newError(CodeInvalidArgument, "invalid own address")
		}
		bccSelf = address.Address
	}
	keep := func(_ context.Context, _ string, mime []byte) (string, string) {
		if writePrivateFile(copyPath, mime) != nil {
			return "sent-copy", ""
		}
		return "", ""
	}
	return submit(smtpConfig, smtpSecret, messageJSON, bccSelf, false, keep, handle)
}

// submit composes and sends one message. extraRecipient is added to the envelope (once) and to no header; keep, when
// set, files the person's own copy (the accepted document with its Bcc header) and names the stage that failed, or "".
// gmailAPIFallback is as Submit says.
func submit(smtpConfig *ConnectConfig, smtpSecret string, messageJSON string, extraRecipient string, gmailAPIFallback bool, keep func(context.Context, string, []byte) (string, string), handle *CancelHandle) (string, error) {
	message, err := decodeSubmission(messageJSON)
	if err != nil {
		return "", err
	}
	sender := smtpConfig.Username
	if message.FromAddress != "" {
		sender = message.FromAddress
	}
	mime, from, recipients, err := composeSubmission(sender, message, false)
	if err != nil {
		return "", err
	}
	if extraRecipient != "" && !slices.ContainsFunc(recipients, func(r string) bool { return strings.EqualFold(r, extraRecipient) }) {
		recipients = append(recipients, extraRecipient)
	}
	roots, err := submissionRoots(smtpConfig.RootCAPEM)
	if err != nil {
		return "", err
	}
	base := context.Background()
	if handle != nil {
		base = handle.ctx
	}
	ctx, cancel := context.WithTimeout(base, submissionTimeout)
	defer cancel()
	result := submissionResult{Outcome: "sent", MessageID: message.MessageID}
	var options []smtpclient.Option
	if mailProxied() || preferIPv4.Load() || currentRelayRoute() != nil {
		// Through the app's mail proxy (SetMailProxy), IPv4 first once an IPv6 path stalled for IMAP (directDial), or through
		// the person's Mac where the phone's own path does not reach the server (SetMailRelayRoute), as mail comes in;
		// otherwise the library dials directly, as before.
		options = append(options, smtpclient.WithDialContext(func(ctx context.Context, _, address string) (net.Conn, error) {
			return mailDial(ctx, address, 0)
		}))
	}
	client := smtpclient.NewWithRoots(30*time.Second, roots, options...)
	submission := submissionClientConfig(smtpConfig)
	// The Gmail API goes over HTTPS, which hardly any network blocks, and files the message in Sent itself.
	submission.OnePort = gmailFallbackAllowed(gmailAPIFallback, smtpConfig)
	err = client.Send(ctx, submission, submissionCredential(smtpConfig, smtpSecret), from, recipients, int64(len(mime)), bytes.NewReader(mime))
	var delivery *smtpclient.DeliveryError
	if err != nil && errors.As(err, &delivery) && delivery.Stage == "connect" && delivery.Code == 0 &&
		gmailFallbackAllowed(gmailAPIFallback, smtpConfig) && ctx.Err() == nil {
		// Nothing reached the SMTP server, so this cannot send the message twice. Gmail files it in Sent itself.
		result = sendViaGmailAPI(ctx, smtpSecret, mail.WithBcc(mime, blindCopies(message)))
		result.MessageID = message.MessageID
	} else if err != nil {
		result.Outcome = "retryable"
		if delivery != nil {
			result.Stage, result.SMTPCode, result.Recipient = delivery.Stage, delivery.Code, delivery.Recipient
			switch {
			case delivery.Unknown:
				result.Outcome = "unknown"
			case !delivery.Temporary:
				result.Outcome = "permanent"
			}
		}
	} else if keep != nil {
		stage, filing := keep(ctx, message.MessageID, mail.WithBcc(mime, blindCopies(message)))
		result.Filing = filing
		if stage != "" {
			result.SentArchiveFailed = true
			result.Stage = stage
		}
	}
	encoded, _ := json.Marshal(result)
	return string(encoded), nil
}

func decodeSubmission(messageJSON string) (message outgoingSubmission, err error) {
	if len(messageJSON) > maxSubmissionJSONBytes {
		return message, newError(CodeTooLarge, "message is too large")
	}
	decoder := json.NewDecoder(strings.NewReader(messageJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&message); err != nil {
		return message, newError(CodeInvalidArgument, "invalid outgoing message")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return message, newError(CodeInvalidArgument, "invalid outgoing message")
	}
	return message, nil
}

// FileSent files the person's own copy of a message that Submit sent and could not file, unless the Sent mailbox has it: the same
// message, dated when it was sent. It sends nothing. The answer is JSON: whether the copy is there now, and the ends of the tries as in
// Submit's filing. Only invalid arguments, such as an attached file that is gone, return an error.
func FileSent(imapConfig *ConnectConfig, imapSecret string, messageJSON string, sentAtMs int64, handle *CancelHandle) (string, error) {
	if err := validateSubmissionConfig(imapConfig, imapSecret); err != nil {
		return "", err
	}
	if _, err := submissionRoots(imapConfig.RootCAPEM); err != nil {
		return "", err
	}
	message, err := decodeSubmission(messageJSON)
	if err != nil {
		return "", err
	}
	if sentAtMs <= 0 {
		return "", newError(CodeInvalidArgument, "invalid time")
	}
	message.sentAt = time.UnixMilli(sentAtMs)
	sender := imapConfig.Username
	if message.FromAddress != "" {
		sender = message.FromAddress
	}
	mime, _, _, err := composeSubmission(sender, message, false)
	if err != nil {
		return "", err
	}
	base := context.Background()
	if handle != nil {
		base = handle.ctx
	}
	filing, filed := appendSubmissionSent(base, *imapConfig, imapSecret, message.MessageID, mail.WithBcc(mime, blindCopies(message)))
	encoded, _ := json.Marshal(struct {
		Filed  bool   `json:"filed"`
		Filing string `json:"filing"`
	}{filed, filing})
	return string(encoded), nil
}

// blindCopies are the Bcc addresses of a message that composeSubmission took: the document leaves them out, because SMTP
// carries them only in the envelope.
func blindCopies(message outgoingSubmission) []stdmail.Address {
	addresses, err := stdmail.ParseAddressList(message.BCC)
	if err != nil {
		return nil // there are none
	}
	result := make([]stdmail.Address, 0, len(addresses))
	for _, address := range addresses {
		result = append(result, *address)
	}
	return result
}

// writePrivateFile writes data to path whole or not at all, readable by this user only.
func writePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer os.Remove(temp) // a no-op once renamed
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

func submissionClientConfig(config *ConnectConfig) smtpclient.Config {
	return smtpclient.Config{
		Host: config.Host, Port: config.Port, TLSMode: config.TLSMode, Username: config.Username,
		AuthType: config.AuthType, XOAUTH2TwoStep: config.TwoStepXOAUTH2,
	}
}

// submissionCredential carries the secret as an access token for an OAuth account and as a password otherwise.
func submissionCredential(config *ConnectConfig, secret string) smtpclient.Credential {
	if config.usesOAuth() {
		return smtpclient.Credential{AccessToken: secret}
	}
	return smtpclient.Credential{Password: secret}
}

func validateSubmissionConfig(config *ConnectConfig, secret string) error {
	if config == nil || config.Host == "" || len(config.Host) > 253 || strings.ContainsAny(config.Host, "\r\n\x00 /\\") ||
		config.Port <= 0 || config.Port > 65535 || config.Username == "" || len(config.Username) > 1024 ||
		strings.ContainsAny(config.Username, "\r\n\x00") || secret == "" || len(secret) > 65536 || len(config.RootCAPEM) > 1<<20 ||
		(config.TLSMode != "implicit" && config.TLSMode != "starttls") || !validAuthType(config.AuthType) {
		return newError(CodeInvalidArgument, "invalid submission account configuration")
	}
	return nil
}

func submissionRoots(pem string) (*x509.CertPool, error) {
	if pem == "" {
		return nil, nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	return appendRootCA(pool, pem)
}

func composeSubmission(sender string, input outgoingSubmission, writeBCC bool) ([]byte, string, []string, error) {
	bad := func() ([]byte, string, []string, error) {
		return nil, "", nil, newError(CodeInvalidArgument, "invalid outgoing message")
	}
	if len(input.Text) > maxSubmissionTextBytes || len(input.HTML) > maxSubmissionTextBytes || len(input.Subject) > 4096 || len(input.References) > 100 || !validSubmissionMessageID(input.MessageID) {
		return bad()
	}
	contentIDs := map[string]bool{}
	for _, attachment := range input.Attachments {
		if attachment.ContentID == "" {
			continue
		}
		mediaType, _, err := mime.ParseMediaType(attachment.ContentType)
		if input.HTML == "" || err != nil || !strings.HasPrefix(mediaType, "image/") ||
			!validContentID(attachment.ContentID) || contentIDs[attachment.ContentID] {
			return bad()
		}
		contentIDs[attachment.ContentID] = true
	}
	for _, header := range []string{sender, input.EnvelopeFrom, input.To, input.CC, input.BCC, input.Subject, input.InReplyTo} {
		if len(header) > maxSubmissionHeaderBytes || strings.ContainsFunc(header, unicode.IsControl) {
			return bad()
		}
	}
	if input.InReplyTo != "" && !validSubmissionMessageID(input.InReplyTo) {
		return bad()
	}
	if input.CalendarReply != "" && !validCalendarReply(input.CalendarReply) {
		return bad()
	}
	for _, id := range input.References {
		if !validSubmissionMessageID(id) {
			return bad()
		}
	}
	var receipt *mail.OutgoingReceipt
	if input.Receipt != nil {
		if !validReceipt(input) {
			return bad()
		}
		receipt = &mail.OutgoingReceipt{FinalRecipient: input.Receipt.FinalRecipient, OriginalMessageID: input.Receipt.OriginalMessageID}
	}
	from, err := stdmail.ParseAddress(sender)
	if err != nil || !strings.Contains(from.Address, "@") || len(from.Address) > 254 {
		return bad()
	}
	if input.FromName != "" {
		if len(input.FromName) > 256 || !utf8.ValidString(input.FromName) || strings.ContainsFunc(input.FromName, unicode.IsControl) {
			return bad()
		}
		// mail.Address.String quotes or RFC 2047-encodes the name, so it cannot add a second address.
		from.Name = input.FromName
	}
	replyTo, err := replyToAddress(input.ReplyTo)
	if err != nil {
		return bad()
	}
	parsed := make([][]stdmail.Address, 3)
	var recipients []string
	for i, header := range []string{input.To, input.CC, input.BCC} {
		if strings.TrimSpace(header) == "" {
			continue
		}
		addresses, err := stdmail.ParseAddressList(header)
		if err != nil {
			return bad()
		}
		for _, address := range addresses {
			if !strings.Contains(address.Address, "@") || len(address.Address) > 254 {
				return bad()
			}
			parsed[i] = append(parsed[i], *address)
			recipients = append(recipients, address.Address)
		}
		if len(recipients) > maxSubmissionRecipients {
			return bad()
		}
	}
	if len(recipients) == 0 {
		return bad()
	}
	attachments, closeAttachments, err := openSubmissionAttachments(input.Attachments, maxSubmissionAttachments, maxSubmissionAttachmentBytes)
	if err != nil {
		return nil, "", nil, err
	}
	defer closeAttachments()
	mime, err := mail.Compose(mail.Outgoing{
		MessageID: input.MessageID, Date: input.sentAt, From: *from, To: parsed[0], CC: parsed[1], BCC: parsed[2],
		Subject: input.Subject, BodyText: input.Text, BodyHTML: input.HTML, InReplyTo: input.InReplyTo, References: input.References,
		Attachments: attachments, WriteBCC: writeBCC, CalendarReply: input.CalendarReply, Receipt: receipt,
		ReplyTo: replyTo, Important: input.Important,
	})
	if err != nil {
		return bad()
	}
	// SMTP's dot writer terminates the final line with CRLF. Make that part of
	// the canonical document so the IMAP copy contains exactly the same bytes.
	if !bytes.HasSuffix(mime, []byte("\r\n")) {
		mime = append(mime, '\r', '\n')
	}
	envelope := from.Address
	if input.EnvelopeFrom != "" {
		parsedEnvelope, err := stdmail.ParseAddress(input.EnvelopeFrom)
		if err != nil || parsedEnvelope.Name != "" || !strings.Contains(parsedEnvelope.Address, "@") || len(parsedEnvelope.Address) > 254 {
			return bad()
		}
		envelope = parsedEnvelope.Address
	}
	return mime, envelope, recipients, nil
}

// replyToAddress is the one address answers are to go to, without a name; nil when none is asked for.
func replyToAddress(value string) (*stdmail.Address, error) {
	if value == "" {
		return nil, nil
	}
	if strings.ContainsFunc(value, unicode.IsControl) {
		return nil, errors.New("invalid address")
	}
	address, err := stdmail.ParseAddress(value)
	if err != nil {
		return nil, err
	}
	if address.Name != "" || !strings.Contains(address.Address, "@") || len(address.Address) > 254 {
		return nil, errors.New("invalid address")
	}
	return address, nil
}

// openSubmissionAttachments checks every attachment before any is read: each
// path is a clean absolute path to a regular file, names carry no control
// characters, and the files together stay within maxBytes.
// A file that changed size between the check and the read is rejected rather
// than sent truncated or enlarged.
func openSubmissionAttachments(input []outgoingAttachment, maxCount int, maxBytes int64) ([]mail.OutgoingAttachment, func(), error) {
	bad := func(reason string) ([]mail.OutgoingAttachment, func(), error) {
		return nil, func() {}, newError(CodeInvalidArgument, reason)
	}
	if len(input) > maxCount {
		return bad("too many attachments")
	}
	var total int64
	files := make([]*os.File, 0, len(input))
	closeAll := func() {
		for _, file := range files {
			_ = file.Close()
		}
	}
	result := make([]mail.OutgoingAttachment, 0, len(input))
	for _, item := range input {
		if item.Path == "" || !filepath.IsAbs(item.Path) || filepath.Clean(item.Path) != item.Path ||
			item.Filename == "" || len(item.Filename) > 255 || strings.ContainsFunc(item.Filename, unicode.IsControl) {
			closeAll()
			return bad("invalid attachment")
		}
		contentType := "application/octet-stream"
		if mediaType, _, err := mime.ParseMediaType(item.ContentType); err == nil && strings.Count(mediaType, "/") == 1 {
			contentType = mediaType
		}
		file, err := os.Open(item.Path)
		if err != nil {
			closeAll()
			return bad("attachment file is unavailable")
		}
		files = append(files, file)
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			closeAll()
			return bad("attachment is not a regular file")
		}
		total += info.Size()
		if total > maxBytes {
			closeAll()
			return nil, func() {}, newError(CodeTooLarge, "attachments are too large")
		}
		result = append(result, mail.OutgoingAttachment{
			Filename: item.Filename, ContentType: contentType, ContentID: item.ContentID,
			Data: &exactReader{reader: file, remaining: info.Size()},
		})
	}
	return result, closeAll, nil
}

// exactReader yields exactly the size the file had when it was checked, and
// fails if the file has since shrunk or grown.
type exactReader struct {
	reader    io.Reader
	remaining int64
}

func (r *exactReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		var probe [1]byte
		if n, _ := r.reader.Read(probe[:]); n > 0 {
			return 0, errors.New("attachment changed while sending")
		}
		return 0, io.EOF
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.reader.Read(p)
	r.remaining -= int64(n)
	if err == io.EOF && r.remaining > 0 {
		return n, errors.New("attachment changed while sending")
	}
	if err == io.EOF {
		err = nil
	}
	return n, err
}

// validContentID admits the "local@domain" ids the app generates, without the
// angle brackets the header adds; nothing in it can end or split a header.
func validContentID(id string) bool {
	if len(id) > 128 || strings.Count(id, "@") != 1 || strings.HasPrefix(id, "@") || strings.HasSuffix(id, "@") {
		return false
	}
	return !strings.ContainsFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_' || r == '@')
	})
}

func validSubmissionMessageID(id string) bool {
	if len(id) < 5 || len(id) > 254 || id[0] != '<' || id[len(id)-1] != '>' {
		return false
	}
	inner := id[1 : len(id)-1]
	return strings.Count(inner, "@") == 1 && !strings.HasPrefix(inner, "@") && !strings.HasSuffix(inner, "@") &&
		!strings.ContainsFunc(inner, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || r == '<' || r == '>' })
}

// validReceipt accepts a receipt that is one and nothing besides, in plain ASCII, which its machine half has to be.
func validReceipt(input outgoingSubmission) bool {
	receipt := *input.Receipt
	address, err := stdmail.ParseAddress(receipt.FinalRecipient)
	return err == nil && address.Name == "" && address.Address == receipt.FinalRecipient && len(receipt.FinalRecipient) <= 254 &&
		isPrintableASCII(receipt.FinalRecipient) && (receipt.OriginalMessageID == "" || validOriginalMessageID(receipt.OriginalMessageID)) &&
		input.HTML == "" && input.InReplyTo == "" && input.CalendarReply == "" && len(input.References) == 0 && len(input.Attachments) == 0
}

// validOriginalMessageID is looser than validSubmissionMessageID, which our own ids pass: this one is somebody else's, and QQ
// writes <id."user@example.cn"@host>. It still cannot end its line, or stand for anything but one id.
func validOriginalMessageID(id string) bool {
	if len(id) < 3 || len(id) > 900 || id[0] != '<' || id[len(id)-1] != '>' {
		return false
	}
	inner := id[1 : len(id)-1]
	return isPrintableASCII(inner) && !strings.ContainsAny(inner, "<>")
}

// isPrintableASCII reports text of visible ASCII characters alone.
func isPrintableASCII(text string) bool {
	return !strings.ContainsFunc(text, func(r rune) bool { return r <= ' ' || r > '~' })
}

// How one try to file the person's own copy ended. Of a refusal the answer's kind and response code are kept, and nothing else.
type filingEnd string

const (
	filingOK      filingEnd = "ok"
	filingThere   filingEnd = "there"   // the server had filed it itself
	filingNoSent  filingEnd = "no-sent" // the account has no Sent mailbox
	filingLogin   filingEnd = "login"   // the login was refused
	filingConnect filingEnd = "connect"
	filingList    filingEnd = "list"
	filingLook    filingEnd = "look" // whether it is there could not be told, and nothing was written
	filingLost    filingEnd = "lost" // the connection went with the copy on its way: it may be there
	filingRefused filingEnd = "refused"
)

const filingTries = 3

// appendSubmissionSent files the person's copy of a message just sent, unless the server did so itself, and reports how: the ends of
// its tries, or "" for one that went as it should. Whether the server files it is a setting of the mailbox ("SMTP 发信后保存到服务器"
// at QQ and NetEase) that the presets can only guess at. One that files its copy a moment later still leaves two.
//
// To look for it the mailbox is opened read-only, and a server may then take nothing into it on that connection. That is what QQ
// seems to do: on 2026-12-30 three copies of three were not filed, a day after the look was added, while drafts, written before any
// mailbox is opened, always were. So a refusal is not the last word: the copy is written again over a connection of its own, on which
// nothing was opened.
func appendSubmissionSent(ctx context.Context, config ConnectConfig, secret string, messageID string, mime []byte) (string, bool) {
	// A bound of its own within the submission's lifetime.
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	config.StallSeconds = 30
	var ends []string
	filed, look := false, true
	for range filingTries {
		end, answer := fileSentCopy(ctx, config, secret, messageID, mime, look)
		ends = append(ends, string(end)+answer)
		again := false
		switch end {
		case filingOK, filingThere:
			filed = true
		case filingConnect, filingList:
			again = true
		case filingLook:
			// Two copies are better than none, and an answer that cannot be read has cost the connection.
			look, again = false, true
		case filingRefused:
			again = look
			look = false
		case filingLost:
			look, again = true, true
		}
		if !again || ctx.Err() != nil {
			break
		}
	}
	if len(ends) == 1 && filed {
		return "", true
	}
	return strings.Join(ends, ","), filed
}

// fileSentCopy is one try, over a connection of its own. With look set it writes only when the message is not there.
func fileSentCopy(ctx context.Context, config ConnectConfig, secret string, messageID string, mime []byte, look bool) (filingEnd, string) {
	client, guard, err := dialIMAP(ctx, config, secret, nil)
	if err != nil {
		if answer := refusalToken(err); answer != "" {
			return filingLogin, answer
		}
		return filingConnect, ""
	}
	defer client.Close()
	guard.watch(ctx)
	defer guard.releaseWatch()
	listed, err := client.List("", "*", listAllOptions(client)).Collect()
	if err != nil {
		return filingList, refusalToken(err)
	}
	destination := roleMailbox(listed, goimap.MailboxAttrSent, "sent")
	if destination == "" {
		return filingNoSent, ""
	}
	if look {
		there, err := holdsMessage(client, destination, messageID)
		if err != nil {
			return filingLook, refusalToken(err)
		}
		if there {
			return filingThere, ""
		}
	}
	command := client.Append(destination, int64(len(mime)), &goimap.AppendOptions{Flags: []goimap.Flag{goimap.FlagSeen}, Time: time.Now()})
	_, writeErr := command.Write(mime)
	closeErr := command.Close()
	// Asked for also when nothing could be written: a server may refuse before it has taken the message, and only the answer says so.
	_, err = command.Wait()
	if answer := refusalToken(err); answer != "" {
		return filingRefused, answer
	}
	if writeErr != nil || closeErr != nil || err != nil {
		return filingLost, ""
	}
	return filingOK, ""
}

// refusalToken is "-no" or "-bad" for a command the server answered with that, with the response code when there is one; "" for
// any other error.
func refusalToken(err error) string {
	var status *goimap.Error
	if !errors.As(err, &status) || status.Type != goimap.StatusResponseTypeNo && status.Type != goimap.StatusResponseTypeBad {
		return ""
	}
	token := "-" + strings.ToLower(string(status.Type))
	code := strings.ToLower(string(status.Code))
	if code != "" && len(code) <= 24 && !strings.ContainsFunc(code, func(r rune) bool { return (r < 'a' || r > 'z') && r != '-' }) {
		token += "-" + code
	}
	return token
}

// newestToLookThrough is how many of a mailbox's newest messages holdsMessage reads when the server's search has not
// found the one it looks for.
const newestToLookThrough = 10

// holdsMessage reports whether a mailbox has a message with exactly this Message-ID among what the server's search names
// and, since some answer header searches poorly, the newest few. It opens the mailbox read-only.
func holdsMessage(client *imapclient.Client, mailbox, messageID string) (bool, error) {
	selected, err := client.Select(mailbox, &goimap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return false, err
	}
	return selectedHolds(client, selected.NumMessages, newestToLookThrough, messageID, &goimap.FetchOptions{
		UID: true, Flags: true, BodySection: []*goimap.FetchItemBodySection{headerSection},
	}, func(*imapclient.FetchMessageBuffer) bool { return true })
}

// selectedHolds is holdsMessage in the selected mailbox of so many messages, for one that is the right one as well. It looks
// through so many of the newest, or through none of them.
func selectedHolds(client *imapclient.Client, messages, newest uint32, messageID string, options *goimap.FetchOptions, right func(*imapclient.FetchMessageBuffer) bool) (bool, error) {
	if messages == 0 {
		return false, nil
	}
	questions := []*goimap.SearchCriteria{{Header: []goimap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: strings.Trim(messageID, "<>")}}}}
	if newest > 0 {
		last := goimap.SeqSet{}
		last.AddRange(max(messages, newest)-newest+1, messages)
		questions = append(questions, &goimap.SearchCriteria{SeqNum: []goimap.SeqSet{last}})
	}
	for _, criteria := range questions {
		found, err := client.UIDSearch(criteria, nil).Wait()
		if isRefusedCommand(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		uids := found.AllUIDs()
		if len(uids) == 0 {
			continue
		}
		slices.Sort(uids)
		uids = uids[max(0, len(uids)-newestToLookThrough):]
		items, err := client.Fetch(goimap.UIDSetNum(uids...), options).Collect()
		if err != nil {
			return false, err
		}
		for _, item := range items {
			if sameMessageID(mail.ParseHeader(item.FindBodySection(headerSection)).MessageID, messageID) && right(item) {
				return true, nil
			}
		}
	}
	return false, nil
}

// maxCalendarReplyBytes bounds a meeting reply, which carries one event and one attendee: a few hundred bytes in
// practice.
const maxCalendarReplyBytes = 64 << 10

// validCalendarReply accepts only what the app writes for a meeting reply: one VCALENDAR with METHOD:REPLY, in UTF-8
// with CRLF line ends and no other control character, so the part cannot carry anything but a calendar reply.
func validCalendarReply(ics string) bool {
	if len(ics) > maxCalendarReplyBytes || !utf8.ValidString(ics) ||
		!strings.HasPrefix(ics, "BEGIN:VCALENDAR\r\n") || !strings.HasSuffix(ics, "\r\nEND:VCALENDAR\r\n") ||
		strings.Count(ics, "BEGIN:VCALENDAR") != 1 || !strings.Contains(ics, "\r\nMETHOD:REPLY\r\n") {
		return false
	}
	for i, r := range ics {
		if r == '\n' && (i == 0 || ics[i-1] != '\r') {
			return false
		}
		if unicode.IsControl(r) && r != '\r' && r != '\n' && r != '\t' {
			return false
		}
	}
	return !strings.Contains(strings.ReplaceAll(ics, "\r\n", ""), "\r")
}
