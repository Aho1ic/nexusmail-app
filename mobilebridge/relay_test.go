package mobilebridge

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/proxy"

	gosmtp "github.com/emersion/go-smtp"
)

// startGreetingServer is a stand-in mail server: it greets, then echoes lines.
func startGreetingServer(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = conn.Write([]byte("* OK ready\r\n"))
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return listener.Addr().String()
}

type testRelay struct {
	server  *relayServer
	address string
	key     []byte
	dialled atomic.Int32
	mu      sync.Mutex
	targets []string
}

// startTestRelay runs a relay whose world is names: resolve answers from names, and every allowed dial lands on
// backend whatever address was asked, which is recorded.
func startTestRelay(t *testing.T, names map[string][]string, backend string) *testRelay {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	key := []byte(strings.Repeat("k", relayKeySize))
	relay := &testRelay{server: newRelayServer(listener, key), address: listener.Addr().String(), key: key}
	relay.server.resolve = func(_ context.Context, host string) ([]netip.Addr, error) {
		values, ok := names[host]
		if !ok {
			return nil, errors.New("no such host")
		}
		var out []netip.Addr
		for _, value := range values {
			out = append(out, netip.MustParseAddr(value))
		}
		return out, nil
	}
	relay.server.dial = func(ctx context.Context, address string) (net.Conn, error) {
		relay.dialled.Add(1)
		relay.mu.Lock()
		relay.targets = append(relay.targets, address)
		relay.mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, "tcp", backend)
	}
	go relay.server.serve()
	t.Cleanup(relay.server.close)
	return relay
}

func (r *testRelay) route(key []byte) *relayRoute {
	return &relayRoute{addresses: []string{r.address}, key: key, device: "Test iPhone", preferred: map[string]time.Time{}}
}

// rawRequest runs the phone's half of the handshake without the phone's own policy check, so the Mac's is tested.
func (r *testRelay) rawRequest(t *testing.T, key []byte, host string, port int) error {
	t.Helper()
	conn, err := net.Dial("tcp", r.address)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	defer conn.Close()
	return relayClientHandshake(context.Background(), conn, key, relayRequest{host: host, port: port, device: "raw"})
}

func readGreeting(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || line != "* OK ready\r\n" {
		t.Fatalf("greeting = %q, %v", line, err)
	}
}

func TestRelayTunnelsToMailServer(t *testing.T) {
	backend := startGreetingServer(t)
	relay := startTestRelay(t, map[string][]string{"imap.example.com": {"93.184.216.34"}}, backend)
	conn, err := relay.route(relay.key).dial(context.Background(), "imap.example.com:993")
	if err != nil {
		t.Fatalf("dial through relay: %v", err)
	}
	reader := bufio.NewReader(conn)
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if line, err := reader.ReadString('\n'); err != nil || line != "* OK ready\r\n" {
		t.Fatalf("greeting = %q, %v", line, err)
	}
	if _, err := conn.Write([]byte("a1 NOOP\r\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if line, err := reader.ReadString('\n'); err != nil || line != "a1 NOOP\r\n" {
		t.Fatalf("echo = %q, %v", line, err)
	}
	// Dialled directly, the Mac connects to the address it checked, not the name.
	if relay.targets[0] != "93.184.216.34:993" {
		t.Fatalf("relay connected to %q", relay.targets[0])
	}
	status := relay.server.status()
	if status.Tunnels != 1 || status.Devices != "Test iPhone" || status.LastActiveMs == 0 {
		t.Fatalf("status while open = %+v", status)
	}
	if GetMailRelayRouteStatus().Tunnels < 1 {
		t.Fatalf("route status does not count the open tunnel")
	}
	_ = conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for relay.server.status().Tunnels != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if status := relay.server.status(); status.Tunnels != 0 || status.Devices != "Test iPhone" {
		t.Fatalf("status after close = %+v", status)
	}
}

func TestRelayRejectsAWrongKeyEitherWay(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{"imap.example.com": {"93.184.216.34"}}, startGreetingServer(t))
	other := []byte(strings.Repeat("x", relayKeySize))

	// The phone with another key refuses the Mac's proof and never names the server.
	if _, err := relay.route(other).dial(context.Background(), "imap.example.com:993"); !errors.Is(err, errRelayUnauthenticated) {
		t.Fatalf("phone with a wrong key: %v", err)
	}
	// A client that ignores the Mac's proof still cannot prove the key: the Mac refuses it.
	conn, err := net.Dial("tcp", relay.address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	clientNonce := make([]byte, relayNonceSize)
	_, _ = conn.Write(append([]byte(relayMagic), clientNonce...))
	reply := make([]byte, relayNonceSize+relayProofSize)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("read server hello: %v", err)
	}
	payload, _ := relayRequest{host: "imap.example.com", port: 993}.encode()
	message := append([]byte{0, byte(len(payload))}, payload...)
	message = append(message, relayProof(other, relayClientLabel, clientNonce, reply[:relayNonceSize], payload)...)
	_, _ = conn.Write(message)
	status := make([]byte, 1)
	if _, err := io.ReadFull(conn, status); err != nil || status[0] != relayStatusUnauthenticated {
		t.Fatalf("status = %v, %v", status, err)
	}
	if relay.dialled.Load() != 0 {
		t.Fatalf("the relay connected out for an unauthenticated client")
	}
	if relay.server.status().Refused != 1 {
		t.Fatalf("refused = %d", relay.server.status().Refused)
	}
}

