package mobilebridge

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"
)

// probeBackend accepts one password and records whether anything beyond AUTH was attempted.
type probeBackend struct {
	mailed bool
	// oauthToken, when set, makes the server offer only XOAUTH2 and accept this token.
	oauthToken string
}

func (b *probeBackend) NewSession(*gosmtp.Conn) (gosmtp.Session, error) { return &probeSession{b}, nil }

type probeSession struct{ backend *probeBackend }

func (*probeSession) Reset()                                   {}
func (*probeSession) Logout() error                            { return nil }
func (s *probeSession) Rcpt(string, *gosmtp.RcptOptions) error { s.backend.mailed = true; return nil }
func (s *probeSession) Data(io.Reader) error                   { s.backend.mailed = true; return nil }
func (s *probeSession) AuthMechanisms() []string {
	if s.backend.oauthToken != "" {
		return []string{"XOAUTH2"}
	}
	return []string{"PLAIN"}
}
func (s *probeSession) Mail(string, *gosmtp.MailOptions) error {
	s.backend.mailed = true
	return nil
}
func (s *probeSession) Auth(mechanism string) (sasl.Server, error) {
	if mechanism == "XOAUTH2" {
		return &xoauth2Server{check: func(user, token string) error {
			if user == "sender@example.test" && token == s.backend.oauthToken {
				return nil
			}
			return &gosmtp.SMTPError{Code: 535, Message: "bad token"}
		}}, nil
	}
	return sasl.NewPlainServer(func(_, username, password string) error {
		if username == "sender@example.test" && password == "right" {
			return nil
		}
		return &gosmtp.SMTPError{Code: 535, Message: "ECHOED right wrong DO_NOT_EXPOSE"}
	}), nil
}

func probeServer(t *testing.T, mode string) (*ConnectConfig, *probeBackend) {
	t.Helper()
	cert := loopbackCertificate(t)
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	backend := &probeBackend{}
	server := gosmtp.NewServer(backend)
	server.Domain = "localhost"
	server.ReadTimeout = 3 * time.Second
	server.WriteTimeout = 3 * time.Second
	var served net.Listener = listener
	if mode == "implicit" {
		served = tls.NewListener(listener, tlsConfig)
	} else {
		server.TLSConfig = tlsConfig
	}
	go func() { _ = server.Serve(served) }()
	t.Cleanup(func() { _ = server.Close(); _ = served.Close() })
	return &ConnectConfig{Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "sender@example.test", TLSMode: mode,
		RootCAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))}, backend
}

func TestProbeSubmissionLogsInAndSendsNothing(t *testing.T) {
	for _, mode := range []string{"implicit", "starttls"} {
		config, backend := probeServer(t, mode)
		if err := ProbeSubmission(config, "right", nil); err != nil {
			t.Fatalf("%s: probe: %v", mode, err)
		}
		if backend.mailed {
			t.Errorf("%s: the probe went past AUTH", mode)
		}
	}
}

func TestProbeSubmissionReportsARefusedLoginWithoutTheServerText(t *testing.T) {
	config, _ := probeServer(t, "implicit")
	err := ProbeSubmission(config, "wrong", nil)
	var bridge *BridgeError
	if !errors.As(err, &bridge) || bridge.Code != CodeAuthFailed || !strings.HasPrefix(bridge.Message, "submission stage=auth kind=auth_rejected code=535") {
		t.Fatalf("err = %v, want auth_failed at the auth stage", err)
	}
	if strings.Contains(err.Error(), "DO_NOT_EXPOSE") || strings.Contains(err.Error(), "wrong") {
		t.Errorf("the server's reply leaked into the error: %q", err.Error())
	}
}

func TestProbeSubmissionRefusesAnUntrustedCertificate(t *testing.T) {
	config, _ := probeServer(t, "implicit")
	config.RootCAPEM = ""
	if err := ProbeSubmission(config, "right", nil); err == nil {
		t.Fatal("a certificate from an unknown authority was accepted")
	}
}

func TestProbeSubmissionRejectsPlainConnections(t *testing.T) {
	config, _ := probeServer(t, "implicit")
	config.TLSMode = "none"
	var bridge *BridgeError
	if err := ProbeSubmission(config, "right", nil); !errors.As(err, &bridge) || bridge.Code != CodeInvalidArgument {
		t.Fatalf("err = %v, want invalid_argument", err)
	}
}

