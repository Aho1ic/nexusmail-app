package mobilebridge

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"

	stdmail "net/mail"
)

// The app's drafts in an Outlook mailbox read over Microsoft Graph (apple GraphDraftTransport): the same document
// SaveDraft appends over IMAP is created in the Drafts folder through Graph, and read back through ReadGraphDraftJSON,
// so a draft written on one device opens the same on another, whichever way each reaches the mailbox.

// graphMaxDraftBody is Graph's limit on one request's body, which the base64 document must fit.
const graphMaxDraftBody = 4 << 20

// ComposeGraphSavedDraft is the document SaveDraft would append for draftJSON from sender, as a graphDraft: checked the
// same way, Bcc and the formatting record in its headers. When the whole document would not fit one request, it is
// composed without its attachments, which are listed (checked, not read) for Swift to add to the draft one by one.
func ComposeGraphSavedDraft(sender string, draftJSON string) (string, error) {
	if len(draftJSON) > maxSubmissionJSONBytes {
		return "", newError(CodeTooLarge, "draft is too large")
	}
	var message outgoingDraft
	decoder := json.NewDecoder(strings.NewReader(draftJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&message); err != nil || decoder.Decode(new(any)) != io.EOF {
		return "", newError(CodeInvalidArgument, "invalid draft")
	}
	if !isAppDraftID(message.MessageID) {
		return "", newError(CodeInvalidArgument, "invalid draft")
	}
	if message.FromAddress != "" {
		sender = message.FromAddress
	}
	raw, err := composeDraft(sender, message)
	if err != nil {
		return "", err
	}
	draft := graphDraft{MIME: raw, BCC: []string{}, Attachments: []graphDraftAttachment{}}
	if strings.TrimSpace(message.BCC) != "" {
		// As composeDraft keeps them: a list the user has not finished typing is kept as far as it parses.
		if addresses, err := stdmail.ParseAddressList(message.BCC); err == nil {
			for _, address := range addresses {
				if strings.Contains(address.Address, "@") && len(address.Address) <= 254 {
					draft.BCC = append(draft.BCC, address.Address)
				}
			}
		}
	}
	if base64.StdEncoding.EncodedLen(len(raw)) > graphMaxDraftBody && len(message.Attachments) > 0 {
		opened, closeAttachments, err := openSubmissionAttachments(message.Attachments, maxDraftAttachments, maxDraftAttachmentBytes)
		if err != nil {
			return "", err
		}
		closeAttachments()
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
		if draft.MIME, err = composeDraft(sender, slim); err != nil {
			return "", err
		}
	}
	if base64.StdEncoding.EncodedLen(len(draft.MIME)) > graphMaxDraftBody {
		return "", newError(CodeTooLarge, "draft is too large")
	}
	encoded, err := json.Marshal(draft)
	if err != nil {
		return "", newError(CodeInternal, "could not describe the draft")
	}
	return string(encoded), nil
}

// ReadGraphDraftJSON is FetchDraftJSON for a draft whose bytes came from Graph (/messages/{id}/$value): one of the
// app's drafts, its attachments written into attachmentDir (a clean absolute directory), the rest as fetchedDraft.
func ReadGraphDraftJSON(raw []byte, attachmentDir string) (string, error) {
	if len(raw) == 0 {
		return "", newError(CodeInvalidArgument, "raw draft is empty")
	}
	if len(raw) > maxFetchBytes {
		return "", newError(CodeTooLarge, "draft exceeds the parse limit")
	}
	if attachmentDir == "" || !filepath.IsAbs(attachmentDir) || filepath.Clean(attachmentDir) != attachmentDir {
		return "", newError(CodeInvalidArgument, "destination must be a clean absolute path")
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