func TestRelayPhoneRefusesAnImpostorBeforeNamingTheServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	received := make(chan int, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		hello := make([]byte, len(relayMagic)+relayNonceSize)
		_, _ = io.ReadFull(conn, hello)
		_, _ = conn.Write(make([]byte, relayNonceSize+relayProofSize)) // a proof made without the key
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		rest, _ := io.ReadAll(conn)
		received <- len(rest)
	}()
	route := &relayRoute{addresses: []string{listener.Addr().String()}, key: []byte(strings.Repeat("k", relayKeySize)), preferred: map[string]time.Time{}}
	if _, err := route.dial(context.Background(), "imap.gmail.com:993"); !errors.Is(err, errRelayUnauthenticated) {
		t.Fatalf("dial = %v", err)
	}
	if n := <-received; n != 0 {
		t.Fatalf("the phone sent %d bytes after a bad proof", n)
	}
}

func TestRelayRefusesPortsOtherThanMail(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{
		"imap.example.com": {"93.184.216.34"}, "www.example.com": {"93.184.216.34"},
	}, startGreetingServer(t))
	for _, target := range []struct {
		host string
		port int
	}{{"imap.example.com", 22}, {"imap.example.com", 25}, {"imap.example.com", 80}, {"www.example.com", 443}, {"93.184.216.34", 443}} {
		if err := relay.rawRequest(t, relay.key, target.host, target.port); !errors.Is(err, errRelayNotAllowed) {
			t.Errorf("%s:%d = %v", target.host, target.port, err)
		}
	}
	if relay.dialled.Load() != 0 {
		t.Fatalf("the relay connected out to a port it does not forward")
	}
	// The phone does not even ask.
	if _, err := relay.route(relay.key).dial(context.Background(), "www.example.com:443"); !errors.Is(err, errRelayNotAllowed) {
		t.Fatalf("phone asked for www.example.com:443: %v", err)
	}
}

func TestRelayRefusesPrivateAndReservedAddresses(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{
		"rebind.example.com": {"93.184.216.34", "192.168.1.10"},
		"inside.example.com": {"10.1.2.3"},
		"v6.example.com":     {"fd00::1"},
		"fake.example.com":   {"198.18.0.7"},
	}, startGreetingServer(t))
	for _, host := range []string{
		"10.0.0.5", "127.0.0.1", "::1", "169.254.1.1", "192.168.1.1", "172.16.0.1", "100.64.0.1", "0.0.0.0",
		"198.18.0.5", "fe80::1", "fd12::1", "224.0.0.1", "localhost", "mac", "printer.local", "nas.lan",
		"rebind.example.com", "inside.example.com", "v6.example.com",
	} {
		if err := relay.rawRequest(t, relay.key, host, 993); !errors.Is(err, errRelayNotAllowed) {
			t.Errorf("%s = %v", host, err)
		}
	}
	if relay.dialled.Load() != 0 {
		t.Fatalf("the relay connected out to a private address: %v", relay.targets)
	}
	// A name a TUN-mode proxy app answers with a fake-ip address is reachable through that app.
	if err := relay.rawRequest(t, relay.key, "fake.example.com", 993); err != nil {
		t.Fatalf("fake-ip name: %v", err)
	}
}

