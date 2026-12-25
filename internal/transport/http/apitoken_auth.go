package http

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"nexusmail/internal/service/apitoken"

	"github.com/gin-gonic/gin"
)

// apiTokenRoutes is every request a personal API token can make, by method and route pattern, with the scope it
// needs ("" for any live token). Anything not listed is refused with 403, routes added later included, until
// someone lists them on purpose. Sending, deleting, translating (which can reach the official AI), the socket,
// accounts, settings, rules, devices and the tokens themselves are deliberately absent.
var apiTokenRoutes = map[string]string{
	"GET /api/v1/api-tokens/self": "",

	"GET /api/v1/accounts":               apitoken.ScopeMailRead,
	"GET /api/v1/accounts/:id/mailboxes": apitoken.ScopeMailRead,
	"GET /api/v1/messages":               apitoken.ScopeMailRead,
	"GET /api/v1/messages/:id":           apitoken.ScopeMailRead,
	"GET /api/v1/messages/:id/calendar":  apitoken.ScopeMailRead,

	"GET /api/v1/messages/:id/attachments/:attachment_id": apitoken.ScopeMailAttachments,

	// patchMessage refuses a token's move to Trash, Junk, Drafts or Sent (tokenMoveRefused).
	"PATCH /api/v1/messages/:id":      apitoken.ScopeMailOrganize,
	"POST /api/v1/messages/mark-read": apitoken.ScopeMailOrganize,

	// Plain-text drafts only: attachments, deleting and sending are not listed.
	"GET /api/v1/drafts":       apitoken.ScopeMailDrafts,
	"POST /api/v1/drafts":      apitoken.ScopeMailDrafts,
	"GET /api/v1/drafts/:id":   apitoken.ScopeMailDrafts,
	"PATCH /api/v1/drafts/:id": apitoken.ScopeMailDrafts,

	"GET /api/v1/gateway/mailboxes":     apitoken.ScopeTempRead,
	"GET /api/v1/gateway/mailboxes/:id": apitoken.ScopeTempRead,
	"GET /api/v1/gateway/messages":      apitoken.ScopeTempRead,
	"GET /api/v1/gateway/messages/:id":  apitoken.ScopeTempRead,
}

const (
	// apiTokenRequestsPerMinute bounds one token, however legitimate: a script in a loop must not starve the mail
	// sync of the database.
	apiTokenRequestsPerMinute = 300
	authMethodAPIToken        = "api_token"
)

// bearerToken is the credential of an `Authorization: Bearer nmat_…` header, or "" for any other value. Only that
// prefix makes a request a token request: a reverse proxy's own Basic or Bearer header passes through untouched to
// the API key and session checks.
func bearerToken(header string) string {
	scheme, credential, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	credential = strings.TrimSpace(credential)
	if !strings.HasPrefix(credential, apitoken.Prefix) {
		return ""
	}
	return credential
}

// authenticateAPIToken decides a token request completely: it either calls Next or aborts.
func (s *Server) authenticateAPIToken(c *gin.Context, credential string) {
	if s.gateway.APITokens == nil {
		fail(c, http.StatusUnauthorized, "unauthorized", "api tokens are not enabled", nil)
		c.Abort()
		return
	}
	token, err := s.gateway.APITokens.Authenticate(c.Request.Context(), credential)
	switch {
	case errors.Is(err, apitoken.ErrInvalid):
		// Only unknown tokens count, by address: they are what guessing looks like. A live token never spends it.
		if !s.allowAttempt("apitoken:"+c.ClientIP(), apiKeyRateLimit) {
			fail(c, http.StatusTooManyRequests, "rate_limited", "too many failed API token attempts", nil)
		} else {
			fail(c, http.StatusUnauthorized, "invalid_token", "invalid API token", nil)
		}
		c.Abort()
		return
	case errors.Is(err, apitoken.ErrExpired):
		fail(c, http.StatusUnauthorized, "token_expired", "this API token has expired; create a new one", nil)
		c.Abort()
		return
	case err != nil:
		slog.Warn("check api token", "request_id", c.GetString("request_id"), "error", err)
		fail(c, http.StatusServiceUnavailable, "token_check_failed", "the API token could not be checked; retry", nil)
		c.Abort()
		return
	}
	scope, listed := apiTokenRoutes[c.Request.Method+" "+c.FullPath()]
	if !listed {
		fail(c, http.StatusForbidden, "token_route_forbidden", "API tokens cannot make this request", nil)
		c.Abort()
		return
	}
	if scope != "" && !slices.Contains(token.Scopes, scope) {
		fail(c, http.StatusForbidden, "token_scope_missing", "this API token does not have the "+scope+" scope", gin.H{"scope": scope})
		c.Abort()
		return
	}
	if !s.allowAttempt("apitoken-use:"+token.ID, apiTokenRequestsPerMinute) {
		fail(c, http.StatusTooManyRequests, "rate_limited", "too many requests for this API token", nil)
		c.Abort()
		return
	}
	c.Set("auth_method", authMethodAPIToken)
	c.Set("api_token", token)
	c.Next()
}

// viaAPIToken reports whether the request was authenticated by a personal API token.
func viaAPIToken(c *gin.Context) bool { return c.GetString("auth_method") == authMethodAPIToken }

// tokenProtectedRoles are the folders a token may not move mail into: Trash and Junk are a deletion by another
// name, and Drafts and Sent hold mail the owner wrote.
var tokenProtectedRoles = []string{"trash", "junk", "drafts", "sent"}
