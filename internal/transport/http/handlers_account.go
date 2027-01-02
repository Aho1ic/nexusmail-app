package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
	"nexusmail/internal/provider"
	providerauth "nexusmail/internal/provider/auth"
	"nexusmail/internal/provider/oauth"
	accountservice "nexusmail/internal/service/account"
	sessionservice "nexusmail/internal/service/session"

	"github.com/gin-gonic/gin"
)

// loginBodyLimit bounds the anonymous login request. The body is one API key
// in a small JSON object; the limit is applied before decoding, to a declared
// Content-Length and to a chunked body alike, because this endpoint runs before
// authentication and before the failed-attempt throttle.
const loginBodyLimit = 4 << 10

func (s *Server) createSession(c *gin.Context) {
	if c.Request.ContentLength > loginBodyLimit {
		fail(c, http.StatusRequestEntityTooLarge, "payload_too_large", "login request is too large", nil)
		return
	}
	// The whole body is read within the limit before it is decoded. A streaming decoder stops after the first JSON
	// value, so a body whose first value was complete never read the rest, and an oversized one was accepted
	// rather than answered 413 (review round 3, S12). Unmarshal also refuses anything after that value.
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, loginBodyLimit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			fail(c, http.StatusRequestEntityTooLarge, "payload_too_large", "login request is too large", nil)
			return
		}
		fail(c, 400, "invalid_request", "api_key is required", nil)
		return
	}
	var input struct {
		APIKey string `json:"api_key"`
		Code   string `json:"code"`
	}
	if err := json.Unmarshal(body, &input); err != nil || input.APIKey == "" {
		fail(c, 400, "invalid_request", "api_key is required", nil)
		return
	}
	throttle := loginThrottleKey(c)
	// The code is asked for only once the key is right: a wrong key must not tell whether there is one.
	if s.sessions.CheckAPIKey(input.APIKey) && !s.passSignInCode(c, input.Code) {
		return
	}
	token, csrf, expires, err := s.sessions.Create(c.Request.Context(), input.APIKey)
	if err != nil {
		// Only failed attempts are counted, which is the policy the X-API-Key channel
		// in authenticate() already follows. The throttle used to run as middleware
		// ahead of this handler and counted every request, successes included, with no
		// path that ever reset a bucket: five anonymous requests a minute were enough
		// to spend the budget the real user needs and lock them out for as long as the
		// attacker kept going, no credential involved. Deciding the 429 after the key
		// is checked means the ceiling can only ever refuse a wrong key.
		if !s.allowAttempt(throttle, loginRateLimit) {
			fail(c, 429, "rate_limited", "too many login attempts", nil)
			return
		}
		fail(c, http.StatusUnauthorized, "invalid_api_key", "invalid API key", nil)
		return
	}
	s.clearAttempts(throttle)
	secure := strings.HasPrefix(s.cfg.PublicURL, "https://")
	// expires is the session's absolute cap. The idle deadline slides server-side,
	// so the cookie has to outlive it; expires_at tells the client the same moment,
	// which it reads as "when the cookie stops being sent".
	http.SetCookie(c.Writer, &http.Cookie{Name: sessionservice.CookieName, Value: token, Path: "/", HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode, Expires: time.UnixMilli(expires)})
	c.JSON(http.StatusCreated, gin.H{"csrf_token": csrf, "expires_at": expires})
}

// deleteSession revokes the calling session on the server. When the delete
// fails the cookie is left in place and the client gets 503
// session_revoke_failed: clearing it would tell the browser it is signed out
// while the session stays valid for anyone holding a copy of the cookie, and
// would take away the cookie the client needs to retry the revocation.
func (s *Server) deleteSession(c *gin.Context) {
	if token, err := c.Cookie(sessionservice.CookieName); err == nil {
		if err := s.sessions.Delete(c.Request.Context(), token); err != nil {
			slog.Warn("revoke web session", "request_id", c.GetString("request_id"), "error", err)
			fail(c, http.StatusServiceUnavailable, "session_revoke_failed", "the session could not be revoked on the server; retry", nil)
			return
		}
	}
	secure := strings.HasPrefix(s.cfg.PublicURL, "https://")
	http.SetCookie(c.Writer, &http.Cookie{Name: sessionservice.CookieName, Value: "", Path: "/", HttpOnly: true, Secure: secure, MaxAge: -1, SameSite: http.SameSiteStrictMode})
	c.Status(http.StatusNoContent)
}