// TestRelayPinsTheCheckedAddressThroughTheProxy is S14 of review round 2. Through the in-app proxy the relay used to
// pass the name on, so the proxy resolved it a second time and could land on an address the Mac never checked; a name
// the Mac could not resolve at all was forwarded too. Now the proxy gets the checked address, and an unresolvable name
// is never connected.
func TestRelayPinsTheCheckedAddressThroughTheProxy(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{
		"imap.gmail.com":     {"142.250.0.108"},
		"inside.example.com": {"10.1.2.3"},
	}, startGreetingServer(t))
	// The relay's dial is the Mac's mail path; with the in-app proxy set, whatever it is handed goes to the proxy.
	if err := relay.rawRequest(t, relay.key, "imap.gmail.com", 993); err != nil {
		t.Fatalf("proxied name: %v", err)
	}
	if relay.targets[0] != "142.250.0.108:993" {
		t.Fatalf("the proxy was handed %q, want the checked address", relay.targets[0])
	}
	if err := relay.rawRequest(t, relay.key, "inside.example.com", 993); !errors.Is(err, errRelayNotAllowed) {
		t.Fatalf("proxied private name = %v", err)
	}
	// A name the Mac cannot resolve is not handed to the proxy to resolve instead.
	if err := relay.rawRequest(t, relay.key, "imap.unresolvable.example", 993); !errors.Is(err, errRelayUnreachable) {
		t.Fatalf("unresolvable proxied name = %v", err)
	}
	if relay.dialled.Load() != 1 {
		t.Fatalf("dialled %d times, want only the checked address: %v", relay.dialled.Load(), relay.targets)
	}
}

func TestRelayTargetPolicy(t *testing.T) {
	cases := map[string]bool{
		"imap.gmail.com:993": true, "smtp.gmail.com:465": true, "smtp.gmail.com:587": true, "imap.qq.com:143": true,
		"pop.example.com:995": true, "pop.example.com:110": true, "pop.example.com:109": false,
		"oauth2.googleapis.com:443": true, "login.microsoftonline.com:443": true, "OAUTH2.GOOGLEAPIS.COM.:443": true,
		"graph.microsoft.com:443": true, "outlook.office.com:443": true, "graph.microsoft.com:80": false,
		"accounts.google.com:443": false, "imap.gmail.com:443": false, "imap.gmail.com:25": false,
		"8.8.8.8:993": true, "[2606:4700::1111]:993": true, "[64:ff9b::808:808]:993": true, "[64:ff9b::a00:1]:993": false,
		"[::ffff:10.0.0.1]:993": false, "198.18.1.1:993": false, "imap_gmail.com:993": false, "router.home.arpa:993": false,
	}
	for address, want := range cases {
		host, port, _ := net.SplitHostPort(address)
		number, _ := strconv.Atoi(port)
		if got := relayTargetAllowed(host, number); got != want {
			t.Errorf("relayTargetAllowed(%s) = %v, want %v", address, got, want)
		}
	}
}

// withFailingDirectPath makes the phone's own path fail for every address and counts the attempts.
func withFailingDirectPath(t *testing.T) *atomic.Int32 {
	t.Helper()
	var attempts atomic.Int32
	original := directDial
	directDial = func(context.Context, string, time.Duration) (net.Conn, error) {
		attempts.Add(1)
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("i/o timeout")}
	}
	t.Cleanup(func() {
		directDial = original
		_ = SetMailRelayRoute("", "", "")
	})
	return &attempts
}

