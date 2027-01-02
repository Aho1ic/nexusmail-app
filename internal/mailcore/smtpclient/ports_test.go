package smtpclient

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"
)

// mailHost is a submission server with its two standard ports, each of which a test can block in its own way. It keeps
// what was dialled and what arrived.
type mailHost struct {
	t     *testing.T
	roots *x509.CertPool
	ports map[string]func(ctx context.Context) (net.Conn, error)

	mu       sync.Mutex
	dialled  []string
	names    []string
	received int
	refuse   error
	dropData bool
}

func newMailHost(t *testing.T) *mailHost {
	t.Helper()
	certificate, roots := serverCertificate(t)
	host := &mailHost{t: t, roots: roots}
	config := &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	host.ports = map[string]func(context.Context) (net.Conn, error){"465": host.serve(config, true), "587": host.serve(config, false)}
	return host
}

func (h *mailHost) serve(config *tls.Config, implicit bool) func(context.Context) (net.Conn, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		h.t.Fatal(err)
	}
	address := listener.Addr().String()
	server := gosmtp.NewServer(h)
	server.ReadTimeout, server.WriteTimeout = 5*time.Second, 5*time.Second
	if implicit {
		listener = tls.NewListener(listener, config)
	} else {
		server.TLSConfig = config
	}
	go func() { _ = server.Serve(listener) }()
	h.t.Cleanup(func() { _ = server.Close(); _ = listener.Close() })
	return func(ctx context.Context) (net.Conn, error) { return (&net.Dialer{}).DialContext(ctx, "tcp", address) }
}

func refused(context.Context) (net.Conn, error) { return nil, errors.New("connection refused") }

// silent takes the connection and says nothing, as a proxy does for a port its exit blocks. closed is closed once the
// client has hung up.
func silent(closed chan<- struct{}) func(context.Context) (net.Conn, error) {
	return func(context.Context) (net.Conn, error) {
		near, far := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, far); close(closed) }()
		return near, nil
	}
}

// says takes the connection, says one line in the clear, or over TLS, and hangs up when the client has answered.
func says(line string, config *tls.Config) func(context.Context) (net.Conn, error) {
	return func(context.Context) (net.Conn, error) {
		near, far := net.Pipe()
		go func() {
			defer far.Close()
			var conn net.Conn = far
			if config != nil {
				conn = tls.Server(far, config)
			}
			_, _ = io.WriteString(conn, line)
			_, _ = bufio.NewReader(conn).ReadString('\n')
		}()
		return near, nil
	}
}

func (h *mailHost) client() *Client {
	client := NewWithRoots(3*time.Second, h.roots, WithDialContext(func(ctx context.Context, _, address string) (net.Conn, error) {
		_, port, _ := net.SplitHostPort(address)
		h.mu.Lock()
		h.dialled = append(h.dialled, port)
		dial := h.ports[port]
		h.mu.Unlock()
		if dial == nil {
			return nil, errors.New("no such port")
		}
		return dial(ctx)
	}))
	client.headStart = 50 * time.Millisecond
	return client
}

// config is the server under a name of the test's own, because what is remembered about a server outlives the test.
func (h *mailHost) config(port int, mode string) Config {
	h.t.Cleanup(func() { openedBy.Delete(configuredServer{"localhost", Endpoint{port, mode}}) })
	return Config{Host: "localhost", Port: port, TLSMode: mode, Username: "sender@example.com"}
}

func (h *mailHost) send(client *Client, config Config) error {
	return client.Send(context.Background(), config, Credential{Password: "secret"}, "sender@example.com", []string{"to@example.com"}, 9, strings.NewReader("a: b\r\n\r\nc"))
}

func (h *mailHost) dials() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.dialled)
}

func (h *mailHost) NewSession(conn *gosmtp.Conn) (gosmtp.Session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.names = append(h.names, conn.Hostname())
	return &hostSession{host: h, conn: conn}, nil
}

type hostSession struct {
	host *mailHost
	conn *gosmtp.Conn
}

func (s *hostSession) AuthMechanisms() []string { return []string{"PLAIN"} }
func (s *hostSession) Auth(string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(_, _, _ string) error { return s.host.refuse }), nil
}
func (s *hostSession) Mail(string, *gosmtp.MailOptions) error { return nil }
func (s *hostSession) Rcpt(string, *gosmtp.RcptOptions) error { return nil }
func (s *hostSession) Reset()                                 {}
func (s *hostSession) Logout() error                          { return nil }
func (s *hostSession) Data(reader io.Reader) error {
	_, err := io.Copy(io.Discard, reader)
	s.host.mu.Lock()
	s.host.received++
	drop := s.host.dropData
	s.host.mu.Unlock()
	if drop {
		_ = s.conn.Conn().Close()
	}
	return err
}

func serverCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"}, DNSNames: []string{"localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, roots
}

func TestABlockedPortIsPassedByForTheOtherStandardOne(t *testing.T) {
	for _, c := range []struct {
		mode    string
		port    int
		blocked string
	}{{"implicit", 465, "465"}, {"starttls", 587, "587"}} {
		for name, block := range map[string]func(context.Context) (net.Conn, error){
			"refused": refused, "silent": silent(make(chan struct{})), "hangs up": says("", nil),
		} {
			t.Run(c.blocked+" "+name, func(t *testing.T) {
				host := newMailHost(t)
				host.ports[c.blocked] = block
				client, config := host.client(), host.config(c.port, c.mode)
				if err := host.send(client, config); err != nil {
					t.Fatalf("send: %v", err)
				}
				if got := host.dials(); host.received != 1 || len(got) != 2 || got[0] != c.blocked {
					t.Fatalf("received %d messages over %q, want one, with the configured port tried first", host.received, got)
				}
				// The next one does not wait for the blocked port again, and a login check goes the same way.
				if err := client.Check(context.Background(), config, Credential{Password: "secret"}); err != nil {
					t.Fatalf("check: %v", err)
				}
				if got := host.dials(); len(got) != 3 || got[2] == c.blocked {
					t.Fatalf("dialled %q, want the port that worked before, first", got)
				}
			})
		}
	}
}

func TestEachServerHasItsOwnSecondPort(t *testing.T) {
	tls465, tls994, starttls587 := Endpoint{465, "implicit"}, Endpoint{994, "implicit"}, Endpoint{587, "starttls"}
	none := Endpoint{}
	for _, c := range []struct {
		host     string
		at, want Endpoint
	}{
		{"smtp.qq.com", tls465, starttls587}, {"smtp.mail.me.com", starttls587, tls465},
		{"smtp.163.com", tls465, tls994}, {"SMTP.qiye.163.com", tls994, tls465}, {"smtp.yeah.net", tls465, tls994},
		{"smtp.163.com", starttls587, none}, {"smtp.not163.com", tls465, starttls587}, {"smtp.qq.com", tls994, none},
		{"smtp.example.com", Endpoint{465, "starttls"}, none}, {"smtp.example.com", Endpoint{25, "starttls"}, none},
	} {
		if got, ok := otherEndpoint(c.host, c.at); got != c.want || ok != (c.want != none) {
			t.Errorf("%s %v: other = %v, want %v", c.host, c.at, got, c.want)
		}
	}
}