// scriptedSubmission is an implicit-TLS SMTP server that answers each line the client sends with answer(line), and
// records the lines. It takes connections one after another, and lets a test give the exact replies a real server
// gives, which go-smtp's server cannot.
func scriptedSubmission(t *testing.T, answer func(line string) string) (*ConnectConfig, func() []string) {
	t.Helper()
	cert := loopbackCertificate(t)
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var lines []string
	serve := func(conn net.Conn) {
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		reader := bufio.NewReader(conn)
		if _, err := fmt.Fprint(conn, "220 scripted ESMTP\r\n"); err != nil {
			return
		}
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			mu.Lock()
			lines = append(lines, line)
			mu.Unlock()
			if _, err := fmt.Fprint(conn, answer(line)); err != nil {
				return
			}
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			serve(conn)
		}
	}()
	t.Cleanup(func() { _ = listener.Close(); <-done })
	config := &ConnectConfig{Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "sender@example.test",
		TLSMode: "implicit", AuthType: "oauth2",
		RootCAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))}
	return config, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), lines...) }
}

// outlookScript answers like a submission server offering only XOAUTH2: challenge to a bare "AUTH XOAUTH2",
// authReply to the response (on the AUTH line or after the challenge), and accepts a message after that.
func outlookScript(challenge, authReply string) func(string) string {
	inData := false
	return func(line string) string {
		if inData {
			if line == "." {
				inData = false
				return "250 2.0.0 queued\r\n"
			}
			return ""
		}
		switch {
		case strings.HasPrefix(line, "EHLO"):
			return "250-scripted\r\n250 AUTH XOAUTH2\r\n"
		case line == "AUTH XOAUTH2":
			return challenge
		case strings.HasPrefix(line, "AUTH XOAUTH2 "), strings.HasPrefix(line, "dXNlcj"):
			return authReply
		case strings.HasPrefix(line, "MAIL FROM:"), strings.HasPrefix(line, "RCPT TO:"):
			return "250 2.1.0 ok\r\n"
		case line == "DATA":
			inData = true
			return "354 go ahead\r\n"
		case line == "QUIT":
			return "221 2.0.0 bye\r\n"
		}
		return "501 5.5.2 aborted\r\n"
	}
}

// outlookLike asks for the two-step response with "334 ", as Go's textproto needs it written.
func outlookLike(authReply string) func(string) string { return outlookScript("334 \r\n", authReply) }

func countPrefix(lines []string, prefix string) int {
	count := 0
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			count++
		}
	}
	return count
}

func TestATwoStepLoginThatTheServerAnswersOddlyFallsBackToOneStep(t *testing.T) {
	// RFC 5321 allows "334" without the space, which Go's textproto cannot read: the check tries once more with the
	// response on the AUTH line.
	config, lines := scriptedSubmission(t, outlookScript("334\r\n", "235 2.7.0 Authentication successful\r\n"))
	config.TwoStepXOAUTH2 = true
	if err := ProbeSubmission(config, "access-token", nil); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if got := lines(); countPrefix(got, "AUTH XOAUTH2 ") != 1 || countPrefix(got, "EHLO") != 2 {
		t.Fatalf("lines = %q, want a second connection with the one-step form", got)
	}

	// A real send does the same, and delivers once.
	config, lines = scriptedSubmission(t, outlookScript("334\r\n", "235 2.7.0 Authentication successful\r\n"))
	config.TwoStepXOAUTH2 = true
	config.Username = "sender@example.test"
	result, _ := submitFixtureWithSecret(t, config, "access-token")
	if result.Outcome != "sent" {
		t.Fatalf("send outcome = %+v", result)
	}
	if got := lines(); countPrefix(got, "DATA") != 1 || countPrefix(got, "AUTH XOAUTH2 ") != 1 {
		t.Fatalf("lines = %q, want one fallback login and one delivery", got)
	}

	// A refused token is not retried: the same token would be refused again.
	config, lines = scriptedSubmission(t, outlookLike("535 5.7.3 Authentication unsuccessful\r\n"))
	config.TwoStepXOAUTH2 = true
	if err := ProbeSubmission(config, "access-token", nil); err == nil {
		t.Fatal("a refused token passed")
	}
	if got := lines(); countPrefix(got, "AUTH XOAUTH2") != 1 {
		t.Fatalf("lines = %q, want one login", got)
	}
}

