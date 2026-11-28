package mobilebridge

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"
)

// These tests cover the bridge's lifecycle guarantees: every command can be
// interrupted, Close does not wait behind a stalled command, the command
// timeout is actually enforced, and a dropped IDLE connection is reported to
// its waiter and can be rebuilt.

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	var bridgeErr *BridgeError
	if !errors.As(err, &bridgeErr) {
		t.Fatalf("error %v is not a BridgeError", err)
	}
	if bridgeErr.Code != code {
		t.Fatalf("code = %q (%v), want %q", bridgeErr.Code, err, code)
	}
}

// TestCloseInterruptsAnInFlightCommand covers a command waiting on a server
// that went quiet. Close used to queue behind the command's lock for the whole
// stall window, so a native "disconnect" did nothing for tens of seconds.
func TestCloseInterruptsAnInFlightCommand(t *testing.T) {
	server := startSilentIMAPServer(t)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 20,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	inFlight := make(chan error, 1)
	go func() {
		_, listErr := session.ListFoldersJSON()
		inFlight <- listErr
	}()
	time.Sleep(200 * time.Millisecond)

	started := time.Now()
	closed := make(chan error, 1)
	go func() { closed <- session.Close() }()
	select {
	case closeErr := <-closed:
		if closeErr != nil {
			t.Fatalf("Close returned %v", closeErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close is still blocked behind the in-flight command after 5s")
	}
	select {
	case listErr := <-inFlight:
		requireCode(t, listErr, CodeCanceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the in-flight command was not interrupted by Close")
	}
	t.Logf("Close released the session after %s", time.Since(started))
	if _, err := session.ListFoldersJSON(); err == nil {
		t.Fatal("a closed session accepted another command")
	}
}

// TestCommandTimeoutBoundsASilentServer covers the per-command deadline. It
// existed only as a context that nothing watched, so a command against a
// server that never answered ran until the stall guard gave up, and reported
// "protocol" rather than "timeout".
func TestCommandTimeoutBoundsASilentServer(t *testing.T) {
	previous := commandTimeout
	commandTimeout = 300 * time.Millisecond
	t.Cleanup(func() { commandTimeout = previous })

	server := startSilentIMAPServer(t)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 20,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = session.Close() }()

	started := time.Now()
	_, err = session.ListFoldersJSON()
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("a command against a silent server succeeded")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("the command took %s; the command timeout was not enforced", elapsed)
	}
	requireCode(t, err, CodeTimeout)
}

// TestDialHandleInterruptsAuthentication covers a server that completes TLS
// and then never greets. The handle only reached the TCP connect and the TLS
// handshake, so cancelling during authentication waited out the stall window.
func TestDialHandleInterruptsAuthentication(t *testing.T) {
	certificate := loopbackCertificate(t)
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{
		Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	trustLoopbackCertificate(t, certificate)
	handshaken := make(chan struct{}, 1)
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				if tlsConn, ok := conn.(*tls.Conn); ok && tlsConn.Handshake() == nil {
					handshaken <- struct{}{}
				}
				// Never send the IMAP greeting; hold the socket open until the test ends.
				_, _ = io.Copy(io.Discard, conn)
			}(conn)
		}
	}()
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected listener address %T", listener.Addr())
	}

	handle := NewCancelHandle()
	go func() {
		<-handshaken
		time.Sleep(200 * time.Millisecond)
		handle.Cancel()
	}()
	started := time.Now()
	_, err = Dial(&ConnectConfig{
		Host: "localhost", Port: address.Port, Username: "user", TLSMode: "implicit", StallSeconds: 20,
	}, "secret", handle)
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("Dial succeeded against a server that never greets")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("cancelled Dial took %s; the handle did not reach authentication", elapsed)
	}
	requireCode(t, err, CodeCanceled)
}

// connectionProxy forwards TCP connections to a target and can drop any of
// them, which is how a network path dying under the IDLE connection looks to
// the client.
type connectionProxy struct {
	port     int
	mu       sync.Mutex
	accepted []net.Conn
	arrived  chan struct{}
}

