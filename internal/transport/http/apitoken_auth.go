package http

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"nexusmail/internal/ports"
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

// tokenSubjects says, for a token that is for some mailboxes only, whether a request is about one of them. What is not is
// answered like something that does not exist, so that the token cannot even find out which mailboxes there are. A list is
// let through: its handler answers with what the token may see (tokenAccounts, tokenTempMailboxes). A listed route without
// an entry here is refused to such a token.
var tokenSubjects = map[string]func(*Server, *gin.Context, apitoken.View) (bool, error){
	"GET /api/v1/accounts": listOfItsOwn,
	"GET /api/v1/accounts/:id/mailboxes": func(_ *Server, c *gin.Context, token apitoken.View) (bool, error) {
		return token.MayAccount(pathID(c)), nil
	},
	"GET /api/v1/messages":            folderOfItsOwn,
	"POST /api/v1/messages/mark-read": folderOfItsOwn,

	"GET /api/v1/messages/:id":                            messageOfItsOwn,
	"GET /api/v1/messages/:id/calendar":                   messageOfItsOwn,
	"GET /api/v1/messages/:id/attachments/:attachment_id": messageOfItsOwn,
	"PATCH /api/v1/messages/:id":                          messageOfItsOwn,

	"GET /api/v1/drafts": listOfItsOwn,
	// The account is in the body, which createDraft reads.
	"POST /api/v1/drafts":      listOfItsOwn,
	"GET /api/v1/drafts/:id":   draftOfItsOwn,
	"PATCH /api/v1/drafts/:id": draftOfItsOwn,

	"GET /api/v1/gateway/mailboxes": listOfItsOwn,
	"GET /api/v1/gateway/mailboxes/:id": func(_ *Server, c *gin.Context, token apitoken.View) (bool, error) {
		return token.MayTempMailbox(pathID(c)), nil
	},
	"GET /api/v1/gateway/messages": listOfItsOwn,
	"GET /api/v1/gateway/messages/:id": func(s *Server, c *gin.Context, token apitoken.View) (bool, error) {
		if s.gateway.MessageRepo == nil {
			return false, nil
		}
		message, err := s.gateway.MessageRepo.GetTempMessage(c.Request.Context(), pathID(c))
		return err == nil && token.MayTempMailbox(message.MailboxID), missingIsFine(err)
	},
}

func listOfItsOwn(*Server, *gin.Context, apitoken.View) (bool, error) { return true, nil }

// folderOfItsOwn is for a list that can be narrowed to one folder: asking for it has it synchronized.
func folderOfItsOwn(s *Server, c *gin.Context, token apitoken.View) (bool, error) {
	id, err := strconv.ParseInt(c.Query("mailbox_id"), 10, 64)
	if err != nil {
		// None, or one the handler refuses.
		return true, nil
	}
	mailbox, err := s.repo.GetMailbox(c.Request.Context(), id)
	return err == nil && token.MayAccount(mailbox.AccountID), missingIsFine(err)
}

func messageOfItsOwn(s *Server, c *gin.Context, token apitoken.View) (bool, error) {
	message, _, err := s.messages.Get(c.Request.Context(), pathID(c))
	return err == nil && token.MayAccount(message.AccountID), missingIsFine(err)
}

func draftOfItsOwn(s *Server, c *gin.Context, token apitoken.View) (bool, error) {
	draft, _, err := s.drafts.Get(c.Request.Context(), pathID(c))
	return err == nil && token.MayAccount(draft.AccountID), missingIsFine(err)
}

func missingIsFine(err error) error {
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

// pathID is the :id of the route, 0 for one that is none: no mailbox has that.
func pathID(c *gin.Context) int64 {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	return id
}

// tokenAccounts are the accounts this request may see, nil for all.
func tokenAccounts(c *gin.Context) []int64 {
	if token, ok := requestToken(c); ok && len(token.AccountIDs) > 0 {
		return token.AccountIDs
	}
	return nil
}

// tokenTempMailboxes are the temporary mailboxes this request may see, nil for all.
func tokenTempMailboxes(c *gin.Context) []int64 {
	if token, ok := requestToken(c); ok && len(token.TempMailboxIDs) > 0 {
		return token.TempMailboxIDs
	}
	return nil
}

func requestToken(c *gin.Context) (apitoken.View, bool) {
	value, _ := c.Get("api_token")
	token, ok := value.(apitoken.View)
	return token, ok && viaAPIToken(c)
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
	if len(token.AccountIDs) > 0 && strings.HasPrefix(scope, "mail.") || len(token.TempMailboxIDs) > 0 && strings.HasPrefix(scope, "temp.") {
		subject := tokenSubjects[c.Request.Method+" "+c.FullPath()]
		if subject == nil {
			fail(c, http.StatusForbidden, "token_route_forbidden", "API tokens for some mailboxes cannot make this request", nil)
			c.Abort()
			return
		}
		switch may, err := subject(s, c, token); {
		case err != nil:
			writeError(c, err)
			c.Abort()
			return
		case !may:
			fail(c, http.StatusNotFound, "not_found", "not found", nil)
			c.Abort()
			return
		}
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
