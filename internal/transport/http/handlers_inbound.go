package http

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"nexusmail/internal/ports"
	"nexusmail/internal/service/tempmail"

	"github.com/gin-gonic/gin"
)

func (s *Server) inboundAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.cfg.InboundSecret == "" {
			fail(c, http.StatusServiceUnavailable, "inbound_not_configured", "Inbound endpoint is not configured", nil)
			c.Abort()
			return
		}

		tsStr := c.GetHeader("X-Nexus-Timestamp")
		sigHeader := c.GetHeader("X-Nexus-Signature")
		fromHdr := c.GetHeader("X-Nexus-Envelope-From")
		toHdr := c.GetHeader("X-Nexus-Envelope-To")

		if tsStr == "" || sigHeader == "" {
			fail(c, http.StatusUnauthorized, "signature_invalid", "Missing required inbound signature headers", nil)
			c.Abort()
			return
		}

		ts, err := strconv.ParseInt(tsStr, 10, 64)
		if err != nil {
			fail(c, http.StatusUnauthorized, "signature_invalid", "Invalid timestamp header", nil)
			c.Abort()
			return
		}

		nowSec := time.Now().Unix()
		if math.Abs(float64(nowSec-ts)) > 300 {
			fail(c, http.StatusUnauthorized, "signature_expired", "Inbound signature has expired", nil)
			c.Abort()
			return
		}

		if !strings.HasPrefix(sigHeader, "v1=") {
			fail(c, http.StatusUnauthorized, "signature_invalid", "Unsupported signature version", nil)
			c.Abort()
			return
		}
		expectedHexSig := strings.TrimPrefix(sigHeader, "v1=")

		// Read body with limit
		limited := http.MaxBytesReader(c.Writer, c.Request.Body, s.cfg.InboundMaxBytes+1)
		bodyBytes, err := io.ReadAll(limited)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				fail(c, http.StatusRequestEntityTooLarge, "payload_too_large", "Inbound payload exceeds size limit", nil)
				c.Abort()
				return
			}
			fail(c, http.StatusBadRequest, "invalid_input", "Failed to read inbound body", nil)
			c.Abort()
			return
		}

		if int64(len(bodyBytes)) > s.cfg.InboundMaxBytes {
			fail(c, http.StatusRequestEntityTooLarge, "payload_too_large", "Inbound payload exceeds size limit", nil)
			c.Abort()
			return
		}

		// Compute body sha256 hex
		bodyHash := sha256.Sum256(bodyBytes)
		bodyHashHex := hex.EncodeToString(bodyHash[:])

		// Base = "v1\n{ts}\n{from_hdr}\n{to_hdr}\n{sha256hex(body)}"
		baseStr := fmt.Sprintf("v1\n%s\n%s\n%s\n%s", tsStr, fromHdr, toHdr, bodyHashHex)

		mac := hmac.New(sha256.New, []byte(s.cfg.InboundSecret))
		mac.Write([]byte(baseStr))
		computedSig := hex.EncodeToString(mac.Sum(nil))

		if !hmac.Equal([]byte(expectedHexSig), []byte(computedSig)) {
			fail(c, http.StatusUnauthorized, "signature_invalid", "Inbound signature mismatch", nil)
			c.Abort()
			return
		}

		// Put back body and envelope for handlers
		c.Set("inbound_body", bodyBytes)
		c.Next()
	}
}

func (s *Server) inboundWebhook(c *gin.Context) {
	if s.gateway.InboundPipe == nil {
		fail(c, http.StatusServiceUnavailable, "inbound_not_configured", "Inbound pipeline is not configured", nil)
		return
	}

	bodyBytes := c.MustGet("inbound_body").([]byte)
	fromHdr := c.GetHeader("X-Nexus-Envelope-From")
	toHdr := c.GetHeader("X-Nexus-Envelope-To")

	from, _ := url.QueryUnescape(fromHdr)
	to, _ := url.QueryUnescape(toHdr)

	env := tempmail.InboundEnvelope{
		From:    from,
		To:      []string{to},
		Ingress: "webhook",
	}

	results, err := s.gateway.InboundPipe.Accept(c.Request.Context(), env, bytes.NewReader(bodyBytes))
	if err != nil {
		inboundError(c, err)
		return
	}

	if len(results) == 0 {
		fail(c, http.StatusNotFound, "recipient_unknown", "Recipient unknown", nil)
		return
	}

	res := results[0]
	if res.Status == "delivered" {
		c.JSON(http.StatusAccepted, gin.H{
			"status":     "accepted",
			"message_id": res.MessageID,
		})
		return
	}
	if res.Status == "duplicate" {
		c.JSON(http.StatusOK, gin.H{
			"status":     "duplicate",
			"message_id": res.MessageID,
		})
		return
	}

	fail(c, http.StatusNotFound, "recipient_unknown", "Recipient not active or expired", nil)
}

func (s *Server) inboundDeliver(c *gin.Context) {
	if s.gateway.InboundPipe == nil {
		fail(c, http.StatusServiceUnavailable, "inbound_not_configured", "Inbound pipeline is not configured", nil)
		return
	}

	bodyBytes := c.MustGet("inbound_body").([]byte)
	fromHdr := c.GetHeader("X-Nexus-Envelope-From")
	toHdr := c.GetHeader("X-Nexus-Envelope-To")

	from, _ := url.QueryUnescape(fromHdr)
	rawTos := strings.Split(toHdr, ",")
	tos := make([]string, 0, len(rawTos))
	for _, rawTo := range rawTos {
		unescaped, err := url.QueryUnescape(strings.TrimSpace(rawTo))
		if err == nil && unescaped != "" {
			tos = append(tos, unescaped)
		}
	}

	env := tempmail.InboundEnvelope{
		From:    from,
		To:      tos,
		Ingress: "deliver",
	}

	results, err := s.gateway.InboundPipe.Accept(c.Request.Context(), env, bytes.NewReader(bodyBytes))
	if err != nil {
		inboundError(c, err)
		return
	}

	type deliverResultItem struct {
		Recipient string `json:"recipient"`
		Status    string `json:"status"`
		Code      int    `json:"code"`
		MessageID *int64 `json:"message_id,omitempty"`
	}

	resItems := make([]deliverResultItem, 0, len(results))
	for _, r := range results {
		var code int
		var mid *int64
		if r.MessageID > 0 {
			mid = &r.MessageID
		}

		switch r.Status {
		case "delivered":
			code = 250
		case "duplicate":
			code = 250
		default:
			code = 550
		}

		resItems = append(resItems, deliverResultItem{
			Recipient: r.Recipient,
			Status:    r.Status,
			Code:      code,
			MessageID: mid,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"results": resItems,
	})
}

// inboundError answers a pipeline refusal with the status spec §7.3 assigns it. A full
// rate bucket is 429 rate_limited — a reason to retry later — and an oversize
// message is 413 payload_too_large, a final answer; the generic mapping would have
// called them quota_exhausted and message_too_large.
func inboundError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, ports.ErrExhausted):
		fail(c, http.StatusTooManyRequests, "rate_limited", "Too much mail for this domain, retry later", nil)
	case errors.Is(err, ports.ErrTooLarge):
		fail(c, http.StatusRequestEntityTooLarge, "payload_too_large", "Inbound payload exceeds size limit", nil)
	case errors.Is(err, ports.ErrNotFound):
		fail(c, http.StatusNotFound, "recipient_unknown", "Recipient mailbox not found", nil)
	default:
		writeError(c, err)
	}
}
