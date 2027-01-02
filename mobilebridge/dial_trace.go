package mobilebridge

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http/httptrace"
	"net/netip"
	"sync"
	"syscall"
	"time"
)

// dialTrace is how far a connection got, step by step: finding the server, reaching it, the encryption, the login. It is written down
// while the app connects anyway, so that asking why a mailbox receives nothing costs no login of its own.
//
// What goes out of it is only fixed words, the server's name as the person entered it, and times. Never the server's own text, which
// may repeat the login.
type dialTrace struct {
	mu    sync.Mutex
	host  string
	port  int
	path  string
	steps []dialStep
}

type dialStep struct {
	// lookup, connect, secure or login.
	Step string `json:"step"`
	OK   bool   `json:"ok"`
	// Nil where the time is not known.
	Ms *int64 `json:"ms,omitempty"`
	// Why it failed, one of the words of stepFailure.
	Why string `json:"why,omitempty"`
}

type dialTraceKey struct{}

// traceOf is nil where nobody asked for one, as for the second connection IDLE has. All methods take that.
func traceOf(ctx context.Context) *dialTrace {
	trace, _ := ctx.Value(dialTraceKey{}).(*dialTrace)
	return trace
}

// StepsJSON tells how far the dial made with this handle got: {"host","port","path","steps":[{"step","ok","ms","why"}]}. path is own,
// proxy or mac (through the person's Mac). Of two attempts it is the last one's.
func (h *CancelHandle) StepsJSON() string {
	if h == nil {
		return ""
	}
	trace := traceOf(h.ctx)
	if trace == nil {
		return ""
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	encoded, err := json.Marshal(struct {
		Host  string     `json:"host"`
		Port  int        `json:"port"`
		Path  string     `json:"path"`
		Steps []dialStep `json:"steps"`
	}{trace.host, trace.port, trace.path, append([]dialStep{}, trace.steps...)})
	if err != nil {
		return ""
	}
	return string(encoded)
}

// begin starts an attempt; what an earlier one noted goes.
func (t *dialTrace) begin(host string, port int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.host, t.port, t.path, t.steps = host, port, "own", nil
}

func (t *dialTrace) note(step string, took time.Duration, err error) {
	if t == nil {
		return
	}
	noted := dialStep{Step: step, OK: err == nil}
	if took >= 0 {
		ms := took.Milliseconds()
		noted.Ms = &ms
	}
	if err != nil {
		noted.Why = stepFailure(step, err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.steps = append(t.steps, noted)
}

// dial is mailDial with its two steps noted.
func (t *dialTrace) dial(ctx context.Context, address string, timeout time.Duration) (net.Conn, error) {
	if t == nil {
		return mailDial(ctx, address, timeout)
	}
	var mu sync.Mutex
	var asked time.Time
	var lookup time.Duration
	found, fake := false, false
	watched := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		DNSStart: func(info httptrace.DNSStartInfo) {
			mu.Lock()
			defer mu.Unlock()
			// Not the address of the relay on the person's Mac, which is dialled beside.
			if info.Host == t.host && asked.IsZero() {
				asked = time.Now()
			}
		},
		DNSDone: func(info httptrace.DNSDoneInfo) {
			mu.Lock()
			defer mu.Unlock()
			if asked.IsZero() || found || info.Err != nil || len(info.Addrs) == 0 {
				return
			}
			lookup, found = time.Since(asked), true
			fake = isFakeAddress(info.Addrs[0].IP)
		},
	})
	started := time.Now()
	conn, err := mailDial(watched, address, timeout)
	took := time.Since(started)
	mu.Lock()
	defer mu.Unlock()
	path := "own"
	if mailProxied() {
		// The proxy finds the server, not this device.
		path = "proxy"
	} else if _, relayed := conn.(*relayTunnelConn); relayed {
		path = "mac"
	}
	t.mu.Lock()
	t.path = path
	t.mu.Unlock()
	var dns *net.DNSError
	switch {
	case path != "own":
	case err != nil && errors.As(err, &dns) && !found:
		t.note("lookup", took, err)
		return conn, err
	case found:
		t.note("lookup", lookup, nil)
		took = max(0, took-lookup)
	}
	if err != nil && fake && path == "own" {
		err = &fakeAddressError{err}
	}
	if err != nil && path == "proxy" {
		t.note("connect", took, &proxyPathError{err})
	} else {
		t.note("connect", took, err)
	}
	var made *fakeAddressError
	if errors.As(err, &made) {
		return conn, made.err
	}
	return conn, err
}

// fakeAddressError marks a server that a proxy app on this device answered for with an address of its own (198.18.0.0/15): the name is
// "found" at once, and then nothing is there.
type fakeAddressError struct{ err error }

func (e *fakeAddressError) Error() string { return e.err.Error() }
func (e *fakeAddressError) Unwrap() error { return e.err }

type proxyPathError struct{ err error }

func (e *proxyPathError) Error() string { return e.err.Error() }
func (e *proxyPathError) Unwrap() error { return e.err }

var fakeAddresses = netip.MustParsePrefix("198.18.0.0/15")

func isFakeAddress(ip net.IP) bool {
	address, ok := netip.AddrFromSlice(ip)
	return ok && fakeAddresses.Contains(address.Unmap())
}

// stepFailure is one fixed word for why a step failed.
func stepFailure(step string, err error) string {
	var bridge *BridgeError
	if step == "login" {
		if !errors.As(err, &bridge) {
			_ = errors.As(classify(err, nil), &bridge)
		}
		if bridge != nil {
			switch bridge.Code {
			case CodeAuthFailed:
				return "auth_failed"
			case CodeTimeout:
				return "timeout"
			case CodeNetwork:
				return "busy"
			}
		}
		return "other"
	}
	var fake *fakeAddressError
	var viaProxy *proxyPathError
	var dns *net.DNSError
	var hostname x509.HostnameError
	var authority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var record tls.RecordHeaderError
	var network net.Error
	switch {
	case errors.As(err, &fake):
		return "fake_address"
	case errors.As(err, &viaProxy):
		return "proxy"
	case errors.As(err, &dns) && dns.IsNotFound:
		return "not_found"
	case errors.As(err, &hostname):
		return "cert_name"
	case errors.As(err, &authority):
		return "cert_untrusted"
	case errors.As(err, &invalid):
		if invalid.Reason == x509.Expired {
			return "cert_expired"
		}
		return "cert_untrusted"
	case errors.As(err, &record):
		return "not_tls"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETDOWN):
		return "no_route"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return "timeout"
	case step == "lookup":
		return "not_found"
	}
	return "other"
}
