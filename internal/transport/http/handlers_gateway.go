package http

import (
	"fmt"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"time"

	"nexusmail/internal/domain"
	nexusmail "nexusmail/internal/mail"
	"nexusmail/internal/ports"
	"nexusmail/internal/service/tempmail"

	"github.com/gin-gonic/gin"
)

func (s *Server) getGatewayConfig(c *gin.Context) {
	inboundConfigured := s.cfg.InboundSecret != ""
	lmtpEnabled := s.cfg.LMTPAddr != ""
	webhookURL := ""
	if s.cfg.PublicURL != "" {
		webhookURL = s.cfg.PublicURL + "/api/v1/inbound/webhook"
	}

	c.JSON(http.StatusOK, gin.H{
		"mx_host":             s.cfg.GatewayMXHost,
		"server_ips":          s.cfg.GatewayServerIPs,
		"inbound_configured":  inboundConfigured,
		"lmtp_enabled":        lmtpEnabled,
		"default_ttl_minutes": int(s.cfg.TempMailDefaultTTL.Minutes()),
		"extend_step_minutes": int(s.cfg.TempMailExtendStep.Minutes()),
		"max_lifetime_hours":  int(s.cfg.TempMailMaxLifetime.Hours()),
		"webhook_url":         webhookURL,
	})
}

func (s *Server) listGatewayMailboxes(c *gin.Context) {
	if s.gateway.TempService == nil {
		c.JSON(http.StatusOK, gin.H{
			"server_time": time.Now().UnixMilli(),
			"items":       []ports.TempMailboxSummary{},
		})
		return
	}

	summaries, err := s.gateway.TempService.ListMailboxes(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	if only := tokenTempMailboxes(c); only != nil {
		summaries = slices.DeleteFunc(summaries, func(item ports.TempMailboxSummary) bool { return !slices.Contains(only, item.Mailbox.ID) })
	}
	if summaries == nil {
		summaries = []ports.TempMailboxSummary{}
	}

	c.JSON(http.StatusOK, gin.H{
		"server_time": time.Now().UnixMilli(),
		"items":       summaries,
	})
}

type createMailboxJSON struct {
	DomainID   *int64 `json:"domain_id"`
	LocalPart  string `json:"local_part"`
	Mode       string `json:"mode"`
	Subdomain  string `json:"subdomain"`
	TTLMinutes *int   `json:"ttl_minutes"`
	Pinned     *bool  `json:"pinned"`
	Label      string `json:"label"`
}

func (s *Server) createGatewayMailbox(c *gin.Context) {
	if s.gateway.TempService == nil {
		writeError(c, ports.Unavailablef("tempmail service unavailable"))
		return
	}

	var req createMailboxJSON
	if err := c.ShouldBindJSON(&req); err != nil && err.Error() != "EOF" {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid request body", nil)
		return
	}

	input := tempmail.CreateMailboxInput{
		DomainID:   req.DomainID,
		LocalPart:  req.LocalPart,
		Mode:       req.Mode,
		Subdomain:  req.Subdomain,
		TTLMinutes: req.TTLMinutes,
		Pinned:     req.Pinned,
		Label:      req.Label,
	}

	mb, err := s.gateway.TempService.CreateMailbox(c.Request.Context(), input)
	if err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusCreated, mb)
}

func (s *Server) getGatewayMailbox(c *gin.Context) {
	if s.gateway.TempService == nil {
		writeError(c, ports.NotFoundf("mailbox_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid mailbox ID", nil)
		return
	}

	mb, err := s.gateway.TempService.GetMailbox(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, mb)
}

type patchMailboxJSON struct {
	Label            *string `json:"label"`
	Pinned           *bool   `json:"pinned"`
	RemainingSeconds *int64  `json:"remaining_seconds"`
}

func (s *Server) patchGatewayMailbox(c *gin.Context) {
	if s.gateway.TempService == nil {
		writeError(c, ports.NotFoundf("mailbox_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid mailbox ID", nil)
		return
	}

	var req patchMailboxJSON
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid patch body", nil)
		return
	}

	input := tempmail.UpdateMailboxInput{
		Label:            req.Label,
		Pinned:           req.Pinned,
		RemainingSeconds: req.RemainingSeconds,
	}

	mb, err := s.gateway.TempService.UpdateMailbox(c.Request.Context(), id, input)
	if err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, mb)
}

