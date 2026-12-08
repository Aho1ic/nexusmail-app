// Package mailnet builds the self-hosted mail transport. It does not change
// process-wide proxy settings or the transports used by hosted services.
package mailnet

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strconv"
	"time"

	"golang.org/x/net/proxy"
)

// NewDialer returns a TCP dial function. SOCKS resolves destination names at the
// proxy, so domain-based routing works without a TUN or local Google DNS access.
// The timeout covers both connecting to the proxy and negotiating its tunnel.
func NewDialer(rawURL string, timeout time.Duration) (func(context.Context, string, string) (net.Conn, error), error) {
	direct := &net.Dialer{Timeout: timeout}
	if rawURL == "" {
		return direct.DialContext, nil
	}
	invalid := errors.New("NEXUSMAIL_MAIL_PROXY_URL must be a socks5:// or socks5h:// host:port URL without path, query or fragment")
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "socks5" && u.Scheme != "socks5h") || u.Hostname() == "" || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, invalid
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return nil, invalid
	}
	var auth *proxy.Auth
	if u.User != nil {
		password, _ := u.User.Password()
		if len(u.User.Username()) == 0 || len(u.User.Username()) > 255 || len(password) > 255 {
			return nil, invalid
		}
		auth = &proxy.Auth{User: u.User.Username(), Password: password}
	}
	d, err := proxy.SOCKS5("tcp", u.Host, auth, direct)
	if err != nil {
		return nil, errors.New("cannot configure mail SOCKS5 proxy")
	}
	dialer := d.(proxy.ContextDialer)
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		conn, err := dialer.DialContext(ctx, network, address)
		if err != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return conn, err
	}, nil
}