func TestMailDialFallsBackToTheRelayAndRemembersTheServer(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{"imap.gmail.com": {"142.250.0.108"}}, startGreetingServer(t))
	attempts := withFailingDirectPath(t)
	if err := SetMailRelayRoute(relay.address, base64.StdEncoding.EncodeToString(relay.key), "iPhone"); err != nil {
		t.Fatal(err)
	}
	conn, err := mailDial(context.Background(), "imap.gmail.com:993", time.Second)
	if err != nil {
		t.Fatalf("mailDial: %v", err)
	}
	readGreeting(t, conn)
	_ = conn.Close()
	if attempts.Load() != 1 {
		t.Fatalf("direct attempts = %d", attempts.Load())
	}
	// The server is now remembered: the next connection goes to the Mac without waiting on the own path.
	conn, err = mailDial(context.Background(), "imap.gmail.com:993", time.Second)
	if err != nil {
		t.Fatalf("second mailDial: %v", err)
	}
	readGreeting(t, conn)
	_ = conn.Close()
	if attempts.Load() != 1 {
		t.Fatalf("the remembered server tried the own path again")
	}
	// A target the relay would refuse keeps the own path's error and never reaches the Mac.
	before := relay.dialled.Load()
	if _, err := mailDial(context.Background(), "10.0.0.5:993", time.Second); err == nil {
		t.Fatalf("a private target connected")
	}
	if relay.dialled.Load() != before {
		t.Fatalf("a private target went to the relay")
	}
}

// A phone that reaches its mail only through the Mac sends through it too. It received Gmail that way and could not send.
func TestSubmitGoesThroughTheRelayWhereTheOwnPathFails(t *testing.T) {
	cert := namedCertificate(t, "smtp.gmail.com")
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	backend := &submissionSMTPBackend{}
	server := gosmtp.NewServer(backend)
	server.Domain = "smtp.gmail.com"
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	relay := startTestRelay(t, map[string][]string{"smtp.gmail.com": {"142.250.0.109"}}, listener.Addr().String())
	attempts := withFailingDirectPath(t)
	if err := SetMailRelayRoute(relay.address, base64.StdEncoding.EncodeToString(relay.key), "iPhone"); err != nil {
		t.Fatal(err)
	}
	smtp := &ConnectConfig{Host: "smtp.gmail.com", Port: 465, Username: "sender@example.test", TLSMode: "implicit",
		RootCAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))}
	result, _ := submitFixture(t, smtp, nil, true, outgoingFixture(), nil)
	if result.Outcome != "sent" {
		t.Fatalf("unexpected result %#v", result)
	}
	if attempts.Load() != 1 || relay.dialled.Load() != 1 {
		t.Fatalf("direct attempts %d, through the Mac %d", attempts.Load(), relay.dialled.Load())
	}
	relay.mu.Lock()
	defer relay.mu.Unlock()
	if relay.targets[0] != "142.250.0.109:465" {
		t.Fatalf("the Mac was asked for %v", relay.targets)
	}
}

func TestMailDialMovesAServerCutAfterConnectToTheRelay(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{"imap.gmail.com": {"142.250.0.108"}}, startGreetingServer(t))
	original := directDial
	var attempts atomic.Int32
	directDial = func(context.Context, string, time.Duration) (net.Conn, error) {
		attempts.Add(1)
		phone, cut := net.Pipe()
		_ = cut.Close() // connected, then reset before the server says anything
		return phone, nil
	}
	t.Cleanup(func() {
		directDial = original
		_ = SetMailRelayRoute("", "", "")
	})
	if err := SetMailRelayRoute(relay.address, base64.StdEncoding.EncodeToString(relay.key), "iPhone"); err != nil {
		t.Fatal(err)
	}
	conn, err := mailDial(context.Background(), "imap.gmail.com:993", time.Second)
	if err != nil {
		t.Fatalf("mailDial: %v", err)
	}
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatalf("the cut connection read")
	}
	_ = conn.Close()
	conn, err = mailDial(context.Background(), "imap.gmail.com:993", time.Second)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	readGreeting(t, conn)
	_ = conn.Close()
	if attempts.Load() != 1 {
		t.Fatalf("the retry used the own path again")
	}
}

