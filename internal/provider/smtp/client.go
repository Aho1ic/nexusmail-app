package smtp

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/mailcore/smtpclient"
)

// Preserve the server provider API while the protocol implementation is shared
// with the native client without pulling domain or storage into mobilebridge.
type Credential = smtpclient.Credential
type DeliveryError = smtpclient.DeliveryError

type Client struct{ client *smtpclient.Client }

type Option = smtpclient.Option

func WithDialContext(dial func(context.Context, string, string) (net.Conn, error)) Option {
	return smtpclient.WithDialContext(dial)
}

func New(timeout time.Duration, options ...Option) *Client {
	return &Client{client: smtpclient.New(timeout, options...)}
}
func NewWithRoots(timeout time.Duration, roots *x509.CertPool, options ...Option) *Client {
	return &Client{client: smtpclient.NewWithRoots(timeout, roots, options...)}
}

func (c *Client) Send(ctx context.Context, account domain.Account, credential Credential, envelopeFrom string, recipients []string, messageSize int64, message io.Reader) error {
	return c.client.Send(ctx, smtpclient.Config{
		Host: account.SMTPHost, Port: account.SMTPPort, TLSMode: account.SMTPTLSMode,
		Username: account.Username, AuthType: account.AuthType,
	}, credential, envelopeFrom, recipients, messageSize, message)
}