func TestTheRememberedPortIsGivenUpWhenItIsTheBlockedOne(t *testing.T) {
	host := newMailHost(t)
	open := host.ports["465"]
	host.ports["465"] = refused
	client, config := host.client(), host.config(465, "implicit")
	if err := host.send(client, config); err != nil {
		t.Fatal(err)
	}
	host.ports["465"], host.ports["587"] = open, refused
	for range 2 {
		if err := host.send(client, config); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := host.dials(), []string{"465", "587", "587", "465", "465"}; !slices.Equal(got, want) {
		t.Fatalf("dialled %q, want %q", got, want)
	}
}

func TestTheAttemptThatComesTooLateIsClosed(t *testing.T) {
	host, closed := newMailHost(t), make(chan struct{})
	host.ports["465"] = silent(closed)
	if err := host.send(host.client(), host.config(465, "implicit")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("the connection to the blocked port stayed open")
	}
}

// Whatever the server itself says is final: the other port leads to the same server, and a message it may have must not
// be offered again.
func TestAnAnswerIsNotTakenForABlockedPort(t *testing.T) {
	stranger, _ := serverCertificate(t)
	for _, c := range []struct {
		name, stage string
		code        int
		unknown     bool
		prepare     func(*mailHost)
	}{
		{"refused login", "auth", 535, false, func(h *mailHost) { h.refuse = &gosmtp.SMTPError{Code: 535, Message: "no"} }},
		{"lost after the message", "data-commit", 0, true, func(h *mailHost) { h.dropData = true }},
		{"refused greeting", "hello", 554, false, func(h *mailHost) {
			certificate, roots := serverCertificate(t)
			h.roots = roots
			h.ports["465"] = says("554 5.7.1 your network is blocked\r\n", &tls.Config{Certificates: []tls.Certificate{certificate}})
		}},
		{"another's certificate", "connect", 0, false, func(h *mailHost) {
			h.ports["465"] = says("220 hello\r\n", &tls.Config{Certificates: []tls.Certificate{stranger}})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			host := newMailHost(t)
			c.prepare(host)
			client := host.client()
			client.headStart = time.Minute
			var delivery *DeliveryError
			if err := host.send(client, host.config(465, "implicit")); !errors.As(err, &delivery) ||
				delivery.Stage != c.stage || delivery.Code != c.code || delivery.Unknown != c.unknown {
				t.Fatalf("err = %#v, want stage %s code %d", err, c.stage, c.code)
			}
			if got := host.dials(); !slices.Equal(got, []string{"465"}) {
				t.Fatalf("dialled %q, want the configured port only", got)
			}
		})
	}
}

func TestOnePortAndOtherPortsHaveNoSecondWay(t *testing.T) {
	host := newMailHost(t)
	host.ports["465"] = refused
	config := host.config(465, "implicit")
	config.OnePort = true
	for _, config := range []Config{config, host.config(2465, "implicit"), host.config(465, "starttls")} {
		var delivery *DeliveryError
		if err := host.send(host.client(), config); !errors.As(err, &delivery) || delivery.Stage != "connect" {
			t.Fatalf("err = %v, want a failure to connect", err)
		}
	}
	if got := host.dials(); !slices.Equal(got, []string{"465", "2465", "465"}) {
		t.Fatalf("dialled %q", got)
	}
}

func TestWhenBothPortsAreBlockedTheConfiguredOneIsReported(t *testing.T) {
	host := newMailHost(t)
	own := errors.New("configured port")
	host.ports["587"] = func(context.Context) (net.Conn, error) { return nil, own }
	host.ports["465"] = says("", nil)
	if err := host.send(host.client(), host.config(587, "starttls")); !errors.Is(err, own) {
		t.Fatalf("err = %v, want what happened at the configured port", err)
	}
	// A refusal from the server says more than the silence of the port.
	host.ports["465"] = refused
	host.ports["587"] = says("421 4.3.2 too many connections\r\n", nil)
	var delivery *DeliveryError
	if err := host.send(host.client(), host.config(465, "implicit")); !errors.As(err, &delivery) || delivery.Code != 421 || !delivery.Temporary {
		t.Fatalf("err = %#v, want the server's 421", err)
	}
	var refusal *gosmtp.SMTPError
	if !errors.As(delivery, &refusal) || refusal.EnhancedCode != (gosmtp.EnhancedCode{4, 3, 2}) {
		t.Fatalf("refusal = %#v, want its enhanced code", refusal)
	}
}

func TestCancellingStopsBothAttempts(t *testing.T) {
	host := newMailHost(t)
	first, second := make(chan struct{}), make(chan struct{})
	host.ports["465"], host.ports["587"] = silent(first), silent(second)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := host.client().Check(ctx, host.config(465, "implicit"), Credential{Password: "secret"}); err == nil {
		t.Fatal("a check without a server passed")
	}
	for _, closed := range []chan struct{}{first, second} {
		select {
		case <-closed:
		case <-time.After(3 * time.Second):
			t.Fatal("a connection stayed open")
		}
	}
}

func TestTheClientCallsItselfByItsOwnName(t *testing.T) {
	host := newMailHost(t)
	if err := host.send(host.client(), host.config(465, "implicit")); err != nil {
		t.Fatal(err)
	}
	if err := host.send(host.client(), host.config(587, "starttls")); err != nil {
		t.Fatal(err)
	}
	// Once over TLS from the first byte; before and after STARTTLS.
	if len(host.names) < 2 || slices.ContainsFunc(host.names, func(name string) bool { return name != ClientName }) {
		t.Fatalf("EHLO names = %q, want %q", host.names, ClientName)
	}
}

func TestWordsBetweenSTARTTLSAndTheHandshakeAreRefused(t *testing.T) {
	near, far := net.Pipe()
	defer near.Close()
	go func() {
		defer far.Close()
		lines := bufio.NewReader(far)
		_, _ = io.WriteString(far, "220 hello\r\n")
		_, _ = lines.ReadString('\n')
		_, _ = io.WriteString(far, "250-mail.example.com\r\n250-SIZE 1000\r\n250 starttls\r\n")
		_, _ = lines.ReadString('\n')
		_, _ = io.WriteString(far, "220 go ahead\r\n250 injected\r\n")
	}()
	if _, err := startTLS(context.Background(), near, &tls.Config{ServerName: "localhost"}); err == nil || !strings.Contains(err.Error(), "between STARTTLS") {
		t.Fatalf("err = %v, want the words before the handshake refused", err)
	}
}