func startConnectionProxy(t *testing.T, target int) *connectionProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &connectionProxy{port: listener.Addr().(*net.TCPAddr).Port, arrived: make(chan struct{}, 16)}
	t.Cleanup(func() {
		_ = listener.Close()
		proxy.mu.Lock()
		defer proxy.mu.Unlock()
		for _, conn := range proxy.accepted {
			_ = conn.Close()
		}
	})
	go func() {
		for {
			client, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			upstream, dialErr := net.Dial("tcp", net.JoinHostPort("localhost", strconv.Itoa(target)))
			if dialErr != nil {
				_ = client.Close()
				continue
			}
			proxy.mu.Lock()
			proxy.accepted = append(proxy.accepted, client)
			proxy.mu.Unlock()
			go func() { _, _ = io.Copy(upstream, client); _ = upstream.Close() }()
			go func() { _, _ = io.Copy(client, upstream); _ = client.Close() }()
			proxy.arrived <- struct{}{}
		}
	}()
	return proxy
}

func (p *connectionProxy) waitForConnections(t *testing.T, count int) {
	t.Helper()
	for {
		p.mu.Lock()
		have := len(p.accepted)
		p.mu.Unlock()
		if have >= count {
			return
		}
		select {
		case <-p.arrived:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d connections arrived", have, count)
		}
	}
}

func (p *connectionProxy) drop(index int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.accepted[index].Close()
}

// TestDroppedIdleConnectionIsReportedAndCanBeRestarted covers the IDLE
// connection dying under a waiter. The watch used to exit silently and stay
// registered: WaitIdle timed out as if nothing had happened, WaitIdle(0) never
// returned, and StartIdle refused to build a replacement.
func TestDroppedIdleConnectionIsReportedAndCanBeRestarted(t *testing.T) {
	server := startStubIMAPServer(t)
	proxy := startConnectionProxy(t, server.port)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: proxy.port, Username: "user", TLSMode: "implicit", StallSeconds: 10,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = session.Close() }()
	if err := session.StartIdle("INBOX", nil); err != nil {
		t.Fatalf("StartIdle failed: %v", err)
	}
	proxy.waitForConnections(t, 2)
	time.Sleep(200 * time.Millisecond)
	proxy.drop(1) // the second connection is the IDLE one

	started := time.Now()
	changed, err := session.WaitIdle(5, nil)
	elapsed := time.Since(started)
	if err == nil {
		t.Fatalf("WaitIdle reported changed=%v with no error after the IDLE connection dropped", changed)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("the drop was reported after %s; the waiter was not woken", elapsed)
	}
	requireCode(t, err, CodeNetwork)

	// The dead watch no longer blocks a replacement.
	if err := session.StartIdle("INBOX", nil); err != nil {
		t.Fatalf("StartIdle after a drop failed: %v", err)
	}
	if err := session.StopIdle(); err != nil {
		t.Fatalf("StopIdle failed: %v", err)
	}
}

// TestCloseWakesAnIdleWaiter keeps the other teardown path honest: a waiter
// with no timeout must return when the session it belongs to is closed.
func TestCloseWakesAnIdleWaiter(t *testing.T) {
	server := startStubIMAPServer(t)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	if err := session.StartIdle("INBOX", nil); err != nil {
		_ = session.Close()
		t.Fatalf("StartIdle failed: %v", err)
	}
	waited := make(chan error, 1)
	go func() {
		_, waitErr := session.WaitIdle(0, nil)
		waited <- waitErr
	}()
	time.Sleep(200 * time.Millisecond)
	if err := session.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	select {
	case waitErr := <-waited:
		requireCode(t, waitErr, CodeCanceled)
	case <-time.After(5 * time.Second):
		t.Fatal("an indefinite WaitIdle did not return when the session closed")
	}
}

// TestQuietIdleOutlivesTheStallWindow covers a mailbox with no traffic. The
// command connection's stall window used to apply while IDLE waited, so a quiet
// watch was torn down after a few windows (every ~6 minutes on a device at the
// default 90s) and rebuilt with a fresh login.
func TestQuietIdleOutlivesTheStallWindow(t *testing.T) {
	server := startStubIMAPServer(t)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 1,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = session.Close() }()
	if err := session.StartIdle("INBOX", nil); err != nil {
		t.Fatalf("StartIdle failed: %v", err)
	}
	changed, err := session.WaitIdle(7, nil)
	if err != nil || changed {
		t.Fatalf("a quiet IDLE ended with changed=%v err=%v; silence must not count as a stall", changed, err)
	}
}