// submitFixtureWithSecret sends the fixture message with secret as the SMTP credential; the server keeps the copy.
func submitFixtureWithSecret(t *testing.T, smtp *ConnectConfig, secret string) (submissionResult, string) {
	t.Helper()
	encoded, err := json.Marshal(outgoingFixture())
	if err != nil {
		t.Fatal(err)
	}
	resultJSON, err := Submit(smtp, secret, nil, "", true, false, string(encoded), nil)
	if err != nil {
		t.Fatal(err)
	}
	var result submissionResult
	if err := json.Unmarshal([]byte(resultJSON), &result); err != nil {
		t.Fatal(err)
	}
	return result, resultJSON
}

func TestProbeSubmissionSendsXOAUTH2InTwoStepsWhenAsked(t *testing.T) {
	config, lines := scriptedSubmission(t, outlookLike("235 2.7.0 Authentication successful\r\n"))
	config.TwoStepXOAUTH2 = true
	if err := ProbeSubmission(config, "access-token", nil); err != nil {
		t.Fatalf("probe: %v", err)
	}
	got := lines()
	if len(got) < 3 || !strings.HasPrefix(got[0], "EHLO ") || got[1] != "AUTH XOAUTH2" {
		t.Fatalf("lines = %q, want EHLO then a bare AUTH XOAUTH2", got)
	}
	response, err := base64.StdEncoding.DecodeString(got[2])
	if err != nil || string(response) != "user=sender@example.test\x01auth=Bearer access-token\x01\x01" {
		t.Fatalf("response line decodes to %q, %v", response, err)
	}
	if strings.Count(strings.Join(got, "\n"), got[2]) != 1 {
		t.Error("the credentials went out more than once")
	}

	// Without the flag the response rides on the AUTH line, as before.
	config, lines = scriptedSubmission(t, outlookLike("235 2.7.0 Authentication successful\r\n"))
	if err := ProbeSubmission(config, "access-token", nil); err != nil {
		t.Fatalf("one-step probe: %v", err)
	}
	if got := lines(); len(got) < 2 || !strings.HasPrefix(got[1], "AUTH XOAUTH2 ") {
		t.Fatalf("lines = %q, want the response on the AUTH line", got)
	}
}

func TestProbeSubmissionNamesTheStageAndTheServerCodes(t *testing.T) {
	const secretText = "DO_NOT_EXPOSE"
	cases := []struct {
		name, reply, code, want string
		script                  func(string) func(string) string
	}{
		{"disabled", "535 5.7.139 Authentication unsuccessful, SmtpClientAuthentication is disabled for the Mailbox. " + secretText + "\r\n",
			CodeAuthFailed, "submission stage=auth kind=smtp_disabled code=535 enhanced=5.7.139", outlookLike},
		{"refused", "535 5.7.3 Authentication unsuccessful " + secretText + "\r\n",
			CodeAuthFailed, "submission stage=auth kind=auth_rejected code=535 enhanced=5.7.3", outlookLike},
		{"no enhanced code", "535 Authentication failed " + secretText + "\r\n",
			CodeAuthFailed, "submission stage=auth kind=auth_rejected code=535", outlookLike},
		{"temporary", "454 4.7.0 Temporary authentication failure " + secretText + "\r\n",
			CodeNetwork, "submission stage=auth kind=temporary code=454 enhanced=4.7.0", outlookLike},
		{"mechanism", "504 5.7.4 Unrecognized authentication type " + secretText + "\r\n",
			CodeProtocol, "submission stage=auth kind=mechanism code=504 enhanced=5.7.4", outlookLike},
		{"command", "501 5.5.4 Syntax error " + secretText + "\r\n",
			CodeProtocol, "submission stage=auth kind=protocol code=501 enhanced=5.5.4", outlookLike},
		// A refused EHLO is the hello stage, not a refused login, even though go-smtp's Auth would have sent it.
		{"hello", "550 5.7.1 Client host rejected " + secretText + "\r\n", CodeProtocol,
			"submission stage=hello kind=protocol code=550 enhanced=5.7.1", func(reply string) func(string) string {
				return func(line string) string {
					if strings.HasPrefix(line, "EHLO") || strings.HasPrefix(line, "HELO") {
						return reply
					}
					return "221 bye\r\n"
				}
			}},
	}
	for _, c := range cases {
		config, _ := scriptedSubmission(t, c.script(c.reply))
		err := ProbeSubmission(config, "access-token", nil)
		var bridge *BridgeError
		if !errors.As(err, &bridge) || bridge.Code != c.code || bridge.Message != c.want {
			t.Errorf("%s: err = %v, want %s: %s", c.name, err, c.code, c.want)
		}
		if err != nil && (strings.Contains(err.Error(), secretText) || strings.Contains(err.Error(), "Mailbox")) {
			t.Errorf("%s: the server's text leaked: %q", c.name, err.Error())
		}
	}
}