func TestRelayLoopbackNeedsItsPasswordAndUsesTheRoute(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{"oauth2.googleapis.com": {"142.250.0.95"}}, startGreetingServer(t))
	withFailingDirectPath(t)
	if err := SetMailRelayRoute(relay.address, base64.StdEncoding.EncodeToString(relay.key), "iPhone"); err != nil {
		t.Fatal(err)
	}
	loopback, err := StartMailRelayLoopback()
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := StartMailRelayLoopback(); again.Port != loopback.Port || again.Password != loopback.Password {
		t.Fatalf("a second start opened another entry")
	}
	entry := net.JoinHostPort(loopback.Host, strconv.Itoa(loopback.Port))
	wrong, _ := proxy.SOCKS5("tcp", entry, &proxy.Auth{User: loopback.Username, Password: "guess"}, &net.Dialer{Timeout: 5 * time.Second})
	if _, err := wrong.Dial("tcp", "oauth2.googleapis.com:443"); err == nil {
		t.Fatalf("the loopback entry accepted a wrong password")
	}
	right, _ := proxy.SOCKS5("tcp", entry, &proxy.Auth{User: loopback.Username, Password: loopback.Password}, &net.Dialer{Timeout: 5 * time.Second})
	conn, err := right.Dial("tcp", "oauth2.googleapis.com:443")
	if err != nil {
		t.Fatalf("loopback dial: %v", err)
	}
	readGreeting(t, conn)
	_ = conn.Close()
}

func TestStartMailRelayValidatesTheKeyAndStops(t *testing.T) {
	if _, err := StartMailRelay("short"); err == nil {
		t.Fatalf("a short key started the relay")
	}
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", relayKeySize)))
	port, err := StartMailRelay(key)
	if err != nil || port == 0 {
		t.Fatalf("start = %d, %v", port, err)
	}
	if again, err := StartMailRelay(key); err != nil || again != port {
		t.Fatalf("a second start = %d, %v", again, err)
	}
	if status := GetMailRelayStatus(); !status.Running || status.Port != port {
		t.Fatalf("status = %+v", status)
	}
	StopMailRelay()
	if GetMailRelayStatus().Running {
		t.Fatalf("still running after stop")
	}
	if err := SetMailRelayRoute("not an address", key, ""); err == nil {
		t.Fatalf("a malformed relay address was accepted")
	}
}

func TestRelayCheckInShowsTheDeviceWithoutConnectingOut(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{}, startGreetingServer(t))
	key := base64.StdEncoding.EncodeToString(relay.key)
	if err := PingMailRelay(relay.address, key, "Owner's iPhone"); err != nil {
		t.Fatalf("ping: %v", err)
	}
	status := relay.server.status()
	if status.Devices != "Owner's iPhone" || status.Tunnels != 0 {
		t.Fatalf("status after a check-in = %+v", status)
	}
	if relay.dialled.Load() != 0 {
		t.Fatalf("a check-in connected out")
	}
	// A check-in proves the key like a tunnel does: a phone with another key is told so, and the Mac shows nothing new.
	other := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", relayKeySize)))
	err := PingMailRelay(relay.address, other, "Stranger")
	var bridgeErr *BridgeError
	if !errors.As(err, &bridgeErr) || bridgeErr.Code != CodeAuthFailed {
		t.Fatalf("ping with another key = %v", err)
	}
	if relay.server.status().Devices != "Owner's iPhone" {
		t.Fatalf("a device with another key was shown")
	}
	// Port 0 means a check-in only with the ping host; any other host with port 0 is malformed.
	if err := relay.rawRequest(t, relay.key, "imap.gmail.com", 0); err == nil {
		t.Fatalf("port 0 to a real host was accepted")
	}
}

func TestRelayKeepsShowingADeviceAfterItsTunnelCloses(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{"imap.example.com": {"93.184.216.34"}}, startGreetingServer(t))
	conn, err := relay.route(relay.key).dial(context.Background(), "imap.example.com:993")
	if err != nil {
		t.Fatal(err)
	}
	readGreeting(t, conn)
	_ = conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for relay.server.status().Tunnels != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if status := relay.server.status(); status.Tunnels != 0 || status.Devices != "Test iPhone" {
		t.Fatalf("status after a short sync = %+v", status)
	}
	relay.server.mu.Lock()
	relay.server.seen["Test iPhone"] = time.Now().Add(-relaySeenWindow - time.Second)
	relay.server.mu.Unlock()
	if status := relay.server.status(); status.Devices != "" {
		t.Fatalf("a device gone for longer than the window is still shown: %+v", status)
	}
}

