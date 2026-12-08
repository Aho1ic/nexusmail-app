// Package smtpclient implements SMTP without depending on server-side account,
// service or persistence types. It is shared by the server provider and mobilebridge.
package smtpclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"
)

type Config struct {
	Host, Username, TLSMode, AuthType string
	Port                              int
}

type Credential struct {
	Password, AccessToken string
}

// DeliveryError carries only stable delivery metadata in its printable form.
// Servers may echo credentials or message data in a rejection, so the original
// cause is available to errors.Is/As but is never interpolated into Error().
type DeliveryError struct {
	Stage              string
	Code               int
	Temporary, Unknown bool
	Err                error
}

func (e *DeliveryError) Error() string {
	return fmt.Sprintf("SMTP %s: delivery failed (code %d)", e.Stage, e.Code)
}
func (e *DeliveryError) Unwrap() error { return e.Err }

type Client struct {
	timeout     time.Duration
	roots       *x509.CertPool
	dialContext func(context.Context, string, string) (net.Conn, error)
}

type Option func(*Client)

// WithDialContext replaces TCP establishment without changing TLS, SMTP phases
// or the classification of ambiguous deliveries.
func WithDialContext(dial func(context.Context, string, string) (net.Conn, error)) Option {
	return func(c *Client) { c.dialContext = dial }
}

func New(timeout time.Duration, options ...Option) *Client {
	return NewWithRoots(timeout, nil, options...)
}

func NewWithRoots(timeout time.Duration, roots *x509.CertPool, options ...Option) *Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	c := &Client{timeout: min(timeout, 2*time.Minute), roots: roots}
	for _, option := range options {
		option(c)
	}
	return c
}

const dataStallWindow = 60 * time.Second
const commitTimeoutFactor = 4

func (c *Client) Send(ctx context.Context, config Config, credential Credential, envelopeFrom string, recipients []string, messageSize int64, message io.Reader) error {
	address := net.JoinHostPort(config.Host, fmt.Sprintf("%d", config.Port))
	dial := c.dialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: c.timeout}).DialContext
	}
	dialCtx, cancel := context.WithTimeout(ctx, c.timeout)
	conn, err := dial(dialCtx, "tcp", address)
	cancel()
	if err != nil {
		return classify("connect", err, false)
	}
	defer conn.Close()
	// Closing the actual socket, rather than setting a deadline that a protocol
	// library can reset, reaches TLS, greeting, AUTH, DATA and QUIT alike.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	bounded := &phaseConn{Conn: conn}
	phase := func(window time.Duration) {
		deadline := time.Now().Add(window)
		if until, ok := ctx.Deadline(); ok && until.Before(deadline) {
			deadline = until
		}
		bounded.mu.Lock()
		bounded.deadline = deadline
		_ = bounded.Conn.SetDeadline(deadline)
		bounded.mu.Unlock()
	}
	phase(c.timeout)
	tlsConfig := &tls.Config{ServerName: config.Host, MinVersion: tls.VersionTLS12, RootCAs: c.roots}
	var wire net.Conn = bounded
	if config.TLSMode == "implicit" {
		secure := tls.Client(bounded, tlsConfig)
		if err := secure.HandshakeContext(ctx); err != nil {
			return classify("connect", err, false)
		}
		wire = secure
	}
	var client *gosmtp.Client
	if config.TLSMode == "starttls" {
		client, err = gosmtp.NewClientStartTLS(wire, tlsConfig)
		if err != nil {
			return classify("starttls", err, false)
		}
	} else {
		client = gosmtp.NewClient(wire)
	}
	client.CommandTimeout = c.timeout
	client.SubmissionTimeout = c.timeout * commitTimeoutFactor
	defer client.Close()
	var auth sasl.Client
	phase(c.timeout)
	if config.AuthType == "oauth2" {
		auth = NewXOAUTH2Client(config.Username, credential.AccessToken)
	} else if !client.SupportsAuth("LOGIN") && (config.TLSMode == "implicit" || config.TLSMode == "starttls") && client.SupportsAuth("PLAIN") {
		auth = sasl.NewPlainClient("", config.Username, credential.Password)
	} else {
		auth = sasl.NewLoginClient(config.Username, credential.Password)
	}
	phase(c.timeout)
	if err := client.Auth(auth); err != nil {
		return classify("auth", err, false)
	}
	var options *gosmtp.MailOptions
	if maximum, ok := client.MaxMessageSize(); ok {
		if messageSize > int64(maximum) {
			return &DeliveryError{Stage: "size", Code: 552}
		}
		options = &gosmtp.MailOptions{Size: messageSize}
	}
	phase(c.timeout)
	if err := client.Mail(envelopeFrom, options); err != nil {
		return classify("mail-from", err, false)
	}
	for _, recipient := range recipients {
		phase(c.timeout)
		if err := client.Rcpt(recipient, nil); err != nil {
			return classify("rcpt-to", err, false)
		}
	}
	phase(c.timeout)
	writer, err := client.Data()
	if err != nil {
		return classify("data", err, false)
	}
	if _, err := io.Copy(writer, &progressReader{source: message, phase: phase}); err != nil {
		// Never close a partial DATA writer: Close sends the terminating dot and
		// could cause the server to accept a truncated message.
		_ = conn.Close()
		// The terminating dot was never sent, so the server has no complete message to accept (RFC 5321 4.1.1.4) and
		// sending again cannot deliver it twice. Only a lost answer to the dot itself is unknown (2026-12-01 R26).
		return &DeliveryError{Stage: "data-write", Temporary: true, Err: err}
	}
	phase(c.timeout * commitTimeoutFactor)
	if err := writer.Close(); err != nil {
		return classify("data-commit", err, true)
	}
	// The final 250 is the commit point. Neither cancellation nor QUIT failure
	// after it can change success into a result that callers might retry.
	phase(c.timeout)
	_ = client.Quit()
	return nil
}