func TestProbeSubmissionNamesAConnectionThatNeverReachedSMTP(t *testing.T) {
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	config := &ConnectConfig{Host: "localhost", Port: port, Username: "sender@example.test", TLSMode: "starttls"}
	err = ProbeSubmission(config, "secret", nil)
	var bridge *BridgeError
	if !errors.As(err, &bridge) || bridge.Code != CodeNetwork || !strings.HasPrefix(bridge.Message, "submission stage=connect kind=network") {
		t.Fatalf("err = %v, want a network failure at the connect stage", err)
	}

	// An untrusted certificate fails the TLS handshake, which implicit TLS does while connecting.
	config, _ = scriptedSubmission(t, outlookLike(""))
	config.RootCAPEM = ""
	if err := ProbeSubmission(config, "secret", nil); !errors.As(err, &bridge) || bridge.Message != "submission stage=connect kind=tls" {
		t.Fatalf("err = %v, want a TLS failure at the connect stage", err)
	}
}

// standardPorts sends the dials for "localhost" on a standard submission port to servers of the test's own; a port with
// none is refused, as a network that blocks it does. It returns the ports dialled so far.
func standardPorts(t *testing.T, servers map[string]int) func() []string {
	t.Helper()
	var mu sync.Mutex
	var dialled []string
	previous := directDial
	directDial = func(ctx context.Context, address string, timeout time.Duration) (net.Conn, error) {
		_, port, _ := net.SplitHostPort(address)
		if port != "465" && port != "587" {
			return previous(ctx, address, timeout)
		}
		mu.Lock()
		dialled = append(dialled, port)
		mu.Unlock()
		if servers[port] == 0 {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
		}
		return (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", net.JoinHostPort("localhost", strconv.Itoa(servers[port])))
	}
	t.Cleanup(func() { directDial = previous })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(dialled)
	}
}

func TestProbeSubmissionPassesOverTheOtherPortWhereTheNetworkBlocksTheConfiguredOne(t *testing.T) {
	config, _ := probeServer(t, "starttls")
	dialled := standardPorts(t, map[string]int{"587": config.Port})
	config.Port, config.TLSMode = 465, "implicit"
	if err := ProbeSubmission(config, "right", nil); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if got := dialled(); !slices.Equal(got, []string{"465", "587"}) {
		t.Fatalf("dialled %q", got)
	}
	// A wrong password is told as one, whatever port it was tried over.
	var bridge *BridgeError
	if err := ProbeSubmission(config, "wrong", nil); !errors.As(err, &bridge) || bridge.Code != CodeAuthFailed {
		t.Fatalf("err = %v, want auth_failed", err)
	}
}

func TestProbeSubmissionNamesTheConfiguredPortWhenBothAreBlocked(t *testing.T) {
	standardPorts(t, nil)
	config := &ConnectConfig{Host: "blocked.example.test", Port: 587, Username: "sender@example.test", TLSMode: "starttls"}
	var bridge *BridgeError
	if err := ProbeSubmission(config, "secret", nil); !errors.As(err, &bridge) || bridge.Code != CodeNetwork ||
		!strings.HasPrefix(bridge.Message, "submission stage=connect kind=network; dial tcp") {
		t.Fatalf("err = %v, want a network failure at the connect stage", err)
	}
}