// TestRemovingTheRouteClosesTheOpenTunnels pins 2026-12-01 R80: turning the relay off on the phone ends the
// connections still running through the Mac, instead of leaving them until they close on their own.
func TestRemovingTheRouteClosesTheOpenTunnels(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{"imap.gmail.com": {"142.250.0.108"}}, startGreetingServer(t))
	withFailingDirectPath(t)
	if err := SetMailRelayRoute(relay.address, base64.StdEncoding.EncodeToString(relay.key), "iPhone"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = SetMailRelayRoute("", "", "") })
	conn, err := mailDial(context.Background(), "imap.gmail.com:993", time.Second)
	if err != nil {
		t.Fatalf("mailDial: %v", err)
	}
	defer conn.Close()
	readGreeting(t, conn)
	if err := SetMailRelayRoute("", "", ""); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("a NOOP\r\n")); err == nil {
		if _, err := conn.Read(make([]byte, 64)); err == nil {
			t.Fatal("the tunnel still carried traffic after the route was removed")
		}
	}
	if open := GetMailRelayRouteStatus().Tunnels; open != 0 {
		t.Fatalf("tunnels after removal = %d, want 0", open)
	}
}

// A network that drops packets never answers a connect. The Mac is asked after the head start, not after the timeout.
func TestMailDialAsksTheMacBesideASilentOwnPath(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{"imap.gmail.com": {"142.250.0.108"}}, startGreetingServer(t))
	original := directDial
	cancelled := make(chan struct{})
	directDial = func(ctx context.Context, _ string, _ time.Duration) (net.Conn, error) {
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	}
	t.Cleanup(func() {
		directDial = original
		_ = SetMailRelayRoute("", "", "")
	})
	if err := SetMailRelayRoute(relay.address, base64.StdEncoding.EncodeToString(relay.key), "iPhone"); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	conn, err := mailDial(context.Background(), "imap.gmail.com:993", tcpConnectTimeout)
	if err != nil {
		t.Fatalf("mailDial: %v", err)
	}
	if took := time.Since(started); took > relayHeadStart+3*time.Second {
		t.Fatalf("the relay was asked only after %v", took)
	}
	readGreeting(t, conn)
	_ = conn.Close()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatalf("the losing attempt was left running")
	}
}

// A VPN app accepts every connection itself, so the own path connects and then stays silent or is cut. The app's one
// request gets its answer through the Mac, with the hello it already sent.
func TestRelayLoopbackResendsAnUnansweredHelloThroughTheMac(t *testing.T) {
	received := make(chan []byte, 1)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	hello := append([]byte{22, 3, 1, 0, 4}, "ping"...)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		got := make([]byte, len(hello))
		_, _ = io.ReadFull(conn, got)
		received <- got
		_, _ = conn.Write([]byte("* OK ready\r\n"))
		_, _ = io.Copy(io.Discard, conn)
	}()
	relay := startTestRelay(t, map[string][]string{"oauth2.googleapis.com": {"142.250.0.95"}}, listener.Addr().String())
	original := directDial
	directDial = func(context.Context, string, time.Duration) (net.Conn, error) {
		phone, cut := net.Pipe()
		go func() {
			_, _ = io.ReadFull(cut, make([]byte, len(hello)))
			_ = cut.Close()
		}()
		return phone, nil
	}
	t.Cleanup(func() {
		directDial = original
		_ = SetMailRelayRoute("", "", "")
	})
	if err := SetMailRelayRoute(relay.address, base64.StdEncoding.EncodeToString(relay.key), "iPhone"); err != nil {
		t.Fatal(err)
	}
	loopback, err := StartMailRelayLoopback()
	if err != nil {
		t.Fatal(err)
	}
	dialer, _ := proxy.SOCKS5("tcp", net.JoinHostPort(loopback.Host, strconv.Itoa(loopback.Port)),
		&proxy.Auth{User: loopback.Username, Password: loopback.Password}, &net.Dialer{Timeout: 5 * time.Second})
	conn, err := dialer.Dial("tcp", "oauth2.googleapis.com:443")
	if err != nil {
		t.Fatalf("loopback dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write(hello); err != nil {
		t.Fatal(err)
	}
	readGreeting(t, conn)
	if got := <-received; string(got) != string(hello) {
		t.Fatalf("the Mac's server received %q", got)
	}
}

