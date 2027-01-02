package http

import (
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"nexusmail/internal/domain"
	draftservice "nexusmail/internal/service/draft"

	"github.com/gin-gonic/gin"
)

func (s *Server) listDrafts(c *gin.Context) {
	items, err := s.drafts.List(c.Request.Context(), c.Query("status"))
	if err != nil {
		writeError(c, err)
		return
	}
	if only := tokenAccounts(c); only != nil {
		items = slices.DeleteFunc(items, func(item domain.Draft) bool { return !slices.Contains(only, item.AccountID) })
	}
	c.JSON(200, gin.H{"items": items})
}
func (s *Server) getDraft(c *gin.Context) {
	id, ok := idParam(c, "id")
	if !ok {
		return
	}
	draft, attachments, err := s.drafts.Get(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(200, gin.H{"draft": draft, "attachments": attachments})
}
func (s *Server) createDraft(c *gin.Context) {
	var input draftservice.Input
	if err := c.ShouldBindJSON(&input); err != nil {
		fail(c, 400, "invalid_request", err.Error(), nil)
		return
	}
	if only := tokenAccounts(c); only != nil && !s.draftIsWithin(c, input, only) {
		return
	}
	draft, err := s.drafts.Create(c.Request.Context(), input)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(201, draft)
}

// draftIsWithin checks a new draft of a token that is for some accounts only: it goes out from one of them, and answers mail
// of one of them. It answers the request itself when not.
func (s *Server) draftIsWithin(c *gin.Context, input draftservice.Input, accounts []int64) bool {
	within := slices.Contains(accounts, input.AccountID)
	if within && input.SourceMessageID != nil {
		source, _, err := s.messages.Get(c.Request.Context(), *input.SourceMessageID)
		if err = missingIsFine(err); err != nil {
			writeError(c, err)
			return false
		}
		within = slices.Contains(accounts, source.AccountID)
	}
	if !within {
		fail(c, http.StatusNotFound, "not_found", "not found", nil)
	}
	return within
}

func (s *Server) updateDraft(c *gin.Context) {
	id, ok := idParam(c, "id")
	if !ok {
		return
	}
	revision, err := strconv.ParseInt(strings.Trim(c.GetHeader("If-Match"), `"`), 10, 64)
	if err != nil {
		fail(c, 428, "revision_required", "If-Match revision is required", nil)
		return
	}
	var input draftservice.Input
	if err := c.ShouldBindJSON(&input); err != nil {
		fail(c, 400, "invalid_request", err.Error(), nil)
		return
	}
	draft, err := s.drafts.Update(c.Request.Context(), id, revision, input)
	if err != nil {
		writeError(c, err)
		return
	}
	c.Header("ETag", fmt.Sprintf(`"%d"`, draft.Revision))
	c.JSON(200, draft)
}
func (s *Server) deleteDraft(c *gin.Context) {
	id, ok := idParam(c, "id")
	if !ok {
		return
	}
	if err := s.drafts.Delete(c.Request.Context(), id); err != nil {
		writeError(c, err)
		return
	}
	c.Status(204)
}

func (s *Server) addDraftAttachment(c *gin.Context) {
	id, ok := idParam(c, "id")
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, keepReading(c.Writer, c.Request.Body), s.cfg.MaxOutboundBytes)
	file, err := c.FormFile("file")
	if err != nil {
		fail(c, 400, "invalid_attachment", err.Error(), nil)
		return
	}
	// The draft is resolved before the bytes are stored. Put writes a durable blob,
	// and CachedBlobs only offers durability='cache' to the evictor, so a POST for a
	// draft that does not exist used to leave up to MaxOutboundBytes on disk that
	// nothing can ever reclaim once AddDraftAttachment hit the foreign key. Going
	// through s.drafts also gives this route the same 404/409 as the rest of them.
	draft, _, err := s.drafts.Get(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}
	if err := draftservice.Editable(draft); err != nil {
		// Refused before the bytes are stored, for the same reason as a missing
		// draft; AddDraftAttachment checks again under the write lock.
		writeError(c, err)
		return
	}
	opened, err := file.Open()
	if err != nil {
		writeError(c, err)
		return
	}
	defer opened.Close()
	blob, err := s.blobs.Put(c.Request.Context(), opened, "durable")
	if err != nil {
		writeError(c, err)
		return
	}
	contentType := file.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	attachment := domain.DraftAttachment{DraftID: id, BlobID: blob.ID, Filename: filepath.Base(file.Filename), ContentType: contentType, SizeBytes: blob.SizeBytes, CreatedAt: time.Now().UnixMilli()}
	if err := s.repo.AddDraftAttachment(c.Request.Context(), &attachment); err != nil {
		writeError(c, err)
		return
	}
	s.drafts.AttachmentsChanged(id)
	c.JSON(201, attachment)
}

// uploadStallWindow is how long an attachment upload may go without a byte
// arriving. The server's ReadTimeout bounds a whole request, which is right for
// every JSON body and wrong here: up to MaxOutboundBytes over a slow uplink takes
// minutes, and the upload was cut off mid-body and answered 400. Bounding silence
// instead lets a slow upload finish and still fails a stalled one.
const uploadStallWindow = 30 * time.Second

// keepReading pushes the connection's read and write deadlines forward each time
// the body delivers data. The write deadline moves too because net/http arms it
// when the request starts, so a long upload would otherwise lose its response.
// A writer that cannot move them (a test recorder) leaves the server's timeouts
// in charge, which is the behaviour without this.
func keepReading(writer http.ResponseWriter, body io.ReadCloser) io.ReadCloser {
	return &progressBody{ReadCloser: body, controller: http.NewResponseController(writer)}
}

type progressBody struct {
	io.ReadCloser
	controller *http.ResponseController
}

func (b *progressBody) Read(payload []byte) (int, error) {
	deadline := time.Now().Add(uploadStallWindow)
	_ = b.controller.SetReadDeadline(deadline)
	_ = b.controller.SetWriteDeadline(deadline.Add(uploadStallWindow))
	return b.ReadCloser.Read(payload)
}

func (s *Server) deleteDraftAttachment(c *gin.Context) {
	draftID, ok := idParam(c, "id")
	if !ok {
		return
	}
	attachmentID, ok := idParam(c, "attachment_id")
	if !ok {
		return
	}
	if err := s.repo.DeleteDraftAttachment(c.Request.Context(), draftID, attachmentID); err != nil {
		writeError(c, err)
		return
	}
	s.drafts.AttachmentsChanged(draftID)
	c.Status(204)
}
func (s *Server) sendDraft(c *gin.Context) {
	id, ok := idParam(c, "id")
	if !ok {
		return
	}
	// Optional, so a caller that has just written the draft need not say; one that shows it to somebody first does.
	var revision int64
	if header := strings.Trim(c.GetHeader("If-Match"), `"`); header != "" {
		var err error
		if revision, err = strconv.ParseInt(header, 10, 64); err != nil || revision < 1 {
			fail(c, 400, "invalid_request", "If-Match must be a revision", nil)
			return
		}
	}
	if err := s.sender.Queue(c.Request.Context(), id, revision); err != nil {
		writeError(c, err)
		return
	}
	c.JSON(202, gin.H{"id": id, "status": "queued"})
}
