package mobilebridge

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"
)

// The Gmail API send is the fallback for a Gmail account signed in with Google whose SMTP connection never
// opened (a proxy or network that blocks 465 and 587 but passes 443). It goes straight from the device to Google
// over the same mail dialer as IMAP and SMTP, so it follows the app's mail proxy and never reaches NexusMail's
// servers. See .agents/notes/implemented/feature/2026-12-12-gmail-api-send-fallback.md.
var (
	// gmailSendURL takes the raw message as a media upload, so the MIME bytes are sent as they are, not re-encoded.
	gmailSendURL = "https://gmail.googleapis.com/upload/gmail/v1/users/me/messages/send?uploadType=media"
	// gmailSMTPHosts are the SMTP servers whose OAuth token is a Google token; any other host never falls back,
	// so another provider's token is never sent to Google.
	gmailSMTPHosts = map[string]bool{"smtp.gmail.com": true}
	// gmailAPIRoots replaces the system roots in tests only.
	gmailAPIRoots *x509.CertPool
)

const (
	gmailAPIConnectTimeout = 30 * time.Second
	// gmailAPIResponseTimeout bounds the wait for Google's answer once the whole message is written.
	gmailAPIResponseTimeout  = 2 * time.Minute
	maxGmailAPIResponseBytes = 64 << 10

	viaGmailAPI = "gmail-api"
)

// gmailFallbackAllowed reports whether a submission may go through the Gmail API when SMTP cannot connect: the
// app asked for it, the account signs in with OAuth, and the SMTP server is Google's.
func gmailFallbackAllowed(requested bool, config *ConnectConfig) bool {
	return requested && config.usesOAuth() && gmailSMTPHosts[strings.ToLower(config.Host)]
}

// sendViaGmailAPI posts one composed message to users.messages.send and classifies the answer so that a message
// is never sent twice: only a request Google cannot have acted on is retryable.
//
//   - not connected, or the request was not completely written: retryable, stage gmail-api-connect
//     (an incomplete body never forms a request Google would process, like SMTP's data-write);
//   - written, then no answer: unknown;
//   - 2xx: sent;
//   - 429, or 403 for a rate limit: retryable;
//   - 5xx: unknown, since Google may already have processed it;
//   - any other status: permanent.
//
// The response body is read only for a 403's reason and never reaches an error or a log.
func sendViaGmailAPI(ctx context.Context, accessToken string, message []byte) submissionResult {
	result := submissionResult{Via: viaGmailAPI, Stage: "gmail-api"}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			return mailDial(ctx, address, gmailAPIConnectTimeout)
		},
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: gmailAPIRoots},
		TLSHandshakeTimeout:   gmailAPIConnectTimeout,
		ResponseHeaderTimeout: gmailAPIResponseTimeout,
		ForceAttemptHTTP2:     true,
		DisableKeepAlives:     true,
	}
	defer transport.CloseIdleConnections()
	var written atomic.Bool
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			written.Store(true)
		}
	}}
	request, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost, gmailSendURL, bytes.NewReader(message))
	if err != nil {
		result.Outcome, result.Stage = "retryable", "gmail-api-connect"
		return result
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)
	request.Header.Set("Content-Type", "message/rfc822")
	// One attempt only: a client that retried a written request on its own could deliver the message twice.
	request.GetBody = nil
	response, err := (&http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}).Do(request)
	if err != nil {
		if written.Load() {
			result.Outcome = "unknown"
		} else {
			result.Outcome, result.Stage = "retryable", "gmail-api-connect"
		}
		return result
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, maxGmailAPIResponseBytes))
	status := response.StatusCode
	switch {
	case status >= 200 && status < 300:
		return submissionResult{Outcome: "sent", Via: viaGmailAPI}
	case status == http.StatusTooManyRequests || (status == http.StatusForbidden && gmailRateLimited(body)):
		result.Outcome = "retryable"
	case status >= 500:
		result.Outcome = "unknown"
	default:
		result.Outcome = "permanent"
	}
	result.SMTPCode = status
	return result
}

// gmailRateLimited reads a Google API error's reasons: a 403 for a per-user or per-project rate is temporary.
func gmailRateLimited(body []byte) bool {
	var answer struct {
		Error struct {
			Errors []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return false
	}
	for _, item := range answer.Error.Errors {
		if item.Reason == "rateLimitExceeded" || item.Reason == "userRateLimitExceeded" {
			return true
		}
	}
	return false
}