func (s *Server) deleteGatewayMailbox(c *gin.Context) {
	if s.gateway.TempService == nil {
		writeError(c, ports.NotFoundf("mailbox_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid mailbox ID", nil)
		return
	}

	if err := s.gateway.TempService.DeleteMailbox(c.Request.Context(), id); err != nil {
		writeError(c, err)
		return
	}

	c.Status(http.StatusNoContent)
}

type extendMailboxJSON struct {
	Minutes *int `json:"minutes"`
}

func (s *Server) extendGatewayMailbox(c *gin.Context) {
	if s.gateway.TempService == nil {
		writeError(c, ports.NotFoundf("mailbox_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid mailbox ID", nil)
		return
	}

	var req extendMailboxJSON
	if err := c.ShouldBindJSON(&req); err != nil && err.Error() != "EOF" {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid request body", nil)
		return
	}

	mb, err := s.gateway.TempService.ExtendMailbox(c.Request.Context(), id, req.Minutes)
	if err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, mb)
}

func (s *Server) listGatewayMessages(c *gin.Context) {
	if s.gateway.MessageRepo == nil {
		c.JSON(http.StatusOK, ports.TempMessagePage{Items: []domain.TempMessage{}})
		return
	}

	filter := ports.TempMessageFilter{
		MailboxIDs: tokenTempMailboxes(c),
		Query:      c.Query("query"),
		Cursor:     c.Query("cursor"),
	}

	if mbIDStr := c.Query("mailbox_id"); mbIDStr != "" {
		if mbID, err := strconv.ParseInt(mbIDStr, 10, 64); err == nil {
			filter.MailboxID = &mbID
		}
	}

	if limitStr := c.Query("limit"); limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil {
			filter.Limit = l
		}
	}

	page, err := s.gateway.MessageRepo.ListTempMessages(c.Request.Context(), filter)
	if err != nil {
		writeError(c, err)
		return
	}
	if page.Items == nil {
		page.Items = []domain.TempMessage{}
	}

	for i := range page.Items {
		prepareTempMessage(&page.Items[i])
	}

	c.JSON(http.StatusOK, page)
}

func (s *Server) getGatewayMessage(c *gin.Context) {
	if s.gateway.MessageRepo == nil {
		writeError(c, ports.NotFoundf("message_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid message ID", nil)
		return
	}

	msg, err := s.gateway.MessageRepo.GetTempMessage(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}

	msg.SignInLink = nexusmail.DetectSignInLink(msg.Subject, msg.BodyText, msg.BodyHTML)
	msg.PasswordLink = nexusmail.DetectPasswordLink(msg.Subject, msg.BodyText, msg.BodyHTML)
	prepareTempMessage(&msg)
	c.JSON(http.StatusOK, msg)
}

// prepareTempMessage makes a stored message ready for a page that shows it: with the code found in it, and without the
// pictures that are only there to be fetched, so that a yes to pictures does not fetch those. Nothing of it is stored.
func prepareTempMessage(msg *domain.TempMessage) {
	if msg.OTPCode == nil || *msg.OTPCode == "" {
		if code, ok := nexusmail.DetectOTP(msg.Subject, msg.BodyText, msg.BodyHTML); ok {
			msg.OTPCode = &code
		}
	}
	msg.BodyHTML = nexusmail.DropTrackers(msg.BodyHTML)
}

type patchMessageJSON struct {
	IsRead *bool `json:"is_read"`
}

func (s *Server) patchGatewayMessage(c *gin.Context) {
	if s.gateway.MessageRepo == nil {
		writeError(c, ports.NotFoundf("message_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid message ID", nil)
		return
	}

	var req patchMessageJSON
	if err := c.ShouldBindJSON(&req); err != nil || req.IsRead == nil {
		fail(c, http.StatusBadRequest, "invalid_input", "Missing is_read field", nil)
		return
	}

	if err := s.gateway.MessageRepo.SetTempMessageRead(c.Request.Context(), id, *req.IsRead); err != nil {
		writeError(c, err)
		return
	}

	msg, err := s.gateway.MessageRepo.GetTempMessage(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, msg)
}

func (s *Server) deleteGatewayMessage(c *gin.Context) {
	if s.gateway.MessageRepo == nil {
		writeError(c, ports.NotFoundf("message_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid message ID", nil)
		return
	}

	if err := s.gateway.MessageRepo.DeleteTempMessage(c.Request.Context(), id); err != nil {
		writeError(c, err)
		return
	}

	c.Status(http.StatusNoContent)
}

func (s *Server) downloadGatewayMessageRaw(c *gin.Context) {
	if s.gateway.MessageRepo == nil || s.blobs == nil {
		writeError(c, ports.NotFoundf("message_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid message ID", nil)
		return
	}

	msg, err := s.gateway.MessageRepo.GetTempMessage(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}

	blob, err := s.repo.GetBlob(c.Request.Context(), msg.RawBlobID)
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

	c.Header("Content-Type", "message/rfc822")
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%d.eml"`, msg.ID))
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "no-store")
	c.DataFromReader(http.StatusOK, blob.SizeBytes, "message/rfc822", reader, nil)
}

func (s *Server) downloadGatewayAttachment(c *gin.Context) {
	if s.gateway.MessageRepo == nil || s.blobs == nil {
		writeError(c, ports.NotFoundf("message_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid message ID", nil)
		return
	}

	index, err := strconv.Atoi(c.Param("index"))
	if err != nil || index < 0 {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid attachment index", nil)
		return
	}

	msg, err := s.gateway.MessageRepo.GetTempMessage(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}

	blob, err := s.repo.GetBlob(c.Request.Context(), msg.RawBlobID)
	if err != nil {
		writeError(c, err)
		return
	}

	rawCloser, err := s.blobs.Open(c.Request.Context(), blob)
	if err != nil {
		writeError(c, err)
		return
	}
	defer rawCloser.Close()

	hdr, data, err := nexusmail.OpenAttachment(rawCloser, index)
	if err != nil {
		writeError(c, err)
		return
	}

	c.Header("Content-Type", hdr.ContentType)
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": hdr.Filename}))
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "no-store")

	c.Data(http.StatusOK, hdr.ContentType, data)
}

// Domain endpoints (stubs / implementations for phase 4)
func (s *Server) listGatewayDomains(c *gin.Context) {
	if s.gateway.DomainRepo == nil {
		c.JSON(http.StatusOK, []domain.TempDomain{})
		return
	}
	domains, err := s.gateway.DomainRepo.ListTempDomains(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	if domains == nil {
		domains = []domain.TempDomain{}
	}
	c.JSON(http.StatusOK, domains)
}

type createDomainJSON struct {
	Domain   string `json:"domain"`
	Ingress  string `json:"ingress"`
	CatchAll bool   `json:"catch_all"`
}

func (s *Server) createGatewayDomain(c *gin.Context) {
	if s.gateway.DomainRepo == nil {
		writeError(c, ports.Unavailablef("domain repo unavailable"))
		return
	}
	var req createDomainJSON
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "Invalid request body", nil)
		return
	}
	dom := domain.TempDomain{
		Domain:   req.Domain,
		Ingress:  req.Ingress,
		CatchAll: req.CatchAll,
	}
	if err := s.gateway.DomainRepo.CreateTempDomain(c.Request.Context(), &dom); err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusCreated, dom)
}

type patchDomainJSON struct {
	Status   *string `json:"status"`
	CatchAll *bool   `json:"catch_all"`
}

func (s *Server) patchGatewayDomain(c *gin.Context) {
	if s.gateway.DomainRepo == nil {
		writeError(c, ports.NotFoundf("domain_not_found"))
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "id must be a positive integer", nil)
		return
	}
	var req patchDomainJSON
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "invalid request body", nil)
		return
	}
	// A user enables or disables a domain; pending and suspended belong to the verifier.
	// Anything else used to reach the table's CHECK constraint and come back as a 500.
	if req.Status != nil && *req.Status != "active" && *req.Status != "disabled" {
		fail(c, http.StatusBadRequest, "invalid_input", "status must be active or disabled", nil)
		return
	}
	if err := s.gateway.DomainRepo.UpdateTempDomainSettings(c.Request.Context(), id, ports.TempDomainPatch{
		Status:   req.Status,
		CatchAll: req.CatchAll,
	}); err != nil {
		writeError(c, err)
		return
	}
	dom, err := s.gateway.DomainRepo.GetTempDomain(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, dom)
}

