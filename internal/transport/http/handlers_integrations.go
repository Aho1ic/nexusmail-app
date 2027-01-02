package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
	"nexusmail/internal/service/apitoken"
	"nexusmail/internal/service/pushnotify"

	"github.com/gin-gonic/gin"
)

// integrationBodyLimit bounds a settings request for push targets and tokens: a few short fields.
const integrationBodyLimit = 16 << 10

// bindIntegrationJSON reads the whole body within the limit and refuses unknown fields, so a misspelt switch is an
// error rather than silently left off.
func bindIntegrationJSON(c *gin.Context, into any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, integrationBodyLimit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			fail(c, http.StatusRequestEntityTooLarge, "payload_too_large", "request body is too large", nil)
			return false
		}
		fail(c, http.StatusBadRequest, "invalid_request", "request body could not be read", nil)
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		fail(c, http.StatusBadRequest, "invalid_request", "request body is not valid JSON for this request", nil)
		return false
	}
	if decoder.More() {
		fail(c, http.StatusBadRequest, "invalid_request", "request body has more than one JSON value", nil)
		return false
	}
	return true
}

func (s *Server) pushEnabled(c *gin.Context) bool {
	if s.gateway.Push == nil {
		fail(c, http.StatusNotFound, "not_found", "push notifications are not enabled", nil)
		return false
	}
	return true
}

func pushTargetID(c *gin.Context) (string, bool) {
	id := c.Param("id")
	if !pushnotify.ValidID(id) {
		fail(c, http.StatusNotFound, "not_found", "push target not found", nil)
		return "", false
	}
	return id, true
}

// writePushError gives the push settings' own failures their own codes; the rest go through writeError.
func writePushError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, pushnotify.ErrTargetLimit):
		fail(c, http.StatusConflict, "push_target_limit", err.Error(), gin.H{"limit": pushnotify.MaxTargets})
	case errors.Is(err, pushnotify.ErrInsecureURL):
		fail(c, http.StatusBadRequest, "push_url_insecure", err.Error(), nil)
	default:
		writeError(c, err)
	}
}

func (s *Server) listPushTargets(c *gin.Context) {
	if !s.pushEnabled(c) {
		return
	}
	items, err := s.gateway.Push.List(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"items": items, "limit": pushnotify.MaxTargets,
		"allow_private": s.gateway.Push.AllowsPrivate(), "link_available": s.gateway.Push.HasLink(),
	})
}

func (s *Server) createPushTarget(c *gin.Context) {
	if !s.pushEnabled(c) {
		return
	}
	var input pushnotify.Input
	if !bindIntegrationJSON(c, &input) {
		return
	}
	item, err := s.gateway.Push.Create(c.Request.Context(), input)
	if err != nil {
		writePushError(c, err)
		return
	}
	c.JSON(http.StatusCreated, item)
}

func (s *Server) patchPushTarget(c *gin.Context) {
	if !s.pushEnabled(c) {
		return
	}
	id, ok := pushTargetID(c)
	if !ok {
		return
	}
	var input pushnotify.Input
	if !bindIntegrationJSON(c, &input) {
		return
	}
	item, err := s.gateway.Push.Update(c.Request.Context(), id, input)
	if err != nil {
		writePushError(c, err)
		return
	}
	c.JSON(http.StatusOK, item)
}

func (s *Server) deletePushTarget(c *gin.Context) {
	if !s.pushEnabled(c) {
		return
	}
	id, ok := pushTargetID(c)
	if !ok {
		return
	}
	if err := s.gateway.Push.Delete(c.Request.Context(), id); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) testPushTarget(c *gin.Context) {
	if !s.pushEnabled(c) {
		return
	}
	id, ok := pushTargetID(c)
	if !ok {
		return
	}
	var delivery *pushnotify.DeliveryError
	switch err := s.gateway.Push.Test(c.Request.Context(), id); {
	case err == nil:
		c.JSON(http.StatusOK, gin.H{"delivered": true})
	case errors.As(err, &delivery):
		// The reason is a stable code (pushnotify.Reason*); it never carries the address or the answer's text.
		fail(c, http.StatusBadGateway, "push_delivery_failed", "the test notification was not delivered", gin.H{"reason": delivery.Reason})
	default:
		writeError(c, err)
	}
}

