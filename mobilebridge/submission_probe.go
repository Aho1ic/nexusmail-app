package mobilebridge

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"

	"nexusmail/internal/mailcore/smtpclient"
)

// probeTimeout bounds the whole check: connect, TLS, EHLO, AUTH and QUIT.
const probeTimeout = 30 * time.Second

// ProbeSubmission logs in to the SMTP submission server and quits without sending anything. An account being added is
// checked with it, so wrong SMTP settings show up while the user is still on the form rather than at the first send.
//
// A failure says where and how it failed, in a message built only from fixed words and the server's status codes:
// "submission stage=<connect|starttls|hello|auth> kind=<kind>[ code=<n>][ enhanced=<x.y.z>]", plus the network
// error for a connection that never reached SMTP. The server's own text is never returned, since it may echo the
// credentials; it is read only to tell a mailbox whose SMTP login is switched off (smtp_disabled) from a refused one.
// Its bridge code stays what the app switches on: a refused login is auth_failed, a timeout timeout, and so on.
func ProbeSubmission(smtpConfig *ConnectConfig, secret string, handle *CancelHandle) error {
	if err := validateSubmissionConfig(smtpConfig, secret); err != nil {
		return err
	}
	roots, err := submissionRoots(smtpConfig.RootCAPEM)
	if err != nil {
		return err
	}
	base := context.Background()
	if handle != nil {
		base = handle.ctx
	}
	ctx, cancel := context.WithTimeout(base, probeTimeout)
	defer cancel()
	failure := probeSubmissionOnce(ctx, smtpConfig, secret, roots)
	if failure != nil && failure.stage == "auth" && smtpConfig.usesOAuth() && smtpConfig.TwoStepXOAUTH2 && ctx.Err() == nil &&
		smtpclient.TwoStepXOAUTH2Unsupported(failure.err) {
		// The same fallback as a real send (smtpclient.Client.Send): the response on the AUTH line, once more.
		oneStep := *smtpConfig
		oneStep.TwoStepXOAUTH2 = false
		failure = probeSubmissionOnce(ctx, &oneStep, secret, roots)
	}
	if failure != nil {
		return submissionFailed(failure.stage, failure.err, ctx)
	}
	return nil
}

// probeFailure is the stage one attempt failed at and its unclassified cause.
type probeFailure struct {
	stage string
	err   error
}

// probeSubmissionOnce is one connection's check; nil when the login went through.
func probeSubmissionOnce(ctx context.Context, smtpConfig *ConnectConfig, secret string, roots *x509.CertPool) *probeFailure {
	raw, err := mailDial(ctx, net.JoinHostPort(smtpConfig.Host, strconv.Itoa(smtpConfig.Port)), 0)
	if err != nil {
		return &probeFailure{"connect", err}
	}
	defer raw.Close()
	// Closing the socket is the only way to interrupt go-smtp mid-command, on cancellation and on the deadline alike.
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	_ = raw.SetDeadline(time.Now().Add(probeTimeout))

	tlsConfig := tlsConfigFor(smtpConfig.Host)
	if roots != nil {
		tlsConfig.RootCAs = roots
	}
	var wire net.Conn = raw
	if smtpConfig.TLSMode == "implicit" {
		secure := tls.Client(raw, tlsConfig)
		if err := secure.HandshakeContext(ctx); err != nil {
			return &probeFailure{"connect", err}
		}
		wire = secure
	}
	var client *gosmtp.Client
	if smtpConfig.TLSMode == "starttls" {
		// The greeting, the first EHLO and STARTTLS; the TLS handshake itself runs on the next command, the EHLO below.
		if client, err = gosmtp.NewClientStartTLS(wire, tlsConfig); err != nil {
			return &probeFailure{"starttls", err}
		}
	} else {
		client = gosmtp.NewClient(wire)
	}
	defer client.Close()
	// The EHLO that Auth would otherwise send itself, under the same name go-smtp uses ("localhost"), so a server
	// refusing it is not taken for a refused login.
	if err := client.Hello("localhost"); err != nil {
		return &probeFailure{"hello", err}
	}
	// The same mechanism choice as a real send (internal/mailcore/smtpclient), so a probe that passes means sending
	// will log in the same way.
	var auth sasl.Client
	if smtpConfig.usesOAuth() {
		auth = smtpclient.NewXOAUTH2ClientFor(smtpclient.Config{Username: smtpConfig.Username, XOAUTH2TwoStep: smtpConfig.TwoStepXOAUTH2}, secret)
	} else if !client.SupportsAuth("LOGIN") && client.SupportsAuth("PLAIN") {
		auth = sasl.NewPlainClient("", smtpConfig.Username, secret)
	} else {
		auth = sasl.NewLoginClient(smtpConfig.Username, secret)
	}
	if err := client.Auth(auth); err != nil {
		return &probeFailure{"auth", err}
	}
	_ = client.Quit()
	return nil
}