func (s *Server) deleteGatewayDomain(c *gin.Context) {
	if s.gateway.DomainRepo == nil {
		writeError(c, ports.NotFoundf("domain_not_found"))
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "id must be a positive integer", nil)
		return
	}
	if err := s.gateway.DomainRepo.DeleteTempDomain(c.Request.Context(), id); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) checkGatewayDomain(c *gin.Context) {
	if s.gateway.DomainRepo == nil || s.gateway.Verifier == nil {
		c.JSON(http.StatusOK, gin.H{"status": "queued"})
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "id must be a positive integer", nil)
		return
	}
	dom, err := s.gateway.DomainRepo.GetTempDomain(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}
	res, err := s.gateway.Verifier.CheckDomain(c.Request.Context(), dom)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, res)
}

func (s *Server) dnsGatewayDomain(c *gin.Context) {
	if s.gateway.DomainRepo == nil || s.gateway.TempService == nil {
		c.JSON(http.StatusOK, gin.H{
			"dns_records":       []any{},
			"cf_worker_snippet": "",
		})
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "id must be a positive integer", nil)
		return
	}
	dom, err := s.gateway.DomainRepo.GetTempDomain(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}
	dnsCfg := s.gateway.TempService.GenerateDNSConfig(dom, s.cfg.PublicURL, s.cfg.InboundSecret)
	c.JSON(http.StatusOK, dnsCfg)
}

func (s *Server) listGatewayLogs(c *gin.Context) {
	if s.gateway.LogRepo == nil {
		c.JSON(http.StatusOK, ports.GatewayLogPage{Items: []domain.GatewayLog{}})
		return
	}
	filter := ports.GatewayLogFilter{
		Module: c.Query("module"),
		Level:  c.Query("level"),
		Query:  c.Query("query"),
		Cursor: c.Query("cursor"),
	}
	if lStr := c.Query("limit"); lStr != "" {
		if l, err := strconv.Atoi(lStr); err == nil {
			filter.Limit = l
		}
	}
	page, err := s.gateway.LogRepo.ListGatewayLogs(c.Request.Context(), filter)
	if err != nil {
		writeError(c, err)
		return
	}
	if page.Items == nil {
		page.Items = []domain.GatewayLog{}
	}
	c.JSON(http.StatusOK, page)
}
