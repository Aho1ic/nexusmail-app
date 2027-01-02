package gatewayv2

import (
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/domain"
	nexusmail "nexusmail/internal/mail"
	"nexusmail/internal/ports"
	"nexusmail/internal/service/tempmail"
)

// safeAttachmentName reduces a stored filename to something safe to put in a
// Content-Disposition header.
//
// The filename comes from the sender's MIME, so it is attacker-controlled. Anything
// that could break out of the quoted string is dropped, and the path is stripped
// entirely: a browser that honoured "../../etc/passwd" as a download name would write
// outside the download directory, and a client that rendered a path would mislead the
// user about where the file came from.
func safeAttachmentName(name string) string {
	name = strings.TrimSpace(name)
	// Strip any directory component, on both separator conventions, before inspecting
	// the rest: a name is a name, never a path.
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	name = strings.Trim(name, ". ")
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			// Control characters would break the header or the log line.
			continue
		case r == '"' || r == '\\':
			// The quoted-string delimiters.
			continue
		default:
			b.WriteRune(r)
		}
	}
	cleaned := b.String()
	if cleaned == "" {
		return "attachment"
	}
	// Bound the length so one header cannot be unbounded.
	if len(cleaned) > 200 {
		cleaned = cleaned[:200]
	}
	return cleaned
}

// attachmentContentType returns a media type that is safe to echo. A sender-set type
// is used only when it parses and is not something a browser would execute in the
// origin of the API; everything else is served as an opaque download.
func attachmentContentType(declared string) string {
	mediaType, _, err := mime.ParseMediaType(declared)
	if err != nil || mediaType == "" {
		return "application/octet-stream"
	}
	// A text/html attachment opened inline is a stored-XSS vector against the API
	// origin, so anything scriptable is forced to the octet-stream default.
	switch strings.ToLower(mediaType) {
	case "text/html", "application/xhtml+xml", "image/svg+xml", "text/xml", "application/xml":
		return "application/octet-stream"
	}
	return mediaType
}

// extractAttachment pulls the nth attachment body out of the raw MIME. The index is
// the same one the summary listed, and both come from the same parse, so they cannot
// disagree about which part is which.
func extractAttachment(raw io.Reader, index int) ([]byte, error) {
	parts, err := nexusmail.AttachmentBodies(raw)
	if index >= 0 && index < len(parts) {
		// Also when the message could not be read to its end: the summary listed this part all the same.
		return parts[index], nil
	}
	if err != nil {
		return nil, ports.Unavailablef("attachment content is unreadable")
	}
	return nil, ports.NotFoundf("attachment not found")
}

// getAttachment streams one attachment of a message.
//
// The attachment bytes live inside the message's raw MIME blob: the accept path stores
// the whole message and lists the parts, and extracting a single part at download time
// keeps one authoritative copy rather than N copies that could drift. As a result this
// endpoint re-reads the blob per download, which is bounded by the per-message byte
// limit the accept path already enforces.
func (rt *Router) getAttachment(c *gin.Context) {
	principal, ok := principalOf(c)
	if !ok || rt.deps.Tenants == nil {
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "gateway store is not configured")
		return
	}
	if rt.deps.Blobs == nil {
		// A deployment with no blob store cannot serve content at all. Calling Open on the nil
		// interface would panic and be recovered into a 500; reporting the missing dependency as
		// 503 with a reason is both honest and diagnosable.
		fail(c, http.StatusServiceUnavailable, "gateway_not_configured", "the blob store is not configured")
		return
	}
	messageID, ok := pathID(c, "id")
	if !ok {
		return
	}
	message, err := rt.deps.Tenants.GetTenantMessageByID(c.Request.Context(), principal.OwnerID, messageID)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	mailbox, err := rt.deps.Tenants.GetTenantMailbox(c.Request.Context(), principal.OwnerID, message.MailboxID)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	// Downloading an attachment is reading content, so it passes the same decision as
	// the message body — including the official lease. An attachment must not be a way
	// around the read window.
	if denial := rt.readDenial(c, mailbox, serverTimeMs(), true); denial != tempmail.ReadAllowed {
		writeServiceError(c, tempmail.ValidateReadDenial(denial))
		return
	}

	attachments := decodeAttachments(message.AttachmentsJSON)
	index := -1
	if raw := c.Param("attachment_id"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 && parsed < len(attachments) {
			index = parsed
		}
	}
	if index < 0 {
		fail(c, http.StatusNotFound, "resource_not_found", "attachment not found")
		return
	}
	target := attachments[index]

	raw, err := rt.deps.Blobs.Open(c.Request.Context(), domain.BlobObject{ID: message.RawBlobID})
	if err != nil {
		fail(c, http.StatusNotFound, "resource_not_found", "attachment content is not available")
		return
	}
	defer func() { _ = raw.Close() }()
	content, err := extractAttachment(raw, index)
	if err != nil {
		writeServiceError(c, err)
		return
	}
	name := safeAttachmentName(target.Filename)
	c.Header("Content-Type", attachmentContentType(target.ContentType))
	c.Header("Content-Disposition", `attachment; filename="`+name+`"`)
	c.Header("Cache-Control", "private, no-store")
	c.Header("Content-Length", strconv.Itoa(len(content)))
	c.Status(http.StatusOK)
	_, _ = c.Writer.Write(content)
}