// submissionFailed describes a failed check at one stage; see ProbeSubmission for the message.
func submissionFailed(stage string, err error, ctx context.Context) error {
	kind, code, enhanced := submissionFailureKind(stage, err, ctx)
	message := "submission stage=" + stage + " kind=" + kind
	if code > 0 {
		message += " code=" + strconv.Itoa(code)
	}
	if enhanced != "" {
		message += " enhanced=" + enhanced
	}
	// A connection that failed below SMTP keeps the network error ("dial tcp …: i/o timeout"): the app reads the
	// route from it (a blocked port, a proxy's fake address). It never holds anything the server sent.
	var opErr *net.OpError
	if (kind == "network" || kind == "timeout") && errors.As(err, &opErr) {
		message += "; " + opErr.Error()
	}
	bridgeCode := CodeProtocol
	switch kind {
	case "cancelled":
		bridgeCode = CodeCanceled
	case "timeout":
		bridgeCode = CodeTimeout
	case "network", "tls", "temporary":
		bridgeCode = CodeNetwork
	case "auth_rejected", "smtp_disabled":
		bridgeCode = CodeAuthFailed
	}
	return newError(bridgeCode, message)
}

// submissionFailureKind classifies one failure by the server's status codes when it sent any, and by the transport
// error otherwise. The kinds:
//
//	cancelled, timeout, network, tls   the connection, before or under SMTP
//	temporary                          any 4xx: the server is busy or throttling, worth trying later
//	protocol                           a 5xx outside AUTH, or 500/501/502 to AUTH: the command was not accepted
//	mechanism                          504/534/538 to AUTH: the login method is not one the server takes here
//	auth_rejected                      535 (or another 5xx) to AUTH: the login was refused
//	smtp_disabled                      a refusal that says SMTP login is switched off for the mailbox
func submissionFailureKind(stage string, err error, ctx context.Context) (kind string, code int, enhanced string) {
	var refusal *gosmtp.SMTPError
	if errors.As(err, &refusal) && ctx.Err() == nil {
		code = refusal.Code
		if refusal.EnhancedCode != gosmtp.NoEnhancedCode && refusal.EnhancedCode != gosmtp.EnhancedCodeNotSet {
			enhanced = fmt.Sprintf("%d.%d.%d", refusal.EnhancedCode[0], refusal.EnhancedCode[1], refusal.EnhancedCode[2])
		}
		switch {
		case code >= 400 && code < 500:
			return "temporary", code, enhanced
		case stage != "auth" || code < 400:
			return "protocol", code, enhanced
		case code == 500 || code == 501 || code == 502:
			return "protocol", code, enhanced
		case code == 504 || code == 534 || code == 538:
			return "mechanism", code, enhanced
		case smtpLoginDisabled(refusal.Message):
			return "smtp_disabled", code, enhanced
		default:
			return "auth_rejected", code, enhanced
		}
	}
	var bridge *BridgeError
	if !errors.As(classify(err, ctx), &bridge) {
		return "protocol", 0, ""
	}
	switch bridge.Code {
	case CodeCanceled:
		return "cancelled", 0, ""
	case CodeTimeout:
		return "timeout", 0, ""
	case CodeNetwork:
		lowered := strings.ToLower(err.Error())
		for _, word := range []string{"tls", "x509", "certificate", "handshake", "unknown authority"} {
			if strings.Contains(lowered, word) {
				return "tls", 0, ""
			}
		}
		return "network", 0, ""
	}
	return "protocol", 0, ""
}

// smtpLoginDisabled reports whether a refusal says SMTP login is switched off for the mailbox, as Exchange Online
// words it ("535 5.7.139 Authentication unsuccessful, SmtpClientAuthentication is disabled for the Mailbox").
func smtpLoginDisabled(text string) bool {
	lowered := strings.ToLower(text)
	return strings.Contains(lowered, "smtpclientauthentication is disabled") ||
		(strings.Contains(lowered, "smtp auth") && strings.Contains(lowered, "disabled"))
}
