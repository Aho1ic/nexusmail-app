package http

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"nexusmail/internal/domain"
	mailparser "nexusmail/internal/mail"
	"nexusmail/internal/platform/panicinfo"
	"nexusmail/internal/ports"
	messageservice "nexusmail/internal/service/message"

	"github.com/gin-gonic/gin"
)

func (s *Server) listMessages(c *gin.Context) {
	filter := ports.MessageFilter{Folder: c.Query("folder"), Query: strings.TrimSpace(c.Query("query")), Cursor: c.Query("cursor")}
	filter.Limit, _ = strconv.Atoi(c.Query("limit"))
	accountID, ok := optionalInt64(c, "account_id")
	if !ok {
		return
	}
	filter.AccountID = accountID
	mailboxID, ok := optionalInt64(c, "mailbox_id")
	if !ok {
		return
	}
	if filter.MailboxID = mailboxID; mailboxID != nil {
		// Opening a folder asks the supervisor to refresh it now instead of waiting
		// for the next periodic pass. A provider that cannot refresh does not fail
		// the read: the rows already stored are still worth serving.
		_ = s.sync.RequestMailbox(c.Request.Context(), *mailboxID)
	}
	if raw := c.Query("is_read"); raw != "" {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			fail(c, 400, "invalid_filter", "is_read must be true or false", nil)
			return
		}
		filter.IsRead = &value
	}
	if raw := c.Query("is_starred"); raw != "" {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			fail(c, 400, "invalid_filter", "is_starred must be true or false", nil)
			return
		}
		filter.IsStarred = &value
	}
	if raw := c.Query("has_attachments"); raw != "" {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			fail(c, 400, "invalid_filter", "has_attachments must be true or false", nil)
			return
		}
		filter.HasAttachments = &value
	}
	filter.Sender = strings.TrimSpace(c.Query("sender"))
	page, err := s.messages.List(c.Request.Context(), filter)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(200, page)
}

// markMessagesRead marks the current view read. The scope is expressed with the
// same query parameters as the feed so "everything I can see" cannot drift
// between the list and the button acting on it.
func (s *Server) markMessagesRead(c *gin.Context) {
	filter := ports.MessageFilter{Folder: c.Query("folder"), Query: strings.TrimSpace(c.Query("query")), Sender: strings.TrimSpace(c.Query("sender"))}
	accountID, ok := optionalInt64(c, "account_id")
	if !ok {
		return
	}
	mailboxID, ok := optionalInt64(c, "mailbox_id")
	if !ok {
		return
	}
	filter.AccountID, filter.MailboxID = accountID, mailboxID
	if raw := c.Query("is_starred"); raw != "" {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			fail(c, 400, "invalid_filter", "is_starred must be true or false", nil)
			return
		}
		filter.IsStarred = &value
	}
	if raw := c.Query("has_attachments"); raw != "" {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			fail(c, 400, "invalid_filter", "has_attachments must be true or false", nil)
			return
		}
		filter.HasAttachments = &value
	}
	result, err := s.messages.MarkRead(c.Request.Context(), filter)
	if err != nil {
		// A partial success still changed state on the provider and locally, so it
		// is reported as success with a flag rather than thrown away as an error.
		if result.Updated == 0 {
			writeError(c, err)
			return
		}
		c.JSON(200, gin.H{"updated": result.Updated, "capped": result.Capped, "partial": true})
		return
	}
	c.JSON(200, gin.H{"updated": result.Updated, "capped": result.Capped})
}

func (s *Server) getMessage(c *gin.Context) {
	id, ok := idParam(c, "id")
	if !ok {
		return
	}
	message, attachments, err := s.messages.Get(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}
	status := http.StatusOK
	if message.BodyState != "ready" {
		done := make(chan error, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					// gin.Recovery only covers the request goroutine, not this
					// background fetch. A panic in MIME parsing or in the FTS5
					// trigger path here would crash the whole process.
					done <- fmt.Errorf("body fetch panicked: %s", panicinfo.Kind(r))
				}
			}()
			ctx, cancel := context.WithTimeout(s.appCtx, 30*time.Second)
			defer cancel()
			done <- s.sync.FetchBody(ctx, id)
		}()
		select {
		case err := <-done:
			if err == nil {
				message, attachments, _ = s.messages.Get(c.Request.Context(), id)
			} else {
				status = http.StatusAccepted
			}
		case <-time.After(3 * time.Second):
			status = http.StatusAccepted
		case <-c.Request.Context().Done():
			return
		}
	} else if healed, ok := s.healStoredBodyHTML(c.Request.Context(), message); ok {
		message = healed
	}
	body := gin.H{"message": message, "attachments": attachments}
	// The code is derived on read rather than stored: it is cheap to recompute and
	// a column would need a migration the runner cannot apply. Only the detail
	// endpoint pays for it — the feed would run this over a whole page of bodies.
	if code, ok := mailparser.DetectOTP(message.Subject, message.BodyText, message.BodyHTML); ok {
		body["otp_code"] = code
	}
	c.JSON(status, body)
}

// maxHealRawBytes bounds the raw MIME re-read used to heal stored HTML. Gmail's
// 25 MB attachment ceiling after base64 is ~34 MB; 8 MiB covers every newsletter
// body we re-sanitize without letting one huge raw copy pin the request.
const maxHealRawBytes = 8 << 20

