package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// translateClient never follows redirects: a misconfigured or hostile
// NEXUSMAIL_TRANSLATE_URL must not be able to bounce the message body to a
// third host via a 302.
var translateClient = &http.Client{
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

const (
	maxTranslateSourceRunes = 12_000
	translateTimeout        = 20 * time.Second
)

// translateFields is exactly what the outbound request body carries.
var translateFields = []string{"text", "target_lang"}

// translateDisclosureJSON is what a client shows before the first translation:
// who receives the message and what is sent. endpoint_id binds the user's
// consent to this endpoint; the translate call must echo it, so consent given
// for one recipient never covers another after the operator changes the URL.
type translateDisclosureJSON struct {
	Configured bool     `json:"configured"`
	Endpoint   string   `json:"endpoint,omitempty"`
	Host       string   `json:"host,omitempty"`
	EndpointID string   `json:"endpoint_id,omitempty"`
	Local      bool     `json:"local"`
	Fields     []string `json:"fields"`
	MaxChars   int      `json:"max_chars"`
}

// translateEndpointID fingerprints the full configured URL (query included,
// since a different key or tenant in the query is a different recipient). It
// is not secret, and it does not reveal the URL.
func translateEndpointID(raw string) string {
	digest := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(digest[:12])
}

// translateDisclosure builds the disclosure. The endpoint is shown without
// userinfo or query: those are where an operator puts credentials, and the
// person deciding whether to send mail needs the recipient, not its key.
func translateDisclosure(raw string) translateDisclosureJSON {
	disclosure := translateDisclosureJSON{Fields: translateFields, MaxChars: maxTranslateSourceRunes}
	if raw == "" {
		return disclosure
	}
	disclosure.Configured = true
	disclosure.EndpointID = translateEndpointID(raw)
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		disclosure.Endpoint = "(unparseable NEXUSMAIL_TRANSLATE_URL)"
		return disclosure
	}
	shown := url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: parsed.Path}
	disclosure.Endpoint = shown.String()
	if parsed.RawQuery != "" {
		disclosure.Endpoint += "?…"
	}
	disclosure.Host = parsed.Hostname()
	if parsed.Hostname() == "localhost" {
		disclosure.Local = true
	} else if ip := net.ParseIP(parsed.Hostname()); ip != nil && ip.IsLoopback() {
		disclosure.Local = true
	}
	return disclosure
}

func (s *Server) getTranslateDisclosure(c *gin.Context) {
	c.JSON(http.StatusOK, translateDisclosure(s.cfg.TranslateURL))
}

// translateMessage forwards the message body to an optional deployment-configured
// HTTP translator. The row is never rewritten: the client shows the result beside
// the original, so a bad translation cannot destroy the source of truth.
//
// Nothing is sent unless the request carries the endpoint_id of the endpoint
// configured now: a client that has not shown the disclosure, or showed it for
// an endpoint that has since changed, gets 409 translate_consent_required and no
// outbound request is made.
func (s *Server) translateMessage(c *gin.Context) {
	id, ok := idParam(c, "id")
	if !ok {
		return
	}
	var input struct {
		TargetLang string `json:"target_lang"`
		EndpointID string `json:"endpoint_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil || strings.TrimSpace(input.TargetLang) == "" {
		fail(c, 400, "invalid_request", "target_lang is required", nil)
		return
	}
	lang := strings.TrimSpace(input.TargetLang)
	if len(lang) > 16 || strings.ContainsAny(lang, " \t\r\n\"\\") {
		fail(c, 400, "invalid_request", "target_lang is malformed", nil)
		return
	}
	if s.cfg.TranslateURL == "" {
		fail(c, 400, "translate_not_configured", "gateway has no NEXUSMAIL_TRANSLATE_URL configured", nil)
		return
	}
	disclosure := translateDisclosure(s.cfg.TranslateURL)
	if input.EndpointID != disclosure.EndpointID {
		fail(c, http.StatusConflict, "translate_consent_required", "confirm the translation endpoint before sending mail to it", gin.H{"disclosure": disclosure})
		return
	}
	message, _, err := s.messages.Get(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}
	source := message.BodyText
	if source == "" {
		source = message.Snippet
	}
	source = strings.TrimSpace(source)
	if source == "" {
		fail(c, 400, "empty_body", "message has no text body to translate", nil)
		return
	}
	// Bound the outbound payload: a multi-megabyte newsletter should not become
	// a multi-megabyte POST to an external service the operator configured.
	if runes := []rune(source); len(runes) > maxTranslateSourceRunes {
		source = string(runes[:maxTranslateSourceRunes])
	}
	// The outbound call lives under the request's own context: when the user
	// leaves the message, the browser aborts the fetch, the server sees the
	// disconnect, and the request to the translator is cancelled with it. The
	// timeout still bounds a translator that never answers.
	ctx, cancel := context.WithTimeout(c.Request.Context(), translateTimeout)
	defer cancel()
	payload, err := json.Marshal(map[string]string{"text": source, "target_lang": lang})
	if err != nil {
		writeError(c, err)
		return
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.TranslateURL, bytes.NewReader(payload))
	if err != nil {
		writeError(c, err)
		return
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := translateClient.Do(request)
	if err != nil {
		if c.Request.Context().Err() != nil {
			// The caller is gone; nobody reads this response.
			c.Status(499)
			return
		}
		fail(c, 502, "translate_failed", "translation service is unreachable", nil)
		return
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if err != nil {
		fail(c, 502, "translate_failed", "translation service returned an unreadable body", nil)
		return
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		fail(c, 502, "translate_failed", fmt.Sprintf("translation service answered HTTP %d", response.StatusCode), nil)
		return
	}
	var result struct {
		Text               string `json:"text"`
		DetectedSourceLang string `json:"detected_source_lang"`
	}
	if err := json.Unmarshal(body, &result); err != nil || strings.TrimSpace(result.Text) == "" {
		fail(c, 502, "translate_failed", "translation service returned no text", nil)
		return
	}
	c.JSON(200, gin.H{"text": result.Text, "detected_source_lang": result.DetectedSourceLang})
}
