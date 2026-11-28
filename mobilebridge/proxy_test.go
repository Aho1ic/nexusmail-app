package mobilebridge

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testSOCKS5 is a SOCKS5 server for one purpose: it records the destination each client asks for and connects every
// tunnel to backend, whatever was asked.
type testSOCKS5 struct {
	listener net.Listener
	backend  string
	user     string
	password string
	mu       sync.Mutex
	targets  []string
}

func startTestSOCKS5(t *testing.T, backend, user, password string) *testSOCKS5 {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &testSOCKS5{listener: listener, backend: backend, user: user, password: password}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go server.serve(conn)
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return server
}

func (s *testSOCKS5) url(user, password string) string {
	if user == "" {
		return "socks5://" + s.listener.Addr().String()
	}
	return "socks5://" + user + ":" + password + "@" + s.listener.Addr().String()
}

func (s *testSOCKS5) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.targets...)
}

func (s *testSOCKS5) serve(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	header := make([]byte, 2)
	if _, err := io.ReadFull(reader, header); err != nil {
		return
	}
	methods := make([]byte, header[1])
	if _, err := io.ReadFull(reader, methods); err != nil {
		return
	}
	if s.user == "" {
		_, _ = conn.Write([]byte{5, 0})
	} else {
		_, _ = conn.Write([]byte{5, 2})
		version := make([]byte, 2)
		if _, err := io.ReadFull(reader, version); err != nil {
			return
		}
		name := make([]byte, version[1])
		_, _ = io.ReadFull(reader, name)
		length := make([]byte, 1)
		_, _ = io.ReadFull(reader, length)
		password := make([]byte, length[0])
		_, _ = io.ReadFull(reader, password)
		if string(name) != s.user || string(password) != s.password {
			_, _ = conn.Write([]byte{1, 1})
			return
		}
		_, _ = conn.Write([]byte{1, 0})
	}
	request := make([]byte, 4)
	if _, err := io.ReadFull(reader, request); err != nil {
		return
	}
	var host string
	switch request[3] {
	case 3:
		length := make([]byte, 1)
		_, _ = io.ReadFull(reader, length)
		name := make([]byte, length[0])
		_, _ = io.ReadFull(reader, name)
		host = string(name)
	case 1:
		address := make([]byte, 4)
		_, _ = io.ReadFull(reader, address)
		host = net.IP(address).String()
	default:
		return
	}
	port := make([]byte, 2)
	_, _ = io.ReadFull(reader, port)
	s.mu.Lock()
	s.targets = append(s.targets, net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(port)))))
	s.mu.Unlock()
	upstream, err := net.Dial("tcp", s.backend)
	if err != nil {
		_, _ = conn.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer upstream.Close()
	_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	go func() { _, _ = io.Copy(upstream, reader) }()
	_, _ = io.Copy(conn, upstream)
}

// startTestHTTPConnect accepts CONNECT, answers with status, and on success tunnels to backend. It writes the
// response and the backend's first bytes in one write when the backend speaks first, as a busy proxy may.
func startTestHTTPConnect(t *testing.T, backend string, status int, wantAuth string) (string, *[]string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var mu sync.Mutex
	targets := []string{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				request, err := http.ReadRequest(reader)
				if err != nil || request.Method != http.MethodConnect {
					return
				}
				mu.Lock()
				targets = append(targets, request.Host)
				mu.Unlock()
				if wantAuth != "" && request.Header.Get("Proxy-Authorization") != wantAuth {
					_, _ = conn.Write([]byte("HTTP/1.1 407 Proxy Authentication Required\r\n\r\n"))
					return
				}
				if status != http.StatusOK {
					_, _ = conn.Write([]byte("HTTP/1.1 " + strconv.Itoa(status) + " Refused\r\n\r\n"))
					return
				}
				upstream, err := net.Dial("tcp", backend)
				if err != nil {
					return
				}
				defer upstream.Close()
				_ = upstream.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				first := make([]byte, 4096)
				n, _ := upstream.Read(first)
				_ = upstream.SetReadDeadline(time.Time{})
				_, _ = conn.Write(append([]byte("HTTP/1.1 200 Connection established\r\n\r\n"), first[:n]...))
				go func() { _, _ = io.Copy(upstream, reader) }()
				_, _ = io.Copy(conn, upstream)
			}(conn)
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return "http://" + listener.Addr().String(), &targets
}

func setTestProxy(t *testing.T, rawURL string) {
	t.Helper()
	if err := SetMailProxy(rawURL); err != nil {
		t.Fatalf("SetMailProxy: %v", err)
	}
	t.Cleanup(func() { _ = SetMailProxy("") })
}

func TestDialGoesThroughSOCKS5WithTheServerNameForTheProxyToResolve(t *testing.T) {
	server := startStubIMAPServer(t)
	socks := startTestSOCKS5(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(server.port)), "", "")
	setTestProxy(t, socks.url("", ""))
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("Dial through SOCKS5: %v", err)
	}
	_ = session.Close()
	if got := socks.asked(); len(got) == 0 || got[0] != net.JoinHostPort("localhost", strconv.Itoa(server.port)) {
		t.Fatalf("proxy was asked for %v, want the server's name", got)
	}
}