// healStoredBodyHTML re-parses the raw MIME when the stored body_html still looks
// like output from the older sanitizer that dropped CSS background-image urls
// instead of deferring them. Craft and similar newsletters ship content art that
// way; without this pass those messages keep permanent grey boxes even after the
// policy fix, because body_state is already "ready" and IMAP will not re-fetch.
func (s *Server) healStoredBodyHTML(ctx context.Context, message domain.Message) (domain.Message, bool) {
	if message.RawBlobID == nil || message.BodyState != "ready" || message.BodyHTML == "" {
		return message, false
	}
	// Fast path: already carrying the deferred CSS marker.
	if strings.Contains(message.BodyHTML, "data-nexusmail-remote-style-bg") {
		return message, false
	}
	blob, err := s.repo.GetBlob(ctx, *message.RawBlobID)
	if err != nil {
		return message, false
	}
	reader, err := s.blobs.Open(ctx, blob)
	if err != nil {
		return message, false
	}
	raw, err := io.ReadAll(io.LimitReader(reader, maxHealRawBytes))
	_ = reader.Close()
	if err != nil || len(raw) == 0 {
		return message, false
	}
	parsed, err := mailparser.Parse(bytes.NewReader(raw))
	if err != nil || parsed.HTML == "" || parsed.HTML == message.BodyHTML {
		return message, false
	}
	// Only persist when the reparse actually recovered deferred CSS backgrounds.
	// An incidental whitespace/tag difference is not worth rewriting history rows.
	if !strings.Contains(parsed.HTML, "data-nexusmail-remote-style-bg") {
		return message, false
	}
	if err := s.repo.UpdateMessageBody(ctx, message.ID, parsed.Text, parsed.HTML, parsed.Snippet, message.RawBlobID); err != nil {
		return message, false
	}
	message.BodyHTML = parsed.HTML
	if parsed.Text != "" {
		message.BodyText = parsed.Text
	}
	if parsed.Snippet != "" {
		message.Snippet = parsed.Snippet
	}
	return message, true
}

// patchMessage applies a flag change or an archive to one message.
//
// The work is deliberately charged to the app context rather than to the
// request's. Marking a message read is the one mutation the browser fires without
// waiting for it: App.tsx flips the row locally and lets the PATCH run in the
// background, so the request is routinely still in flight when the user refreshes,
// navigates, or closes the tab. On the request context that cancellation reached
// SetFlags, the provider STORE was abandoned and the local row was never written —
// the message came back unread on the next feed load, having looked read the whole
// time. The user's intent does not expire because the connection did.
//
// The timeout matches the body fetch in getMessage: long enough for the command
// connection to be handed over under contention, short enough that a hung provider
// cannot pin the write forever.
func (s *Server) patchMessage(c *gin.Context) {
	id, ok := idParam(c, "id")
	if !ok {
		return
	}
	var input struct {
		IsRead    *bool  `json:"is_read"`
		IsStarred *bool  `json:"is_starred"`
		Archive   bool   `json:"archive"`
		Junk      bool   `json:"junk"`
		Trash     bool   `json:"trash"`
		MailboxID *int64 `json:"mailbox_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		fail(c, 400, "invalid_request", err.Error(), nil)
		return
	}
	if viaAPIToken(c) && s.tokenMoveRefused(c, input.Junk, input.Trash, input.MailboxID) {
		return
	}
	ctx, cancel := context.WithTimeout(s.appCtx, 30*time.Second)
	defer cancel()
	message, err := s.messages.Patch(ctx, id, ports.MessagePatch{IsRead: input.IsRead, IsStarred: input.IsStarred},
		messageservice.Relocation{Archive: input.Archive, Junk: input.Junk, Trash: input.Trash, MailboxID: input.MailboxID})
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(200, message)
}

func (s *Server) downloadAttachment(c *gin.Context) {
	messageID, ok := idParam(c, "id")
	if !ok {
		return
	}
	attachmentID, ok := idParam(c, "attachment_id")
	if !ok {
		return
	}
	blob, attachment, err := s.sync.FetchAttachment(c.Request.Context(), messageID, attachmentID)
	if err != nil {
		writeError(c, err)
		return
	}
	reader, err := s.blobs.Open(c.Request.Context(), blob)
	if err != nil {
		writeError(c, err)
		return
	}
	defer reader.Close()
	contentType := attachment.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	c.Header("Content-Type", contentType)
	c.Header("Content-Length", strconv.FormatInt(blob.SizeBytes, 10))
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": downloadFilename(attachment.Filename, attachmentID)}))
	_, _ = io.Copy(c.Writer, reader)
}

// downloadFilename keeps the Content-Disposition name usable when the part had
// none. A MIME part with disposition attachment but no filename or name parameter
// is stored with an empty Filename, and filepath.Base("") is "." by definition, so
// the browser was offered a file literally called "." — which it cannot save under
// any sensible name. The id makes the fallback stable across repeat downloads of
// the same part.
func downloadFilename(raw string, attachmentID int64) string {
	name := filepath.Base(raw)
	if name == "." || name == string(filepath.Separator) || strings.TrimSpace(name) == "" {
		return "attachment-" + strconv.FormatInt(attachmentID, 10)
	}
	return name
}