// Protocol clients set and clear deadlines internally. Clamp their changes to
// the current phase so STARTTLS's default five-minute timeout cannot erase the
// caller's shorter bound (or its context deadline).
type phaseConn struct {
	net.Conn
	mu       sync.Mutex
	deadline time.Time
}

func (c *phaseConn) SetDeadline(deadline time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if deadline.IsZero() || (!c.deadline.IsZero() && c.deadline.Before(deadline)) {
		deadline = c.deadline
	}
	return c.Conn.SetDeadline(deadline)
}

type progressReader struct {
	source io.Reader
	conn   net.Conn
	window time.Duration
	phase  func(time.Duration)
}

func (r *progressReader) Read(p []byte) (int, error) {
	if r.phase != nil {
		r.phase(dataStallWindow)
	} else {
		_ = r.conn.SetDeadline(time.Now().Add(r.window))
	}
	return r.source.Read(p)
}

func classify(stage string, err error, ambiguous bool) error {
	result := &DeliveryError{Stage: stage, Err: err, Unknown: ambiguous}
	var smtpErr *gosmtp.SMTPError
	if errors.As(err, &smtpErr) {
		result.Code = smtpErr.Code
		result.Temporary = smtpErr.Code >= 400 && smtpErr.Code < 500
		result.Unknown = false
	} else {
		result.Temporary = !ambiguous
	}
	return result
}

type xoauth2Client struct {
	username, token string
	challenged      bool
}

// NewXOAUTH2Client returns the RFC 7628-compatible bearer SASL exchange. A
// challenge is acknowledged without retaining the server-supplied payload.
func NewXOAUTH2Client(username, token string) sasl.Client {
	return &xoauth2Client{username: username, token: token}
}

func (c *xoauth2Client) Start() (string, []byte, error) {
	if c.username == "" || c.token == "" {
		return "", nil, errors.New("XOAUTH2 credentials are empty")
	}
	return "XOAUTH2", []byte(fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", c.username, c.token)), nil
}

func (c *xoauth2Client) Next([]byte) ([]byte, error) {
	if c.challenged {
		return nil, errors.New("unexpected repeated XOAUTH2 challenge")
	}
	c.challenged = true
	return []byte{}, nil
}