func TestSOCKS5CredentialsAreSentAndARefusalHidesThem(t *testing.T) {
	server := startStubIMAPServer(t)
	socks := startTestSOCKS5(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(server.port)), "alice", "s3cret-proxy")
	config := &ConnectConfig{Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10}

	setTestProxy(t, socks.url("alice", "s3cret-proxy"))
	session, err := Dial(config, "secret", nil)
	if err != nil {
		t.Fatalf("Dial with proxy credentials: %v", err)
	}
	_ = session.Close()

	setTestProxy(t, socks.url("alice", "wrong-password"))
	_, err = Dial(config, "secret", nil)
	if err == nil {
		t.Fatal("a refused proxy login connected")
	}
	if strings.Contains(err.Error(), "wrong-password") || strings.Contains(err.Error(), "alice") {
		t.Fatalf("error carries the proxy credentials: %v", err)
	}
}

func TestDialGoesThroughHTTPConnectAndKeepsTheGreetingSentWithTheResponse(t *testing.T) {
	server := startStubIMAPServer(t)
	proxyURL, targets := startTestHTTPConnect(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(server.port)), http.StatusOK, "")
	setTestProxy(t, proxyURL)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("Dial through HTTP CONNECT: %v", err)
	}
	_ = session.Close()
	if len(*targets) == 0 || (*targets)[0] != net.JoinHostPort("localhost", strconv.Itoa(server.port)) {
		t.Fatalf("proxy was asked for %v", *targets)
	}
}

func TestHTTPConnectBytesArrivingWithTheResponseAreNotLost(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	go func() {
		conn, err := backend.Accept()
		if err == nil {
			_, _ = conn.Write([]byte("* OK greeting\r\n"))
			time.Sleep(time.Second)
			_ = conn.Close()
		}
	}()
	proxyURL, _ := startTestHTTPConnect(t, backend.Addr().String(), http.StatusOK, "")
	setTestProxy(t, proxyURL)
	conn, err := mailDial(context.Background(), "mail.example.test:143", 0)
	if err != nil {
		t.Fatalf("mailDial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || line != "* OK greeting\r\n" {
		t.Fatalf("greeting = %q, %v", line, err)
	}
}

func TestHTTPConnectSendsBasicAuthAndReportsARefusalWithoutCredentials(t *testing.T) {
	want := "Basic Ym9iOmh1bnRlcjI=" // bob:hunter2
	proxyURL, _ := startTestHTTPConnect(t, "127.0.0.1:1", http.StatusOK, want)
	address := strings.TrimPrefix(proxyURL, "http://")

	_, err := ProbeMailProxy("http://bob:nope@"+address, "mail.example.test", 993, false, nil)
	if err == nil || !strings.Contains(err.Error(), "authentication required") {
		t.Fatalf("wrong proxy password: %v", err)
	}
	if strings.Contains(err.Error(), "nope") || strings.Contains(err.Error(), "bob") {
		t.Fatalf("error carries the proxy credentials: %v", err)
	}

	refusing, _ := startTestHTTPConnect(t, "127.0.0.1:1", http.StatusForbidden, "")
	if _, err := ProbeMailProxy(refusing, "mail.example.test", 993, false, nil); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("refused tunnel: %v", err)
	}
}

func TestProbeMailProxyCompletesTLSWithoutChangingTheProcessProxy(t *testing.T) {
	server := startStubIMAPServer(t)
	socks := startTestSOCKS5(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(server.port)), "", "")
	if _, err := ProbeMailProxy(socks.url("", ""), "localhost", server.port, true, nil); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if mailProxied() {
		t.Fatal("probing set the process's proxy")
	}
}

func TestSetMailProxyRejectsWhatItCannotUse(t *testing.T) {
	for _, raw := range []string{
		"ftp://proxy.example:21", "socks5://proxy.example", "socks5://proxy.example:0", "socks5://proxy.example:70000",
		"http://proxy.example:8080/path", "http://proxy.example:8080?x=1", "socks5://:secret@proxy.example:1080",
		"://broken",
	} {
		if err := SetMailProxy(raw); err == nil {
			_ = SetMailProxy("")
			t.Errorf("accepted %q", raw)
		} else {
			var bridge *BridgeError
			if !errors.As(err, &bridge) || bridge.Code != CodeInvalidArgument {
				t.Errorf("%q: %v, want invalid_argument", raw, err)
			}
		}
	}
	if mailProxied() {
		t.Fatal("a rejected URL changed the proxy")
	}
	setTestProxy(t, "socks5h://127.0.0.1:1080")
	if !mailProxied() {
		t.Fatal("a valid URL was not applied")
	}
	if err := SetMailProxy("  "); err != nil || mailProxied() {
		t.Fatalf("clearing: %v, proxied %v", err, mailProxied())
	}
}

func TestAnUnreachableProxyFailsWithoutFallingBackToDirect(t *testing.T) {
	server := startStubIMAPServer(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	setTestProxy(t, "socks5://"+address)
	if _, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10,
	}, "secret", nil); err == nil {
		t.Fatal("connected directly although the proxy is down")
	}
}
