package mobilebridge

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/mail"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-sasl"

	"nexusmail/internal/mailcore/mailtls"
)

// tlsConfigFor builds the client TLS configuration for one host. Verification
// is never disabled: a bridge that skips certificate checks would let the
// native client connect to an impersonated provider.
//
// It is a variable rather than a plain function so the resource test can trust
// its loopback CA without adding a user-visible "accept any certificate" knob.
// Trusting a private CA is a product decision the spec defers to an explicit,
// user-verified flow; the prototype must not expose it as a convenience flag.
var tlsConfigFor = func(host string) *tls.Config {
	return mailtls.ClientConfig(host, nil)
}

func tlsClient(conn net.Conn, config *tls.Config) *tls.Conn {
	return tls.Client(conn, config)
}

func plainAuth(username, password string) sasl.Client {
	return sasl.NewPlainClient("", username, password)
}

// appendRootCA adds one PEM certificate to a trust pool, copying the pool
// rather than mutating a shared one: tlsConfigFor returns a fresh config per
// call today, but a future cache there would otherwise leak one account's
// private CA into every other account's verification.
func appendRootCA(base *x509.CertPool, pemText string) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if base != nil {
		pool = base.Clone()
	}
	if !pool.AppendCertsFromPEM([]byte(pemText)) {
		return nil, newError(CodeInvalidArgument, "root CA PEM contains no usable certificate")
	}
	return pool, nil
}

// stallGuard fails a connection that stops delivering bytes while the caller is
// waiting on it, and lets a cancel handle force the same failure immediately.
//
// Two problems are solved by the same wrapper:
//
//  1. go-imap arms a read deadline only after a response starts arriving and
//     clears it afterwards, and a command's Wait has no timeout of its own. A
//     provider that accepts a command and then goes silent — throttled, or a
//     socket a NAT dropped without an RST — would block the native call forever.
//     Bounding silence rather than total duration keeps a legitimately long
//     fetch working: a live transfer keeps making progress.
//
//  2. imapclient has no context support at all, so cancelling a handle cannot
//     reach the socket through the API. Without this, Cancel only relabelled the
//     error after the stall window expired (measured: a cancelled Probe still
//     took 20s), which on iOS means the user's cancel button does nothing until
//     the timeout. Watch forces the pending read to fail the moment the handle
//     is cancelled, so the call returns promptly and Close can release the
//     socket.
type stallGuard struct {
	net.Conn
	window atomic.Int64
	// cancelled is sticky: once the handle fires, every later read fails
	// immediately. A one-shot forced deadline was not enough, because go-imap
	// retries the read and Read re-arms the deadline, which silently cancelled
	// the cancellation.
	cancelled atomic.Bool
	// stopWatch releases the watcher; nil when no handle was supplied.
	stopWatch func()
}

func newStallGuard(conn net.Conn, window time.Duration) *stallGuard {
	guard := &stallGuard{Conn: conn}
	guard.window.Store(int64(window))
	return guard
}

func (g *stallGuard) setWindow(window time.Duration) { g.window.Store(int64(window)) }

// watch makes cancellation interrupt an in-flight operation. context.AfterFunc
// runs the callback in its own goroutine, so this does not block the caller and
// does not need the read loop to cooperate.
func (g *stallGuard) watch(ctx context.Context) {
	if ctx == nil {
		return
	}
	stop := context.AfterFunc(ctx, func() {
		// The flag stops subsequent reads from re-arming; the expired deadline
		// unblocks the read that is in flight right now.
		g.cancelled.Store(true)
		_ = g.Conn.SetReadDeadline(time.Now())
		_ = g.Conn.SetWriteDeadline(time.Now())
	})
	g.stopWatch = func() { stop() }
}

func (g *stallGuard) releaseWatch() {
	if g.stopWatch != nil {
		g.stopWatch()
		g.stopWatch = nil
	}
}

func (g *stallGuard) Read(payload []byte) (int, error) {
	if g.cancelled.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	// Re-armed per read, so any byte of progress buys another full window. Set
	// after go-imap's own deadline calls, so this is the one that applies.
	_ = g.Conn.SetReadDeadline(time.Now().Add(time.Duration(g.window.Load())))
	return g.Conn.Read(payload)
}

func (g *stallGuard) Write(payload []byte) (int, error) {
	if g.cancelled.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	_ = g.Conn.SetWriteDeadline(time.Now().Add(time.Duration(g.window.Load())))
	n, err := g.Conn.Write(payload)
	if n > 0 && !g.cancelled.Load() {
		// A server says nothing while it takes a large mail in, and the read that waits beside it is not a silence of the line.
		_ = g.Conn.SetReadDeadline(time.Now().Add(time.Duration(g.window.Load())))
	}
	return n, err
}

