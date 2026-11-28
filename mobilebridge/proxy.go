package mobilebridge

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/proxy"
)

// proxyConnectTimeout bounds reaching the proxy and having it open the tunnel. It is longer than a direct connect
// (tcpConnectTimeout): the proxy's own connection to an overseas mail server is part of it.
const proxyConnectTimeout = 20 * time.Second

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// mailProxy is the process-wide proxy every later mail connection goes through; nil connects directly.
var mailProxy struct {
	sync.RWMutex
	dial dialFunc
}

// SetMailProxy routes every later mail connection of this process through a proxy: IMAP, its IDLE companion, SMTP
// submission and the submission probe. An empty URL connects directly again. Connections already open keep the path
// they were opened on; the app restarts its long-lived ones after a change.
//
// The URL is socks5://, socks5h:// or http:// (HTTP CONNECT) with a host and port, and optionally a user name and
// password. SOCKS sends the mail server's name to the proxy, so the proxy resolves it and can route by domain.
// There is no fallback to a direct connection when the proxy fails: a proxy is set because the direct path does not
// work, or must not be used. The proxy URL and its credentials never appear in an error.
func SetMailProxy(rawURL string) error {
	dial, err := newProxyDialer(rawURL)
	if err != nil {
		return err
	}
	mailProxy.Lock()
	mailProxy.dial = dial
	mailProxy.Unlock()
	return nil
}

// ProbeMailProxy connects to host:port through the proxy in rawURL, without changing the process's proxy, and, when
// implicitTLS is set, completes a TLS handshake that verifies the server's certificate for host. Nothing is sent
// after it: no login, no mail. It returns how long that took, in milliseconds.
func ProbeMailProxy(rawURL string, host string, port int, implicitTLS bool, handle *CancelHandle) (int64, error) {
	if strings.TrimSpace(rawURL) == "" {
		return 0, newError(CodeInvalidArgument, "proxy is required")
	}
	if host == "" || port <= 0 || port > 65535 {
		return 0, newError(CodeInvalidArgument, "invalid server address")
	}
	dial, err := newProxyDialer(rawURL)
	if err != nil {
		return 0, err
	}
	base := context.Background()
	if handle != nil {
		base = handle.ctx
	}
	ctx, cancel := context.WithTimeout(base, proxyConnectTimeout+10*time.Second)
	defer cancel()
	started := time.Now()
	conn, err := dialThrough(ctx, dial, net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return 0, classify(err, ctx)
	}
	defer conn.Close()
	if implicitTLS {
		secure := tls.Client(conn, tlsConfigFor(host))
		if err := secure.HandshakeContext(ctx); err != nil {
			return 0, classify(err, ctx)
		}
	}
	return time.Since(started).Milliseconds(), nil
}

// mailDial opens a mail connection: through the configured proxy, or directly with directTimeout (zero leaves only
// the caller's context to bound it). With a relay route (SetMailRelayRoute) a server that this path cannot reach is
// tried again through the person's Mac.
func mailDial(ctx context.Context, address string, directTimeout time.Duration) (net.Conn, error) {
	if route := currentRelayRoute(); route != nil {
		return route.mailDial(ctx, address, directTimeout)
	}
	return primaryDial(ctx, address, directTimeout)
}

// primaryDial is the device's own path: the configured proxy, or a direct connection.
func primaryDial(ctx context.Context, address string, directTimeout time.Duration) (net.Conn, error) {
	mailProxy.RLock()
	dial := mailProxy.dial
	mailProxy.RUnlock()
	if dial == nil {
		return directDial(ctx, address, directTimeout)
	}
	return dialThrough(ctx, dial, address)
}

func mailProxied() bool {
	mailProxy.RLock()
	defer mailProxy.RUnlock()
	return mailProxy.dial != nil
}

func dialThrough(ctx context.Context, dial dialFunc, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, proxyConnectTimeout)
	defer cancel()
	conn, err := dial(ctx, "tcp", address)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return conn, nil
}

func newProxyDialer(rawURL string) (dialFunc, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, nil
	}
	invalid := newError(CodeInvalidArgument, "proxy must be a socks5://, socks5h:// or http:// URL with a host and port")
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, invalid
	}
	if port, err := strconv.Atoi(u.Port()); err != nil || port < 1 || port > 65535 {
		return nil, invalid
	}
	var user, password string
	if u.User != nil {
		user = u.User.Username()
		password, _ = u.User.Password()
		if user == "" || len(user) > 255 || len(password) > 255 {
			return nil, invalid
		}
	}
	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if user != "" {
			auth = &proxy.Auth{User: user, Password: password}
		}
		socks, err := proxy.SOCKS5("tcp", u.Host, auth, &net.Dialer{})
		if err != nil {
			return nil, invalid
		}
		dialer, ok := socks.(proxy.ContextDialer)
		if !ok {
			return nil, invalid
		}
		return func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, address)
			if err != nil {
				return nil, fmt.Errorf("mail proxy connection failed: %w", err)
			}
			return conn, nil
		}, nil
	case "http":
		proxyAddress := u.Host
		return func(ctx context.Context, network, address string) (net.Conn, error) {
			return dialHTTPConnect(ctx, proxyAddress, user, password, address)
		}, nil
	default:
		return nil, invalid
	}
}

// dialHTTPConnect opens a tunnel with HTTP CONNECT. Bytes the proxy sent after its response (a server that speaks
// first, as IMAP and SMTP do, can arrive in the same read) are kept for the caller.
func dialHTTPConnect(ctx context.Context, proxyAddress, user, password, target string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", proxyAddress)
	if err != nil {
		return nil, fmt.Errorf("mail proxy connection failed: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	// Closing the socket is what interrupts a blocked write or read when the caller cancels.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	fail := func(err error) (net.Conn, error) {
		stop()
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	request := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: target},
		Host:   target,
		Header: make(http.Header),
	}
	if user != "" {
		request.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+password)))
	}
	if err := request.Write(conn); err != nil {
		return fail(fmt.Errorf("mail proxy connection failed: %w", err))
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		return fail(fmt.Errorf("mail proxy connection failed: %w", err))
	}
	_ = response.Body.Close()
	switch {
	case response.StatusCode == http.StatusProxyAuthRequired:
		return fail(fmt.Errorf("mail proxy connection refused: proxy authentication required"))
	case response.StatusCode < 200 || response.StatusCode > 299:
		return fail(fmt.Errorf("mail proxy connection refused: status %d", response.StatusCode))
	}
	if !stop() {
		_ = conn.Close()
		return nil, ctx.Err()
	}
	_ = conn.SetDeadline(time.Time{})
	if reader.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: reader}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
