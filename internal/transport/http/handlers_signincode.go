package http

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"

	sessionservice "nexusmail/internal/service/session"
	"nexusmail/internal/service/signincode"

	"github.com/gin-gonic/gin"
)

// signInCodeOn reports whether signing in asks for a code. An error means nobody knows, and nothing may be let through on it.
func (s *Server) signInCodeOn(c *gin.Context) (bool, error) {
	if s.gateway.SignInCode == nil {
		return false, nil
	}
	status, err := s.gateway.SignInCode.Status(c.Request.Context())
	return status.Enabled, err
}

// passSignInCode is the second step of signing in. It has answered when it reports false.
func (s *Server) passSignInCode(c *gin.Context, code string) bool {
	on, err := s.signInCodeOn(c)
	if err != nil {
		slog.Error("read sign-in code", "request_id", c.GetString("request_id"), "error", err)
		fail(c, http.StatusServiceUnavailable, "sign_in_check_failed", "the sign-in code could not be checked; retry", nil)
		return false
	}
	if !on {
		return true
	}
	if code == "" {
		fail(c, http.StatusUnauthorized, "sign_in_code_required", "signing in needs a code of the authenticator app", nil)
		return false
	}
	return s.checkSignInCode(c, code, http.StatusUnauthorized)
}

// checkSignInCode takes a code, and answers wrong with this status when it is not right. Wrong ones of an address are held
// up as wrong API keys are; the service counts them for everybody together.
func (s *Server) checkSignInCode(c *gin.Context, code string, wrong int) bool {
	err := s.gateway.SignInCode.Check(c.Request.Context(), code)
	switch {
	case err == nil:
		return true
	case errors.Is(err, signincode.ErrTooManyCodes), errors.Is(err, signincode.ErrWrongCode) && !s.allowAttempt("sign-in-code:"+c.ClientIP(), loginRateLimit):
		slog.Warn("too many wrong sign-in codes", "request_id", c.GetString("request_id"))
		fail(c, http.StatusTooManyRequests, "rate_limited", "too many wrong codes", nil)
	case errors.Is(err, signincode.ErrWrongCode):
		fail(c, wrong, "sign_in_code_wrong", "the code is not right", nil)
	default:
		slog.Error("check sign-in code", "request_id", c.GetString("request_id"), "error", err)
		fail(c, http.StatusServiceUnavailable, "sign_in_check_failed", "the sign-in code could not be checked; retry", nil)
	}
	return false
}

// signInCodeEnabled lets only the web page's own session change how signing in works.
func (s *Server) signInCodeEnabled(c *gin.Context) bool {
	if s.gateway.SignInCode == nil {
		fail(c, http.StatusNotFound, "not_found", "sign-in codes are not enabled", nil)
		return false
	}
	return sessionOnly(c)
}

func sessionOnly(c *gin.Context) bool {
	if c.GetString("auth_method") != "session" {
		fail(c, http.StatusForbidden, "session_required", "only the signed-in web page can do this", nil)
		return false
	}
	return true
}

func (s *Server) getSignInCode(c *gin.Context) {
	if !s.signInCodeEnabled(c) {
		return
	}
	status, err := s.gateway.SignInCode.Status(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, status)
}

func (s *Server) beginSignInCode(c *gin.Context) {
	if !s.signInCodeEnabled(c) {
		return
	}
	host := "NexusMail"
	if at, err := url.Parse(s.cfg.PublicURL); err == nil && at.Host != "" {
		host = at.Host
	}
	setup, err := s.gateway.SignInCode.Begin(c.Request.Context(), host)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, setup)
}

type signInCodeJSON struct {
	Code string `json:"code"`
}

func (s *Server) enableSignInCode(c *gin.Context) {
	var input signInCodeJSON
	if !s.signInCodeEnabled(c) || !bindIntegrationJSON(c, &input) {
		return
	}
	token, err := c.Cookie(sessionservice.CookieName)
	if err != nil {
		fail(c, http.StatusUnauthorized, "unauthorized", "authentication required", nil)
		return
	}
	recovery, err := s.gateway.SignInCode.Enable(c.Request.Context(), input.Code, s.sessions.Key(token))
	switch {
	case errors.Is(err, signincode.ErrWrongCode):
		fail(c, http.StatusBadRequest, "sign_in_code_wrong", "the code is not right", nil)
	case errors.Is(err, signincode.ErrNoSetup):
		fail(c, http.StatusConflict, "sign_in_setup_expired", "begin again: no setup is waiting for a code", nil)
	case err != nil:
		writeError(c, err)
	default:
		slog.Info("sign-in code turned on", "request_id", c.GetString("request_id"))
		c.JSON(http.StatusOK, gin.H{"recovery_codes": recovery})
	}
}

func (s *Server) disableSignInCode(c *gin.Context) {
	var input signInCodeJSON
	if !s.signInCodeEnabled(c) || !bindIntegrationJSON(c, &input) {
		return
	}
	on, err := s.signInCodeOn(c)
	if err != nil {
		writeError(c, err)
		return
	}
	if on {
		// 400 and not 401: the session is good, and the page would take a 401 for its end.
		if !s.checkSignInCode(c, input.Code, http.StatusBadRequest) {
			return
		}
		if err := s.gateway.SignInCode.TurnOff(c.Request.Context()); err != nil {
			writeError(c, err)
			return
		}
		slog.Info("sign-in code turned off", "request_id", c.GetString("request_id"))
	}
	c.Status(http.StatusNoContent)
}
