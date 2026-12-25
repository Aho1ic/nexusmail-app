package mobilebridge

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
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

// startSilenceCuttingPath forwards connections to target and closes one that carried nothing for limit, as proxies do.
func startSilenceCuttingPath(t *testing.T, target int, limit time.Duration) int {
	t.Helper()
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			client, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			server, dialErr := net.Dial("tcp", net.JoinHostPort("localhost", strconv.Itoa(target)))
			if dialErr != nil {
				_ = client.Close()
				continue
			}
			cut := time.AfterFunc(limit, func() { _ = client.Close(); _ = server.Close() })
			forward := func(to, from net.Conn) {
				buffer := make([]byte, 32<<10)
				for {
					n, readErr := from.Read(buffer)
					cut.Reset(limit)
					if _, writeErr := to.Write(buffer[:n]); readErr != nil || writeErr != nil {
						_ = to.Close()
						return
					}
				}
			}
			go forward(server, client)
			go forward(client, server)
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

// A watch says nothing for minutes, and a proxy on the way closes a connection that carries nothing for a while. IDLE
// is re-issued before that. That exchange is not a change: whoever waits is not woken for it.
func TestIdleIsRenewedBeforeThePathCutsIt(t *testing.T) {
	previous := idleRestart
	idleRestart = 300 * time.Millisecond
	t.Cleanup(func() { idleRestart = previous })

	server := startStubIMAPServer(t)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: startSilenceCuttingPath(t, server.port, 600*time.Millisecond), Username: "user", TLSMode: "implicit",
	}, "secret", nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = session.Close() }()
	if err := session.StartIdle("INBOX", nil); err != nil {
		t.Fatalf("StartIdle failed: %v", err)
	}
	changed, err := session.WaitIdle(3, nil)
	if err != nil || changed {
		t.Fatalf("after ten renewals: changed=%v err=%v, want a live and quiet watch", changed, err)
	}
	// Mail is still announced under a later IDLE.
	if err := seedMessage(server.user); err != nil {
		t.Fatal(err)
	}
	if changed, err := session.WaitIdle(5, nil); err != nil || !changed {
		t.Fatalf("new mail after the renewals: changed=%v err=%v", changed, err)
	}
}

// The shipped values: every renewal falls inside the 300 seconds after which proxies commonly close a silent path.
func TestIdleRenewalStaysInsideFiveMinutes(t *testing.T) {
	for range 1000 {
		if wait := idleRestart - idleJitter(idleRestart); wait > 4*time.Minute || wait < 3*time.Minute {
			t.Fatalf("renewed after %v", wait)
		}
	}
}

// idleRefusingFixture accepts the first login and answers every later one with reply.
func idleRefusingFixture(t *testing.T, reply func(attempt int) (goimap.StatusResponseType, goimap.ResponseCode, string)) (*Session, *exchangeFixture) {
	t.Helper()
	cfg, fixture := startOutlookTransfer(t, wireAccepted)
	fixture.answer(func(attempt int, _ bool) (goimap.StatusResponseType, goimap.ResponseCode, string) {
		if attempt == 1 {
			return goimap.StatusResponseTypeOK, "", ""
		}
		return reply(attempt)
	})
	session, err := Dial(cfg, "fixed-test-value", nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, fixture
}

// A watch that cannot start says what the server said. It used to report "canceled" whatever the reason was. Its login
// is never the person's, so a refused mailbox is asked for once, also on a session opened to add it.
func TestStartIdleSaysWhyItFailed(t *testing.T) {
	session, fixture := idleRefusingFixture(t, func(int) (goimap.StatusResponseType, goimap.ResponseCode, string) {
		return goimap.StatusResponseTypeNo, "", "User is authenticated but not connected."
	})
	err := session.StartIdle("INBOX", nil)
	requireCode(t, err, CodeProtocol)
	if !strings.HasPrefix(err.Error(), "protocol: login: mode=inline") || !strings.Contains(err.Error(), "kind=mailbox_not_connected") {
		t.Fatalf("err = %v", err)
	}
	if got := fixture.attempts(); got != 2 {
		t.Fatalf("%d logins, want the session's own and one for the watch", got)
	}
	fixture.answer(func(int, bool) (goimap.StatusResponseType, goimap.ResponseCode, string) {
		return goimap.StatusResponseTypeNo, goimap.ResponseCodeExpired, "expired"
	})
	requireCode(t, session.StartIdle("INBOX", nil), CodeAuthFailed)

	// A caller that gives up is told that, not what the server might have said.
	handle := NewCancelHandle()
	hanging := make(chan struct{})
	defer close(hanging)
	fixture.answer(func(int, bool) (goimap.StatusResponseType, goimap.ResponseCode, string) {
		<-hanging
		return goimap.StatusResponseTypeNo, "", ""
	})
	go func() {
		fixture.waitForAttempts(t, 4)
		handle.Cancel()
	}()
	requireCode(t, session.StartIdle("INBOX", handle), CodeCanceled)
}

// The watch logs in beside the session's commands: they are not held up by a login that takes long, and giving the
// watch up or closing the session ends that login.
func TestCommandsGoOnWhileIdleLogsIn(t *testing.T) {
	hanging := make(chan struct{})
	defer close(hanging)
	session, fixture := idleRefusingFixture(t, func(int) (goimap.StatusResponseType, goimap.ResponseCode, string) {
		<-hanging
		return goimap.StatusResponseTypeNo, "", ""
	})
	start := func() chan error {
		before := fixture.attempts()
		failed := make(chan error, 1)
		go func() { failed <- session.StartIdle("INBOX", nil) }()
		fixture.waitForAttempts(t, before+1)
		return failed
	}
	ends := func(failed chan error) {
		t.Helper()
		select {
		case err := <-failed:
			requireCode(t, err, CodeCanceled)
		case <-time.After(5 * time.Second):
			t.Fatal("the login of the watch went on")
		}
	}

	first := start()
	asked := time.Now()
	if _, err := session.ListFoldersJSON(); err != nil {
		t.Fatalf("a command beside the watch's login: %v", err)
	}
	if took := time.Since(asked); took > 2*time.Second {
		t.Fatalf("the command waited %v for the watch's login", took)
	}
	requireCode(t, session.StartIdle("INBOX", nil), CodeInvalidArgument)
	if err := session.StopIdle(); err != nil {
		t.Fatal(err)
	}
	ends(first)

	second := start()
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	ends(second)
}

// 163 and 126 have no IDLE. The command connection knows that; a second login to find out would be one for nothing.
func TestAServerWithoutIdleCostsNoSecondLogin(t *testing.T) {
	config, server := startNeteaseIMAPServer(t, true, false)
	session, err := Dial(config, "authorization-code", nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = session.Close() }()
	err = session.StartIdle("INBOX", nil)
	requireCode(t, err, CodeProtocol)
	if !strings.Contains(err.Error(), "does not advertise IDLE") {
		t.Fatalf("err = %v", err)
	}
	logins := 0
	commands, _ := server.seen()
	for _, command := range commands {
		if command == "LOGIN" {
			logins++
		}
	}
	if logins != 1 {
		t.Fatalf("%d logins, want 1: %v", logins, commands)
	}
	if _, err := session.SelectFolderJSON("INBOX"); err != nil {
		t.Fatalf("the session after asking: %v", err)
	}
}
