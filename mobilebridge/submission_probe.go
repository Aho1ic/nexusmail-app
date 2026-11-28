package mobilebridge

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strconv"
	"time"

	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"

	"nexusmail/internal/mailcore/smtpclient"
)

// probeTimeout bounds the whole check: connect, TLS, EHLO, AUTH and QUIT.
const probeTimeout = 30 * time.Second

// ProbeSubmission logs in to the SMTP submission server and quits without sending anything. An account whose
// servers were discovered or typed in is checked with it before it is saved, so wrong SMTP settings show up while the
// user is still on the form rather than at the first send. A refused login is auth_failed; the server's own text is
// never returned, since it may echo the credentials.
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

	raw, err := mailDial(ctx, net.JoinHostPort(smtpConfig.Host, strconv.Itoa(smtpConfig.Port)), 0)
	if err != nil {
		return classify(err, ctx)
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
			return classify(err, ctx)
		}
		wire = secure
	}
	var client *gosmtp.Client
	if smtpConfig.TLSMode == "starttls" {
		if client, err = gosmtp.NewClientStartTLS(wire, tlsConfig); err != nil {
			return classify(err, ctx)
		}
	} else {
		client = gosmtp.NewClient(wire)
	}
	defer client.Close()
	// The same mechanism choice as a real send (internal/mailcore/smtpclient), so a probe that passes means sending
	// will log in the same way.
	var auth sasl.Client
	if smtpConfig.usesOAuth() {
		auth = smtpclient.NewXOAUTH2Client(smtpConfig.Username, secret)
	} else if !client.SupportsAuth("LOGIN") && client.SupportsAuth("PLAIN") {
		auth = sasl.NewPlainClient("", smtpConfig.Username, secret)
	} else {
		auth = sasl.NewLoginClient(smtpConfig.Username, secret)
	}
	if err := client.Auth(auth); err != nil {
		var refusal *gosmtp.SMTPError
		if errors.As(err, &refusal) && refusal.Code >= 500 {
			return newError(CodeAuthFailed, "the submission server refused the login")
		}
		return classify(err, ctx)
	}
	_ = client.Quit()
	return nil
}
