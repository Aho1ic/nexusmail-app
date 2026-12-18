package mobilebridge

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"

	"nexusmail/internal/provider/auth"

	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Only the login exchange occupies a slot. Outlook command and IDLE sessions
// keep working while another mailbox signs in.
var outlookLogins struct {
	sync.Mutex
	busy    bool
	waiting []*outlookWaiter
}

type outlookWaiter struct {
	interactive bool
	ready       chan struct{}
}

func waitForOutlookLogin(ctx context.Context, interactive bool) error {
	q := &outlookLogins
	q.Lock()
	if !q.busy {
		q.busy = true
		q.Unlock()
		return nil
	}
	w := &outlookWaiter{interactive, make(chan struct{})}
	q.waiting = append(q.waiting, w)
	q.Unlock()
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		q.Lock()
		if i := slices.Index(q.waiting, w); i >= 0 {
			q.waiting = slices.Delete(q.waiting, i, i+1)
		} else {
			// Cancellation raced with a handoff to this waiter.
			nextOutlookLoginLocked()
		}
		q.Unlock()
		return ctx.Err()
	}
}

func finishOutlookLogin() {
	outlookLogins.Lock()
	nextOutlookLoginLocked()
	outlookLogins.Unlock()
}

func nextOutlookLoginLocked() {
	q := &outlookLogins
	if len(q.waiting) == 0 {
		q.busy = false
		return
	}
	i := slices.IndexFunc(q.waiting, func(w *outlookWaiter) bool { return w.interactive })
	if i < 0 {
		i = 0
	}
	next := q.waiting[i]
	q.waiting = slices.Delete(q.waiting, i, i+1)
	close(next.ready)
}

func (cfg ConnectConfig) outlookIMAP() bool {
	return cfg.usesOAuth() && strings.EqualFold(cfg.Host, "outlook.office365.com")
}

// Only fixed vocabulary and size ranges cross the bridge. A tagged response
// may quote both the address and the client's authentication payload.
type outlookLogin struct {
	summary      string
	fallback     string
	continuation bool
	fallbackUsed bool
}

// LoginSummary reports the IMAP login mode and result for this command connection.
func (s *Session) LoginSummary() string { return s.loginSummary }

func (l *outlookLogin) run(client *imapclient.Client, username, token string) error {
	caps := client.Caps()
	ir := caps.Has(imap.CapSASLIR)
	mode := "continuation"
	if ir && l.fallback == "" && !l.continuation {
		mode = "inline"
	} else if ir {
		// go-imap beta.8 consults this new client's pre-auth capability
		// set in Authenticate. Leave the initial response available for
		// the empty continuation. IMAP4rev2 also implies SASL-IR.
		// The client is exclusively owned here. Authentication replaces
		// pre-auth capabilities with the authenticated server's set.
		delete(caps, imap.CapSASLIR)
		delete(caps, imap.CapIMAP4rev2)
	}
	size := base64.StdEncoding.EncodedLen(len(username) + len(token) + len("user=\x01auth=Bearer \x01\x01"))
	bucket := "gt4k"
	switch {
	case size <= 1024:
		bucket = "le1k"
	case size <= 2048:
		bucket = "le2k"
	case size <= 4096:
		bucket = "le4k"
	}
	err := client.Authenticate(&auth.XOAUTH2{Username: username, AccessToken: token})
	kind, status := outlookResult(err)
	var reply *imap.Error
	errors.As(err, &reply)
	l.summary = fmt.Sprintf("mode=%s ir=%t size=%s status=%s kind=%s", mode, ir, bucket, status, kind)
	if l.fallback != "" {
		l.summary += " first=inline_" + l.fallback
	}
	if err == nil {
		return nil
	}
	// The next attempt gets a fresh session. One continuation retry is allowed
	// for a bad argument or mailbox refusal without a retry hint. A continued
	// attempt that is answered is final; classified token expiry and throttling
	// retain their existing handling.
	// Only an inline first attempt has a continuation to fall back to: a
	// server without SASL-IR was already answered in that form.
	if (kind == "bad_argument" || kind == "bad11" || (kind == "mailbox_not_connected" && !hasOutlookRetryHint(reply))) &&
		mode == "inline" {
		l.fallback, l.continuation = kind, true
		clearOutlookIR(client)
	}
	return &outlookLoginError{cause: err, fields: l.summary, kind: kind}
}

// clearOutlookIR applies only to the connection whose inline response failed.
// In beta.8, IMAP4rev2 implies SASL-IR; the retry must see neither on that
// failed connection or it could send the initial response again. The original
// capability map is not shared with the fresh retry connection.
func clearOutlookIR(client *imapclient.Client) {
	caps := client.Caps()
	delete(caps, imap.CapSASLIR)
	delete(caps, imap.CapIMAP4rev2)
}

type outlookLoginError struct {
	cause  error
	fields string
	kind   string
}

func (e *outlookLoginError) Error() string { return e.fields }
func (e *outlookLoginError) Unwrap() error { return e.cause }

var outlookRetrySeconds = regexp.MustCompile("(?i)\\bretry[ -]after[: ]+([0-9]{1,6})(?:\\s*(?:s|secs?|seconds?)\\b|[.,;]|$)")

func hasOutlookRetryHint(reply *imap.Error) bool {
	if reply == nil || reply.Type != imap.StatusResponseTypeNo {
		return false
	}
	return reply.Code == imap.ResponseCodeLimit || reply.Code == imap.ResponseCodeTooMany ||
		strings.Contains(strings.ToLower(reply.Text), "throttl") || strings.Contains(strings.ToLower(reply.Text), "too many connections") || outlookRetrySeconds.MatchString(reply.Text)
}

func outlookResult(err error) (string, string) {
	if err == nil {
		return "accepted", "ok"
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return "reset", "transport"
	}
	var reply *imap.Error
	if !errors.As(err, &reply) {
		return "interrupted", "transport"
	}
	text := strings.ToLower(strings.TrimSpace(reply.Text))
	if reply.Type == imap.StatusResponseTypeBad {
		switch {
		case text == "command argument error. 11":
			// Keep first=inline_bad11 below the diagnostics identifier length.
			return "bad11", "bad"
		case strings.HasPrefix(text, "command argument error") || reply.Code == imap.ResponseCodeParse:
			return "bad_argument", "bad"
		default:
			return "bad_command", "bad"
		}
	}
	if reply.Type != imap.StatusResponseTypeNo {
		return "interrupted", "bye"
	}
	switch {
	case reply.Code == imap.ResponseCodeExpired:
		return "expired", "no"
	case hasOutlookRetryHint(reply):
		if match := outlookRetrySeconds.FindStringSubmatch(text); match != nil {
			return "limited retry_after=" + match[1], "no"
		}
		return "limited", "no"
	case strings.Contains(text, "authenticated but not connected"):
		return "mailbox_not_connected", "no"
	case reply.Code == imap.ResponseCodeAuthenticationFailed || reply.Code == imap.ResponseCodeAuthorizationFailed || strings.Contains(text, "authenticate failed") || strings.Contains(text, "authentication failed"):
		return "auth_rejected", "no"
	default:
		return "refused", "no"
	}
}