func (s *Server) createAccount(c *gin.Context) {
	var input struct {
		Provider    string `json:"provider" binding:"required"`
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
		Username    string `json:"username"`
		Auth        struct {
			Type     string `json:"type"`
			Password string `json:"password"`
		} `json:"auth"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		fail(c, 400, "invalid_request", err.Error(), nil)
		return
	}
	// The preset already carries the decision, and the account service branches on
	// the same field. Re-deriving it from a provider name list here meant a new
	// oauth2 provider silently fell through to AddPassword and answered with the
	// misleading "provider requires OAuth2" 400. Get also owns the unknown-provider
	// rejection, so that 400 has one source instead of two.
	preset, err := provider.Get(input.Provider)
	if err != nil {
		writeError(c, err)
		return
	}
	if preset.AuthType == "oauth2" {
		// state is discarded here: the popup completes through the callback, which
		// looks the state up itself. Only the manual flow needs it handed back, and
		// that has its own endpoint.
		authURL, _, err := s.oauth.Start(input.Provider, input.DisplayName)
		if err != nil {
			writeOAuthError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, gin.H{"authorization_url": authURL})
		return
	}
	account, err := s.accounts.AddPassword(c.Request.Context(), input.Provider, input.Email, input.DisplayName, input.Username, input.Auth.Password)
	if err != nil {
		writeError(c, err)
		return
	}
	s.sync.StartAccount(s.appCtx, account)
	c.JSON(http.StatusCreated, account)
}

func (s *Server) oauthCallback(c *gin.Context) {
	providerName := c.Param("provider")
	if oauthError := c.Query("error"); oauthError != "" {
		c.Redirect(http.StatusFound, "/?oauth=error&reason="+url.QueryEscape(oauthError))
		return
	}
	grant, err := s.oauth.Exchange(c.Request.Context(), providerName, c.Query("state"), c.Query("code"))
	if err != nil {
		// Both failure paths redirect, because the browser that lands here is a
		// popup the SPA is waiting on: a JSON body would strand it on an error page
		// it cannot close itself. The reason is the machine-readable cause only —
		// err carries provider and state detail that does not belong in a URL the
		// user can see and share, and goes to the log.
		slog.Warn("oauth exchange failed", "request_id", c.GetString("request_id"), "provider", providerName, "error", err)
		c.Redirect(http.StatusFound, "/?oauth=error&reason="+oauth.FailureReason(err))
		return
	}
	if _, _, err := s.connectOAuth(c.Request.Context(), providerName, grant); err != nil {
		// Same reasoning as the exchange failure, and the same popup waiting on it.
		if errors.Is(err, accountservice.ErrOtherAddress) {
			// The page has to say which mailbox was signed in to, or the person repeats the same mistake. The address
			// travels in the fragment, which no server or proxy log ever sees.
			c.Redirect(http.StatusFound, "/?oauth=error&reason=wrong_account#signed-in-as="+url.QueryEscape(grant.Email))
			return
		}
		slog.Warn("oauth account rejected", "request_id", c.GetString("request_id"), "provider", providerName, "error", err)
		c.Redirect(http.StatusFound, "/?oauth=error&reason=account_rejected")
		return
	}
	c.Redirect(http.StatusFound, "/?oauth=success")
}

// connectOAuth stores what a completed consent gave and has the account sync. A consent for an account that is
// already connected - asked for as such, or given again through 连接邮箱 - replaces its refresh token and keeps the
// account, its mail and its drafts. The bool reports whether the account is new.
func (s *Server) connectOAuth(ctx context.Context, providerName string, grant oauth.Grant) (domain.Account, bool, error) {
	if grant.AccountID == 0 {
		account, err := s.accounts.AddOAuth(ctx, providerName, grant.Email, grant.DisplayName, grant.RefreshToken)
		if err == nil {
			s.sync.StartAccount(s.appCtx, account)
			return account, true, nil
		}
		if !errors.Is(err, ports.ErrAccountExists) {
			return domain.Account{}, false, err
		}
	}
	account, err := s.accounts.WithRefreshToken(ctx, grant.AccountID, providerName, grant.Email, grant.RefreshToken)
	if err != nil {
		return domain.Account{}, false, err
	}
	account, err = s.replaceCredential(ctx, account)
	return account, false, err
}

// renewAccount gives a connected account a new credential in place. It used to take deleting the account and
// adding it again, which deletes its drafts with it. A password account is signed in to once first, so a mistyped
// code changes nothing; an OAuth one answers with the consent page to open, as createAccount does.
func (s *Server) renewAccount(c *gin.Context) {
	id, ok := idParam(c, "id")
	if !ok {
		return
	}
	var input struct {
		Password string `json:"password"`
	}
	// No body at all is an OAuth account's request.
	if err := c.ShouldBindJSON(&input); err != nil && !errors.Is(err, io.EOF) {
		fail(c, 400, "invalid_request", err.Error(), nil)
		return
	}
	ctx := c.Request.Context()
	current, err := s.repo.GetAccount(ctx, id)
	if err != nil {
		writeError(c, err)
		return
	}
	if current.AuthType == "oauth2" {
		authURL, _, err := s.oauth.StartAgain(current)
		if err != nil {
			writeOAuthError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, gin.H{"authorization_url": authURL})
		return
	}
	account, err := s.accounts.WithPassword(ctx, id, input.Password)
	if err != nil {
		writeError(c, err)
		return
	}
	if err := s.sync.CheckLogin(ctx, account); err != nil {
		if errors.Is(err, providerauth.ErrCredentialRejected) {
			// The provider's own words go to the log: they are the evidence, and the page says what to do about them.
			slog.Warn("new credential refused", "request_id", c.GetString("request_id"), "account_id", id, "error", err)
			fail(c, http.StatusBadRequest, "credential_rejected", "the mail provider refused this credential; the stored one was not changed", nil)
			return
		}
		writeError(c, err)
		return
	}
	account, err = s.replaceCredential(ctx, account)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, account)
}

// replaceCredential stores the account's new credential and starts its connections again with it. They are stopped
// first: a loop still holding the old refresh token could store its successor over the new one, and a parked one
// would wait out its quarter of an hour before trying again.
func (s *Server) replaceCredential(ctx context.Context, account domain.Account) (domain.Account, error) {
	// Once they are stopped this has to finish: the browser may close the consent window at any moment, and a
	// cancelled request would leave the account without any connection until the next restart.
	ctx = context.WithoutCancel(ctx)
	s.sync.StopAccount(account.ID)
	err := s.accounts.SaveCredential(ctx, account)
	if err == nil {
		// The cached token belongs to the replaced credential, and AccessToken would refresh with its refresh token.
		if s.oauth != nil {
			s.oauth.DropAccountTokens(account.ID)
		}
		// The refusal on record is about the old credential, and the account list is read again at once.
		if statusErr := s.repo.UpdateAccountStatus(ctx, account.ID, "connecting", nil); statusErr != nil {
			slog.Warn("clear account status after a new credential", "account_id", account.ID, "error", statusErr)
		}
	}
	stored, readErr := s.repo.GetAccount(ctx, account.ID)
	if readErr != nil {
		return domain.Account{}, errors.Join(err, readErr)
	}
	// With the old credential when the new one could not be stored.
	s.sync.StartAccount(s.appCtx, stored)
	return stored, err
}

func (s *Server) listAccounts(c *gin.Context) {
	items, err := s.accounts.List(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	if only := tokenAccounts(c); only != nil {
		items = slices.DeleteFunc(items, func(item domain.Account) bool { return !slices.Contains(only, item.ID) })
	}
	c.JSON(200, gin.H{"items": items})
}

func (s *Server) deleteAccount(c *gin.Context) {
	id, ok := idParam(c, "id")
	if !ok {
		return
	}
	// Loops first, rows second. A supervisor still running for this account holds a
	// connection that keeps writing messages, mailboxes and status back, so deleting
	// the rows underneath a live runtime races it into re-creating them — or into
	// failing every write against an account that no longer exists.
	s.sync.StopAccount(id)
	if err := s.accounts.Delete(c.Request.Context(), id); err != nil {
		writeError(c, err)
		return
	}
	// Drop any in-memory OAuth access token so it cannot outlive the deleted row.
	if s.oauth != nil {
		s.oauth.DropAccountTokens(id)
	}
	c.Status(http.StatusNoContent)
}
func (s *Server) listMailboxes(c *gin.Context) {
	id, ok := idParam(c, "id")
	if !ok {
		return
	}
	items, err := s.repo.ListMailboxes(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(200, gin.H{"items": items})
}
