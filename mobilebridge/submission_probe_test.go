package mobilebridge

import (
	"crypto/tls"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"strings"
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
	if !errors.As(err, &bridge) || bridge.Code != CodeAuthFailed {
		t.Fatalf("err = %v, want auth_failed", err)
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