// iOS takes a suspended app's listening socket away. The next caller gets an entry that answers, not the old port.
func TestRelayLoopbackIsReopenedWhenItsSocketIsGone(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{"oauth2.googleapis.com": {"142.250.0.95"}}, startGreetingServer(t))
	withFailingDirectPath(t)
	if err := SetMailRelayRoute(relay.address, base64.StdEncoding.EncodeToString(relay.key), "iPhone"); err != nil {
		t.Fatal(err)
	}
	first, err := StartMailRelayLoopback()
	if err != nil {
		t.Fatal(err)
	}
	relayLoopback.Lock()
	_ = relayLoopback.listener.Close()
	relayLoopback.Unlock()
	if relayLoopbackAnswers(first) {
		t.Fatal("the closed entry still answers")
	}
	second, err := StartMailRelayLoopback()
	if err != nil {
		t.Fatal(err)
	}
	dialer, _ := proxy.SOCKS5("tcp", net.JoinHostPort(second.Host, strconv.Itoa(second.Port)),
		&proxy.Auth{User: second.Username, Password: second.Password}, &net.Dialer{Timeout: 5 * time.Second})
	conn, err := dialer.Dial("tcp", "oauth2.googleapis.com:443")
	if err != nil {
		t.Fatalf("loopback dial: %v", err)
	}
	readGreeting(t, conn)
	_ = conn.Close()
}

// The caller sees the own path's error; the status says why the Mac did not help, and forgets it after a success.
func TestRouteStatusSaysWhyTheRelayFailed(t *testing.T) {
	relay := startTestRelay(t, map[string][]string{"imap.gmail.com": {"142.250.0.108"}}, startGreetingServer(t))
	withFailingDirectPath(t)
	key := base64.StdEncoding.EncodeToString(relay.key)
	if err := SetMailRelayRoute(relay.address, key, "iPhone"); err != nil {
		t.Fatal(err)
	}
	if _, err := mailDial(context.Background(), "imap.unknown.example:993", tcpConnectTimeout); err == nil {
		t.Fatal("a name the Mac cannot resolve connected")
	}
	if got := GetMailRelayRouteStatus().LastFailure; got != errRelayUnreachable.Error() {
		t.Fatalf("last failure = %q", got)
	}
	conn, err := mailDial(context.Background(), "imap.gmail.com:993", tcpConnectTimeout)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if got := GetMailRelayRouteStatus().LastFailure; got != "" {
		t.Fatalf("last failure after a success = %q", got)
	}
}

// shortenRelay sets the limits of opening a tunnel for one test. Called before the relay starts, so that they are put
// back after it has stopped.
func shortenRelay(t *testing.T, handshake, connect, tunnel time.Duration) {
	t.Helper()
	oldHandshake, oldConnect, oldTunnel := relayHandshakeTimeout, relayConnectTimeout, relayTunnelTimeout
	relayHandshakeTimeout, relayConnectTimeout, relayTunnelTimeout = handshake, connect, tunnel
	t.Cleanup(func() {
		relayHandshakeTimeout, relayConnectTimeout, relayTunnelTimeout = oldHandshake, oldConnect, oldTunnel
	})
}