func (s *Server) tokensEnabled(c *gin.Context) bool {
	if s.gateway.APITokens == nil {
		fail(c, http.StatusNotFound, "not_found", "api tokens are not enabled", nil)
		return false
	}
	return true
}

func (s *Server) listAPITokens(c *gin.Context) {
	if !s.tokensEnabled(c) {
		return
	}
	items, err := s.gateway.APITokens.List(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "scopes": apitoken.Scopes, "expiry_days": apitoken.ExpiryDays})
}

func (s *Server) createAPIToken(c *gin.Context) {
	if !s.tokensEnabled(c) {
		return
	}
	var input apitoken.Input
	if !bindIntegrationJSON(c, &input) {
		return
	}
	if err := s.checkTokenMailboxes(c.Request.Context(), input); err != nil {
		writeError(c, err)
		return
	}
	created, err := s.gateway.APITokens.Create(c.Request.Context(), input)
	if errors.Is(err, apitoken.ErrLimit) {
		fail(c, http.StatusConflict, "api_token_limit", err.Error(), nil)
		return
	}
	if err != nil {
		writeError(c, err)
		return
	}
	// The token is in this answer and nowhere else; it must not be kept by a cache on the way.
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusCreated, created)
}

// checkTokenMailboxes refuses a token for a mailbox there is not: the next one made could not get its id, but somebody would
// wait for mail that never comes.
func (s *Server) checkTokenMailboxes(ctx context.Context, input apitoken.Input) error {
	if len(input.AccountIDs) > 0 {
		accounts, err := s.accounts.List(ctx)
		if err != nil {
			return err
		}
		for _, id := range input.AccountIDs {
			if !slices.ContainsFunc(accounts, func(account domain.Account) bool { return account.ID == id }) {
				return ports.Invalidf("no account %d", id)
			}
		}
	}
	if len(input.TempMailboxIDs) == 0 {
		return nil
	}
	var mailboxes []ports.TempMailboxSummary
	if s.gateway.TempService != nil {
		var err error
		if mailboxes, err = s.gateway.TempService.ListMailboxes(ctx); err != nil {
			return err
		}
	}
	for _, id := range input.TempMailboxIDs {
		if !slices.ContainsFunc(mailboxes, func(mailbox ports.TempMailboxSummary) bool { return mailbox.Mailbox.ID == id }) {
			return ports.Invalidf("no temporary mailbox %d", id)
		}
	}
	return nil
}

// apiTokenSelf answers a token request with the token's own name, scopes and expiry, so a script can check what it
// holds. Anything else asking has no token to describe.
func (s *Server) apiTokenSelf(c *gin.Context) {
	token, ok := c.Get("api_token")
	if !ok || !viaAPIToken(c) {
		fail(c, http.StatusNotFound, "not_found", "this request was not made with an API token", nil)
		return
	}
	c.JSON(http.StatusOK, token)
}

func (s *Server) deleteAPIToken(c *gin.Context) {
	if !s.tokensEnabled(c) {
		return
	}
	id := c.Param("id")
	if !apitoken.ValidID(id) {
		fail(c, http.StatusNotFound, "not_found", "api token not found", nil)
		return
	}
	if err := s.gateway.APITokens.Delete(c.Request.Context(), id); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// tokenMoveRefused answers 403 when a token asks to move mail where a token may not put it, and reports whether it
// did. Archiving and other folders are fine.
func (s *Server) tokenMoveRefused(c *gin.Context, junk, trash bool, mailboxID *int64) bool {
	refuse := func() bool {
		fail(c, http.StatusForbidden, "token_move_forbidden", "API tokens cannot move mail to Trash, Junk, Drafts or Sent", nil)
		return true
	}
	if junk || trash {
		return refuse()
	}
	if mailboxID == nil {
		return false
	}
	mailbox, err := s.repo.GetMailbox(c.Request.Context(), *mailboxID)
	if err != nil {
		// The move itself reports a mailbox that is not there.
		return false
	}
	if slices.Contains(tokenProtectedRoles, mailbox.Role) {
		return refuse()
	}
	return false
}
