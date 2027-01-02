package mobilebridge

import (
	"bytes"
	"encoding/json"
	"io"
	stdmail "net/mail"
	"path/filepath"
	"strings"

	"nexusmail/internal/mail"
)

// The MIME half of an Outlook mailbox read and sent over Microsoft Graph (apple GraphMailSession): Swift makes the
// HTTPS requests, and the documents they carry are read and written here, by the same code an IMAP mailbox uses.

// ParseReaderMIMEJSON is FetchReaderJSON for a message whose bytes came from elsewhere (Graph's
// /messages/{id}/$value): the parsed message, with the check of its DKIM signature begun when it carries a code. The
// UID is uid, which Swift gave the message; the document has none.
func ParseReaderMIMEJSON(raw []byte, uid int64) (string, error) {
	if uid <= 0 || uid > 1<<32-1 {
		return "", newError(CodeInvalidArgument, "invalid message UID")
	}
	if len(raw) == 0 {
		return "", newError(CodeInvalidArgument, "raw message is empty")
	}
	if len(raw) > maxFetchBytes {
		return "", newError(CodeTooLarge, "message exceeds the parse limit")
	}
	encoded, err := parseToJSON(raw)
	if err != nil {
		return "", err
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	parsed.UID = uid
	if parsed.HasOTP {
		// The bytes are the caller's and gone when this returns; the check goes on after that.
		parsed.SignatureCheck = beginSignatureCheck(bytes.Clone(raw))
	}
	spliced, err := json.Marshal(parsed)
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(spliced), nil
}

// SaveAttachmentFromMIME is Session.SaveAttachment for a message whose bytes came from elsewhere: attachment index
// of raw, written to destPath (a clean absolute path), described as SaveAttachment describes it.
func SaveAttachmentFromMIME(raw []byte, index int64, destPath string) (string, error) {
	if len(raw) == 0 || len(raw) > maxFetchBytes {
		return "", newError(CodeInvalidArgument, "invalid message")
	}
	if index < 0 || index > 1<<20 {
		return "", newError(CodeInvalidArgument, "invalid attachment index")
	}
	if destPath == "" || !filepath.IsAbs(destPath) || filepath.Clean(destPath) != destPath {
		return "", newError(CodeInvalidArgument, "destination must be a clean absolute path")
	}
	content, _ := mail.OpenSecured(raw)
	header, data, err := mail.OpenAttachment(bytes.NewReader(content), int(index))
	if err != nil {
		return "", newError(CodeProtocol, "attachment not found")
	}
	if err := writeFileAtomically(destPath, data); err != nil {
		return "", newError(CodeInternal, "could not write the attachment")
	}
	encoded, err := json.Marshal(attachmentInfos([]mail.AttachmentHeader{header})[0])
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(encoded), nil
}

// ComposeGraphMIME is the document Submit would send for messageJSON from sender, for Graph's sendMail instead of
// SMTP: checked the same way, with the Bcc header written, since Graph takes every recipient from the headers (and
// strips Bcc from what it delivers). The bytes go to Swift, which base64-encodes them into the request.
func ComposeGraphMIME(sender string, messageJSON string) ([]byte, error) {
	message, err := decodeGraphMessage(messageJSON)
	if err != nil {
		return nil, err
	}
	if message.FromAddress != "" {
		sender = message.FromAddress
	}
	raw, _, _, err := composeSubmission(sender, message, true)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// graphDraft is a message too large for one sendMail request, as Godwit (backend/graph/large.go) and Outlook send
// one: the document without its attachments becomes a draft, each attachment is added to the draft (in one request,
// or an upload session when large), and the draft is sent.
type graphDraft struct {
	// MIME is the document without its attachments, Bcc written (base64 in JSON).
	MIME []byte `json:"mime"`
	// BCC is set on the draft once more: a draft made from MIME may not keep it.
	BCC         []string               `json:"bcc"`
	Attachments []graphDraftAttachment `json:"attachments"`
}

type graphDraftAttachment struct {
	Path        string `json:"path"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	ContentID   string `json:"contentId,omitempty"`
	Size        int64  `json:"size"`
}

// ComposeGraphDraft is messageJSON from sender as a graphDraft: every check Submit makes, the attachments checked as
// Submit checks them (and listed, not read), the document composed without them.
func ComposeGraphDraft(sender string, messageJSON string) (string, error) {
	message, err := decodeGraphMessage(messageJSON)
	if err != nil {
		return "", err
	}
	if message.FromAddress != "" {
		sender = message.FromAddress
	}
	opened, closeAttachments, err := openSubmissionAttachments(message.Attachments, maxSubmissionAttachments, maxSubmissionAttachmentBytes)
	if err != nil {
		return "", err
	}
	closeAttachments()
	draft := graphDraft{BCC: []string{}, Attachments: make([]graphDraftAttachment, 0, len(opened))}
	for i, attachment := range opened {
		var size int64
		if reader, ok := attachment.Data.(*exactReader); ok {
			size = reader.remaining
		}
		draft.Attachments = append(draft.Attachments, graphDraftAttachment{
			Path: message.Attachments[i].Path, Filename: attachment.Filename, ContentType: attachment.ContentType,
			ContentID: attachment.ContentID, Size: size,
		})
	}
	slim := message
	slim.Attachments = nil
	draft.MIME, _, _, err = composeSubmission(sender, slim, true)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(message.BCC) != "" {
		addresses, err := stdmail.ParseAddressList(message.BCC)
		if err != nil {
			return "", newError(CodeInvalidArgument, "invalid outgoing message")
		}
		for _, address := range addresses {
			draft.BCC = append(draft.BCC, address.Address)
		}
	}
	encoded, err := json.Marshal(draft)
	if err != nil {
		return "", newError(CodeInternal, "could not describe the draft")
	}
	return string(encoded), nil
}

func decodeGraphMessage(messageJSON string) (outgoingSubmission, error) {
	var message outgoingSubmission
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