// The Mac may need its own proxy to reach a mail server far away, which takes longer than two devices on one network
// need to shake hands. The phone waits for that, and says which of the two it was when it runs out.
func TestThePhoneWaitsForTheMacsOwnConnection(t *testing.T) {
	shortenRelay(t, 300*time.Millisecond, 1500*time.Millisecond, 5*time.Second)
	relay := startTestRelay(t, map[string][]string{
		"slow.example.com": {"93.184.216.34"}, "stuck.example.com": {"142.250.0.95"},
	}, startGreetingServer(t))
	reach := relay.server.dial
	relay.server.dial = func(ctx context.Context, address string) (net.Conn, error) {
		if strings.HasPrefix(address, "142.250.0.95") {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		time.Sleep(700 * time.Millisecond)
		return reach(ctx, address)
	}
	route := relay.route(relay.key)
	conn, err := route.dial(context.Background(), "slow.example.com:993")
	if err != nil {
		t.Fatalf("a server the Mac needs longer for than the handshake may take: %v", err)
	}
	readGreeting(t, conn)
	_ = conn.Close()
	if got := GetMailRelayRouteStatus().LastFailure; got != "" {
		t.Fatalf("last failure after a success = %q", got)
	}

	started := time.Now()
	if _, err := route.dial(context.Background(), "stuck.example.com:993"); err == nil {
		t.Fatal("a server nobody reaches connected")
	}
	if took := time.Since(started); took < relayConnectTimeout-100*time.Millisecond || took > relayConnectTimeout+time.Second {
		t.Fatalf("given up after %v", took)
	}
	// Either end may see its limit first; the Mac's answer has no more to say than that it did not get there.
	got := GetMailRelayRouteStatus().LastFailure
	if got != "the Mac could not reach the mail server in time" && got != errRelayUnreachable.Error() {
		t.Fatalf("last failure = %q", got)
	}
}

// startSilentRelay is something at the Mac's address that goes silent: at once (a Mac that went to sleep), or once it has
// the request (an older app, whose answer came too late to be sent).
func startSilentRelay(t *testing.T, key []byte, answersHandshake bool) (*relayRoute, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var asked atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			asked.Add(1)
			go func() {
				defer conn.Close()
				hello := make([]byte, len(relayMagic)+relayNonceSize)
				if _, err := io.ReadFull(conn, hello); err != nil {
					return
				}
				if answersHandshake {
					nonce := make([]byte, relayNonceSize)
					_, _ = conn.Write(append(nonce, relayProof(key, relayServerLabel, hello[len(relayMagic):], nonce)...))
				}
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	return &relayRoute{addresses: []string{listener.Addr().String()}, key: key, preferred: map[string]time.Time{}}, &asked
}

func TestTheRouteStatusTellsASleepingMacFromASlowServer(t *testing.T) {
	shortenRelay(t, 200*time.Millisecond, 400*time.Millisecond, 5*time.Second)
	key := []byte(strings.Repeat("k", relayKeySize))
	for answersHandshake, want := range map[bool]string{
		false: "the Mac did not answer in time",
		true:  "the Mac could not reach the mail server in time",
	} {
		route, _ := startSilentRelay(t, key, answersHandshake)
		if _, err := route.dial(context.Background(), "imap.example.com:993"); err == nil {
			t.Fatal("a silent Mac opened a tunnel")
		}
		if got := GetMailRelayRouteStatus().LastFailure; got != want {
			t.Errorf("handshake answered: %v: last failure = %q, want %q", answersHandshake, got, want)
		}
	}
	// The tunnel's own limit, met while the Mac was at work, is the slow server as well.
	relayConnectTimeout, relayTunnelTimeout = 5*time.Second, 300*time.Millisecond
	route, _ := startSilentRelay(t, key, true)
	_, err := route.dial(context.Background(), "imap.example.com:993")
	if got := GetMailRelayRouteStatus().LastFailure; err == nil || got != "the Mac could not reach the mail server in time" {
		t.Errorf("%v: last failure = %q", err, got)
	}
	// A check-in reaches nobody's server.
	listener := route.addresses[0]
	err = PingMailRelay(listener, base64.StdEncoding.EncodeToString(key), "iPhone")
	requireCode(t, err, CodeTimeout)
}

// A server that once failed on the phone's own path goes through the Mac first. When the Mac does not get there either,
// the phone's path still has its share of the login's time, and the Mac is not asked a second time.
func TestARelayThatFailsLeavesTimeForThePhonesOwnPath(t *testing.T) {
	if left := dialTimeout - relayTunnelTimeout; left < 8*time.Second {
		t.Errorf("a login has %v left after the relay", left)
	}
	if relayTunnelTimeout < relayConnectTimeout {
		t.Error("the Mac has less than its time to reach the server")
	}
	shortenRelay(t, 200*time.Millisecond, 400*time.Millisecond, 500*time.Millisecond)
	server := startGreetingServer(t)
	original := directDial
	directDial = func(ctx context.Context, _ string, _ time.Duration) (net.Conn, error) {
		// Longer than the relay's head start, so a second try of the relay would have begun beside it.
		select {
		case <-time.After(relayHeadStart + 300*time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", server)
	}
	t.Cleanup(func() { directDial = original })
	route, asked := startSilentRelay(t, []byte(strings.Repeat("k", relayKeySize)), true)
	route.prefer("imap.gmail.com")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := route.mailDial(ctx, "imap.gmail.com:993", tcpConnectTimeout)
	if err != nil {
		t.Fatalf("mailDial: %v", err)
	}
	readGreeting(t, conn)
	_ = conn.Close()
	if got := asked.Load(); got != 1 {
		t.Fatalf("the Mac was asked %d times", got)
	}
}
