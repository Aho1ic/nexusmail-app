package mobilebridge

import (
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"testing"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/emersion/go-sasl"
)

// xoauth2Server checks one XOAUTH2 response ("user=U\x01auth=Bearer T\x01\x01").
type xoauth2Server struct {
	check func(user, token string) error
	sent  bool
}

func (s *xoauth2Server) Next(response []byte) ([]byte, bool, error) {
	if response == nil && !s.sent {
		// No initial response: ask for it with an empty challenge.
		s.sent = true
		return []byte{}, false, nil
	}
	var user, token string
	for _, part := range strings.Split(string(response), "\x01") {
		if value, ok := strings.CutPrefix(part, "user="); ok {
			user = value
		}
		if value, ok := strings.CutPrefix(part, "auth=Bearer "); ok {
			token = value
		}
	}
	if err := s.check(user, token); err != nil {
		return nil, false, err
	}
	return nil, true, nil
}

// oauthIMAPSession offers only XOAUTH2 and refuses LOGIN, like Outlook.com does for OAuth apps; a client that fell
// back to a password would fail here.
type oauthIMAPSession struct {
	imapserver.Session
	passwordTried *bool
}

func (s *oauthIMAPSession) Login(string, string) error {
	*s.passwordTried = true
	return &goimap.Error{Type: goimap.StatusResponseTypeNo, Code: goimap.ResponseCodeAuthenticationFailed, Text: "LOGIN disabled"}
}

func (s *oauthIMAPSession) AuthenticateMechanisms() []string { return []string{"XOAUTH2"} }

func (s *oauthIMAPSession) Authenticate(mechanism string) (sasl.Server, error) {
	if mechanism != "XOAUTH2" {
		return nil, errors.New("unsupported mechanism")
	}
	return &xoauth2Server{check: func(user, token string) error {
		if user != "user@outlook.example" || token != "access-token" {
			return &goimap.Error{Type: goimap.StatusResponseTypeNo, Code: goimap.ResponseCodeAuthenticationFailed, Text: "AUTHENTICATE failed"}
		}
		// The in-memory backend has one user; signing it in is what makes the session authenticated.
		return s.Session.Login("user", "secret")
	}}, nil
}

func oauthIMAPServer(t *testing.T) (*ConnectConfig, *bool) {
	t.Helper()
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	_ = user.Create("INBOX", nil)
	backend.AddUser(user)
	passwordTried := false
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &oauthIMAPSession{Session: backend.NewSession(), passwordTried: &passwordTried}, nil, nil
		},
		Caps: goimap.CapSet{goimap.CapIMAP4rev1: {}}, InsecureAuth: true,
	})
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() { defer close(served); _ = server.Serve(listener) }()
	// Serve registers itself with the server's WaitGroup; a test that never connects (an unknown auth type) can
	// reach this cleanup before or while that happens, and Close's Wait racing that Add is a data race. Closing the
	// listener ends Serve, so joining it first leaves Close only the connections to tear down.
	t.Cleanup(func() { _ = listener.Close(); <-served; _ = server.Close() })
	return &ConnectConfig{
		Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "user@outlook.example",
		TLSMode: "implicit", AuthType: "oauth2",
	}, &passwordTried
}

func TestDialSignsInWithXOAUTH2(t *testing.T) {
	config, passwordTried := oauthIMAPServer(t)
	session, err := Dial(config, "access-token", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer session.Close()
	if _, err := session.ListFoldersJSON(); err != nil {
		t.Fatalf("list after XOAUTH2: %v", err)
	}
	if *passwordTried {
		t.Error("the access token was also tried as a password")
	}
}

func TestDialReportsARefusedTokenAsAuthFailure(t *testing.T) {
	config, passwordTried := oauthIMAPServer(t)
	_, err := Dial(config, "expired-token", nil)
	var bridge *BridgeError
	if !errors.As(err, &bridge) || bridge.Code != CodeAuthFailed {
		t.Fatalf("err = %v, want auth_failed", err)
	}
	// The connection got as far as the login, and the message says so for the app's diagnostics.
	if !strings.HasPrefix(bridge.Message, "login: ") {
		t.Errorf("message = %q, want it marked as a login failure", bridge.Message)
	}
	if strings.Contains(err.Error(), "expired-token") {
		t.Error("the token leaked into the error")
	}
	if *passwordTried {
		t.Error("a refused token fell back to LOGIN")
	}
}

func TestDialRejectsAnUnknownAuthType(t *testing.T) {
	config, _ := oauthIMAPServer(t)
	config.AuthType = "bearer"
	var bridge *BridgeError
	if _, err := Dial(config, "access-token", nil); !errors.As(err, &bridge) || bridge.Code != CodeInvalidArgument {
		t.Fatalf("err = %v, want invalid_argument", err)
	}
}

func TestProbeSubmissionSignsInWithXOAUTH2(t *testing.T) {
	config, backend := probeServer(t, "implicit")
	config.AuthType = "oauth2"
	backend.oauthToken = "access-token"
	if err := ProbeSubmission(config, "access-token", nil); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if err := ProbeSubmission(config, "expired-token", nil); err == nil {
		t.Fatal("a refused token passed the probe")
	}
	// The two-step form against go-smtp's own XOAUTH2 handling, which asks with an empty challenge.
	config.TwoStepXOAUTH2 = true
	if err := ProbeSubmission(config, "access-token", nil); err != nil {
		t.Fatalf("two-step probe: %v", err)
	}
}