// loginRefusals are the words, in lower case, that a refused name or password comes in from servers that send no
// response code with it, as most Chinese providers do: "LOGIN Login error or password error" (NetEase), "Login fail.
// Account is abnormal, service is not open, password is incorrect…" (QQ), "LOGIN failed." and "AUTHENTICATE failed."
// (Exchange), "Invalid user name or password." The self-hosted server keeps its list in internal/provider/imap/errors.go.
//
// NetEase's "Unsafe Login" is none of them: it answers SELECT, after the password was accepted.
var loginRefusals = []string{
	"authentication failed", "authentication failure", "authenticate failed", "authenticationfailed",
	"authorizationfailed", "auth failed", "auth=failed",
	"login fail", "login error", "login denied", "invalid login", "invalid credentials",
	"invalid password", "incorrect password", "wrong password", "password error", "or password",
	"application-specific password required",
}

// classify maps a transport error onto the stable bridge code the client
// switches on. Cancellation and deadline are checked first because a cancelled
// operation surfaces as a generic network error otherwise.
func classify(err error, ctx context.Context) error {
	if err == nil {
		return nil
	}
	switch {
	case ctx != nil && ctx.Err() == context.Canceled:
		return newError(CodeCanceled, "operation cancelled")
	case ctx != nil && ctx.Err() == context.DeadlineExceeded:
		return newError(CodeTimeout, "operation timed out")
	case errors.Is(err, context.Canceled):
		return newError(CodeCanceled, "operation cancelled")
	case errors.Is(err, context.DeadlineExceeded):
		return newError(CodeTimeout, "operation timed out")
	}
	var outlook *outlookLoginError
	if errors.As(err, &outlook) {
		code := CodeProtocol
		switch outlook.kind {
		case "auth_rejected", "expired":
			code = CodeAuthFailed
		case "interrupted", "reset":
			code = CodeNetwork
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				code = CodeTimeout
			}
		}
		return newError(code, outlook.fields)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return newError(CodeTimeout, err.Error())
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return newError(CodeNetwork, "connection closed unexpectedly")
	}
	message := err.Error()
	// The server's response code says more than its text, which providers phrase as they like: QQ answers a busy
	// server and a wrong password with the same "Login fail" sentence. RFC 5530 marks the temporary cases, and a
	// refusal it marks as temporary is not a reason to tell the user their password is wrong.
	var imapErr *goimap.Error
	if errors.As(err, &imapErr) {
		switch imapErr.Code {
		case goimap.ResponseCodeUnavailable, goimap.ResponseCodeInUse, goimap.ResponseCodeLimit, goimap.ResponseCodeServerBug:
			return newError(CodeNetwork, message)
		case goimap.ResponseCodeAuthenticationFailed, goimap.ResponseCodeAuthorizationFailed, goimap.ResponseCodeExpired:
			return newError(CodeAuthFailed, message)
		}
	}
	lowered := strings.ToLower(message)
	// TLS is checked BEFORE auth on purpose: "certificate signed by unknown
	// authority" contains "authority", so a bare "auth" match would tell the
	// user their password is wrong while the connection may be intercepted.
	// The bare "auth" substring is gone for the same reason. So is the mail
	// proxy: "username/password authentication failed" is then the proxy's
	// password, not the mailbox's.
	switch {
	case strings.Contains(lowered, "tls"),
		strings.Contains(lowered, "certificate"),
		strings.Contains(lowered, "x509"),
		strings.Contains(lowered, "unknown authority"),
		strings.Contains(lowered, "handshake"),
		strings.HasPrefix(lowered, "mail proxy connection"):
		return newError(CodeNetwork, message)
	case slices.ContainsFunc(loginRefusals, func(words string) bool { return strings.Contains(lowered, words) }):
		return newError(CodeAuthFailed, message)
	case strings.Contains(lowered, "connection"),
		strings.Contains(lowered, "network"),
		strings.Contains(lowered, "dial"),
		strings.Contains(lowered, "no route"),
		strings.Contains(lowered, "reset"):
		return newError(CodeNetwork, message)
	}
	return newError(CodeProtocol, message)
}

// mailAddress is the address type mail.Parsed uses; the alias keeps the bridge
// signature readable without importing net/mail at every call site.
type mailAddress = mail.Address
