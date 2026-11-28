package http

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"strconv"

	"nexusmail/internal/domain"
	nexusmail "nexusmail/internal/mail"
	"nexusmail/internal/ports"
	"nexusmail/internal/transport/http/static"

	"github.com/gin-gonic/gin"
)

func (s *Server) publicShareHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("X-Robots-Tag", "noindex, nofollow")
		c.Header("Referrer-Policy", "no-referrer")
		c.Header("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'; frame-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		c.Next()
	}
}

func (s *Server) publicShareRateLimit() gin.HandlerFunc {
	return func(c *gin.Context) {
		ip := c.ClientIP()
		if !s.allowAttempt("share:"+ip, 60) {
			fail(c, http.StatusTooManyRequests, "rate_limited", "Rate limit exceeded", nil)
			c.Abort()
			return
		}
		c.Next()
	}
}

func (s *Server) getPublicShare(c *gin.Context) {
	if s.gateway.ShareService == nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	token := c.Param("token")
	share, err := s.gateway.ShareService.GetByToken(c.Request.Context(), token)
	if err != nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	if share.Kind == "temp_message" && share.TempMessageID != nil {
		msg, err := s.gateway.MessageRepo.GetTempMessage(c.Request.Context(), *share.TempMessageID)
		if err != nil {
			fail(c, http.StatusNotFound, "not_found", "share not found", nil)
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"kind":    "temp_message",
			"message": msg,
		})
		return
	}

	if share.Kind == "temp_mailbox" && share.TempMailboxID != nil {
		mb, err := s.gateway.TempService.GetMailbox(c.Request.Context(), *share.TempMailboxID)
		if err != nil {
			fail(c, http.StatusNotFound, "not_found", "share not found", nil)
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"kind":    "temp_mailbox",
			"mailbox": publicMailboxJSON{Address: mb.Address, ExpiresAt: mb.ExpiresAt},
		})
		return
	}

	fail(c, http.StatusNotFound, "not_found", "share not found", nil)
}

// publicMailboxJSON is what an anonymous visitor learns about a shared mailbox: the
// address to send to and when it stops receiving. The row itself went out before,
// and with it the owner's private label — a note written for the owner, often
// naming the service the address was made for — plus its source and extension
// history. expires_at is null for a pinned mailbox, as it is everywhere else.
type publicMailboxJSON struct {
	Address   string `json:"address"`
	ExpiresAt *int64 `json:"expires_at"`
}

// blobPeeker is the blob lookup that does not touch last_accessed_at. GetBlob's
// touch is a write under writeMu, and a public endpoint writes nothing (spec G6.3):
// an anonymous download must not take the lock IMAP ingest runs under.
type blobPeeker interface {
	PeekBlob(context.Context, int64) (domain.BlobObject, error)
}

func (s *Server) publicBlob(ctx context.Context, id int64) (domain.BlobObject, error) {
	if peeker, ok := s.repo.(blobPeeker); ok {
		return peeker.PeekBlob(ctx, id)
	}
	return s.repo.GetBlob(ctx, id)
}

func (s *Server) listPublicShareMessages(c *gin.Context) {
	if s.gateway.ShareService == nil || s.gateway.MessageRepo == nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	token := c.Param("token")
	share, err := s.gateway.ShareService.GetByToken(c.Request.Context(), token)
	if err != nil || share.Kind != "temp_mailbox" || share.TempMailboxID == nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	filter := ports.TempMessageFilter{
		MailboxID: share.TempMailboxID,
		Query:     c.Query("query"),
		Cursor:    c.Query("cursor"),
	}
	page, err := s.gateway.MessageRepo.ListTempMessages(c.Request.Context(), filter)
	if err != nil {
		writeError(c, err)
		return
	}
	for i := range page.Items {
		if page.Items[i].OTPCode == nil || *page.Items[i].OTPCode == "" {
			if code, ok := nexusmail.DetectOTP(page.Items[i].Subject, page.Items[i].BodyText, page.Items[i].BodyHTML); ok {
				page.Items[i].OTPCode = &code
			}
		}
	}

	c.JSON(http.StatusOK, page)
}

func (s *Server) getPublicShareMessage(c *gin.Context) {
	if s.gateway.ShareService == nil || s.gateway.MessageRepo == nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	token := c.Param("token")
	share, err := s.gateway.ShareService.GetByToken(c.Request.Context(), token)
	if err != nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	msgID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	msg, err := s.gateway.MessageRepo.GetTempMessage(c.Request.Context(), msgID)
	if err != nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	// Verify message belongs to the shared entity
	if share.Kind == "temp_message" && (share.TempMessageID == nil || *share.TempMessageID != msg.ID) {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}
	if share.Kind == "temp_mailbox" && (share.TempMailboxID == nil || *share.TempMailboxID != msg.MailboxID) {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}
	if msg.OTPCode == nil || *msg.OTPCode == "" {
		if code, ok := nexusmail.DetectOTP(msg.Subject, msg.BodyText, msg.BodyHTML); ok {
			msg.OTPCode = &code
		}
	}

	c.JSON(http.StatusOK, msg)
}

func (s *Server) downloadPublicShareAttachment(c *gin.Context) {
	if s.gateway.ShareService == nil || s.gateway.MessageRepo == nil || s.blobs == nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	token := c.Param("token")
	share, err := s.gateway.ShareService.GetByToken(c.Request.Context(), token)
	if err != nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	msgID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	index, err := strconv.Atoi(c.Param("index"))
	if err != nil || index < 0 {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	msg, err := s.gateway.MessageRepo.GetTempMessage(c.Request.Context(), msgID)
	if err != nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	// Verify ownership
	if share.Kind == "temp_message" && (share.TempMessageID == nil || *share.TempMessageID != msg.ID) {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}
	if share.Kind == "temp_mailbox" && (share.TempMailboxID == nil || *share.TempMailboxID != msg.MailboxID) {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	blob, err := s.publicBlob(c.Request.Context(), msg.RawBlobID)
	if err != nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	rawCloser, err := s.blobs.Open(c.Request.Context(), blob)
	if err != nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}
	defer rawCloser.Close()

	hdr, data, err := nexusmail.OpenAttachment(rawCloser, index)
	if err != nil {
		fail(c, http.StatusNotFound, "not_found", "share not found", nil)
		return
	}

	c.Header("Content-Type", hdr.ContentType)
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, hdr.Filename))
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "no-store")

	c.Data(http.StatusOK, hdr.ContentType, data)
}

func (s *Server) servePublicShareSPA(c *gin.Context) {
	root, err := fs.Sub(static.Files, "dist")
	if err == nil {
		index, readErr := fs.ReadFile(root, "index.html")
		if readErr == nil {
			c.Data(http.StatusOK, "text/html; charset=utf-8", index)
			return
		}
	}
	html := `<!DOCTYPE html><html><head><meta charset="utf-8"><title>NexusMail Share</title></head><body><div id="root">Loading share...</div></body></html>`
	c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(html))
}
