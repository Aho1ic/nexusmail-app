package smtpclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"

	"nexusmail/internal/mailcore/mailtls"
)

// ClientName is what the client calls itself in EHLO. RFC 5321 (4.1.1.1) wants a full domain name there, and some
// servers refuse "localhost", or a name DNS does not know. It is the same for everybody, like Apple Mail's
// "smtpclient.apple": the device's own name or address would say something about the person.
const ClientName = "nexusmail.cn"

// Endpoint is one way into a submission server.
type Endpoint struct {
	Port    int
	TLSMode string
}

// otherEndpoint is the second way into the same submission server: TLS from the first byte on 465 and STARTTLS on 587
// (RFC 8314, 3.3), except at NetEase, whose servers have 994 and no 587. A server on any other port has none that
// could be guessed.
func otherEndpoint(host string, at Endpoint) (Endpoint, bool) {
	second := Endpoint{587, "starttls"}
	if isNetEase(host) {
		second = Endpoint{994, "implicit"}
	}
	switch first := (Endpoint{465, "implicit"}); at {
	case first:
		return second, true
	case second:
		return first, true
	}
	return Endpoint{}, false
}

// isNetEase is by the server and not by the account's preset: company mail on a domain of its own uses them too
// (smtp.qiye.163.com, smtp.ym.163.com).
func isNetEase(host string) bool {
	host = strings.ToLower(host)
	for _, domain := range []string{"163.com", "126.com", "yeah.net", "188.com"} {
		if strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

// defaultHeadStart is how long the configured port has before the other one is tried beside it. A proxy or a hotel
// network often takes the connection to a port it blocks and then says nothing, which would hold a send for the whole
// timeout.
const defaultHeadStart = 5 * time.Second

// openedBy remembers, for the rest of the process, the configured servers whose other port is the one that logged in
// here, so that the next send does not wait for the blocked one first. The account's settings stay as they are: they
// reach the person's other devices, whose networks may block nothing.
var openedBy sync.Map // configuredServer → Endpoint

type configuredServer struct {
	host string
	at   Endpoint
}

// conversation is an SMTP conversation that has come as far as EHLO, over TLS where the mode asks for it.
type conversation struct {
	client *gosmtp.Client
	conn   *phaseConn
	at     Endpoint
	ctx    context.Context
	cancel context.CancelFunc
	stop   func() bool
}

func (t *conversation) close() {
	t.stop()
	_ = t.conn.Conn.Close()
	t.cancel()
}

// phase gives what comes next its own time, within the caller's.
func (t *conversation) phase(window time.Duration) {
	deadline := time.Now().Add(window)
	if until, ok := t.ctx.Deadline(); ok && until.Before(deadline) {
		deadline = until
	}
	t.conn.mu.Lock()
	t.conn.deadline = deadline
	_ = t.conn.Conn.SetDeadline(deadline)
	t.conn.mu.Unlock()
}

// Check logs in to the server and quits: nothing is sent. It goes the same way as Send, so a login that passes here
// is one Send will make too. Its failures are Send's, at most as far as the stage "auth".
func (c *Client) Check(ctx context.Context, config Config, credential Credential) error {
	talk, err := c.login(ctx, config, credential)
	if err != nil {
		return err
	}
	talk.phase(c.timeout)
	_ = talk.client.Quit()
	talk.close()
	return nil
}

// login returns a conversation the server has accepted the login of. Nothing of a message has been said in it, or in
// any other opened on the way.
func (c *Client) login(ctx context.Context, config Config, credential Credential) (*conversation, error) {
	talk, err := c.loginOnce(ctx, config, credential)
	if config.XOAUTH2TwoStep && config.AuthType == "oauth2" && ctx.Err() == nil && TwoStepXOAUTH2Unsupported(err) {
		// Once more on a fresh connection, with the response on the AUTH line.
		config.XOAUTH2TwoStep = false
		return c.loginOnce(ctx, config, credential)
	}
	return talk, err
}

func (c *Client) loginOnce(ctx context.Context, config Config, credential Credential) (*conversation, error) {
	talk, err := c.reach(ctx, config)
	if err != nil {
		return nil, err
	}
	var auth sasl.Client
	if config.AuthType == "oauth2" {
		auth = NewXOAUTH2ClientFor(config, credential.AccessToken)
	} else if !talk.client.SupportsAuth("LOGIN") && (talk.at.TLSMode == "implicit" || talk.at.TLSMode == "starttls") && talk.client.SupportsAuth("PLAIN") {
		auth = sasl.NewPlainClient("", config.Username, credential.Password)
	} else {
		auth = sasl.NewLoginClient(config.Username, credential.Password)
	}
	talk.phase(c.timeout)
	if err := talk.client.Auth(auth); err != nil {
		talk.close()
		return nil, classify("auth", err, false)
	}
	configured := configuredServer{config.Host, Endpoint{config.Port, config.TLSMode}}
	if talk.at == configured.at {
		openedBy.Delete(configured)
	} else {
		openedBy.Store(configured, talk.at)
	}
	return talk, nil
}

// reach opens the conversation at the configured port or, when the network does not let that one through, at the
// other port of the same server, which has to show the same certificate. The one that reaches EHLO first is
// used. This is the only place a send changes its port: nothing but EHLO has been said, so nothing can go out twice.
func (c *Client) reach(ctx context.Context, config Config) (*conversation, error) {
	ways := []Endpoint{{config.Port, config.TLSMode}}
	if other, ok := otherEndpoint(config.Host, ways[0]); ok && !config.OnePort {
		ways = append(ways, other)
		if known, ok := openedBy.Load(configuredServer{config.Host, ways[0]}); ok && known == other {
			ways[0], ways[1] = ways[1], ways[0]
		}
	}
	type arrival struct {
		way  int
		talk *conversation
		err  error
	}
	arrivals := make(chan arrival, len(ways))
	cancels := make([]context.CancelFunc, 0, len(ways))
	try := func() {
		way := len(cancels)
		attempt, cancel := context.WithCancel(ctx)
		cancels = append(cancels, cancel)
		go func() {
			talk, err := c.open(attempt, cancel, config.Host, ways[way])
			arrivals <- arrival{way, talk, err}
		}()
	}
	// leave ends the attempts still on their way; each closes its own socket, and one that arrives all the same is
	// closed here.
	leave := func(waiting, except int) {
		for way, cancel := range cancels {
			if way != except {
				cancel()
			}
		}
		if waiting > 0 {
			go func() {
				for range waiting {
					if late := <-arrivals; late.talk != nil {
						late.talk.close()
					}
				}
			}()
		}
	}
	try()
	waiting := 1
	headStart := time.NewTimer(c.headStart)
	defer headStart.Stop()
	failures := make([]error, len(ways))
	for {
		select {
		case <-headStart.C:
			if len(cancels) < len(ways) {
				try()
				waiting++
			}
		case first := <-arrivals:
			waiting--
			if first.err == nil {
				leave(waiting, first.way)
				return first.talk, nil
			}
			failures[first.way] = first.err
			if first.way == 0 && !portBlocked(first.err) {
				// The server itself answered, or somebody else did in its place: another port is no way around that.
				leave(waiting, -1)
				return nil, first.err
			}
			if len(cancels) < len(ways) && ctx.Err() == nil {
				try()
				waiting++
			}
			if waiting == 0 {
				leave(0, -1)
				return nil, worstFailure(failures, slices.Index(ways, Endpoint{config.Port, config.TLSMode}))
			}
		}
	}
}

// worstFailure picks what to report when no port led to the server: its own refusal if it gave one, and otherwise what
// happened at the configured port, which is the one the person knows.
func worstFailure(failures []error, configured int) error {
	for _, err := range failures {
		var delivery *DeliveryError
		if errors.As(err, &delivery) && delivery.Code != 0 {
			return err
		}
	}
	if failures[configured] != nil {
		return failures[configured]
	}
	return failures[0] // stopped before the configured port had its turn
}

// portBlocked is whether a conversation ended without a word from the server, as it does where a network or a proxy
// blocks the port. A certificate that is not the server's is no such case.
func portBlocked(err error) bool {
	var delivery *DeliveryError
	var certificate *tls.CertificateVerificationError
	return errors.As(err, &delivery) && delivery.Code == 0 && !errors.As(err, &certificate)
}

// open connects to one port and goes as far as EHLO. cancel ends ctx and belongs to the conversation from here on.
func (c *Client) open(ctx context.Context, cancel context.CancelFunc, host string, at Endpoint) (*conversation, error) {
	dial := c.dialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: c.timeout}).DialContext
	}
	dialCtx, dialed := context.WithTimeout(ctx, c.timeout)
	conn, err := dial(dialCtx, "tcp", net.JoinHostPort(host, strconv.Itoa(at.Port)))
	dialed()
	if err != nil {
		cancel()
		return nil, classify("connect", err, false)
	}
	talk := &conversation{conn: &phaseConn{Conn: conn}, at: at, ctx: ctx, cancel: cancel}
	// Closing the actual socket, rather than setting a deadline that a protocol library can reset, reaches TLS,
	// greeting, AUTH, DATA and QUIT alike.
	talk.stop = context.AfterFunc(ctx, func() { _ = conn.Close() })
	talk.phase(c.timeout)
	client, stage, err := greet(ctx, talk.conn, at.TLSMode, mailtls.ClientConfig(host, c.roots))
	if err != nil {
		talk.close()
		return nil, classify(stage, err, false)
	}
	client.CommandTimeout = c.timeout
	client.SubmissionTimeout = c.timeout * commitTimeoutFactor
	talk.client = client
	return talk, nil
}

// greet takes a connection to EHLO under TLS and names the stage it failed at: "connect" for TLS from the first byte,
// "starttls" for everything up to the end of the handshake STARTTLS asks for, "hello" for the greeting and EHLO.
func greet(ctx context.Context, conn net.Conn, tlsMode string, config *tls.Config) (*gosmtp.Client, string, error) {
	switch tlsMode {
	case "implicit":
		secure := tls.Client(conn, config)
		if err := secure.HandshakeContext(ctx); err != nil {
			return nil, "connect", err
		}
		conn = secure
	case "starttls":
		secure, err := startTLS(ctx, conn, config)
		if err != nil {
			return nil, "starttls", err
		}
		conn = secure
	}
	client := gosmtp.NewClient(conn)
	if err := client.Hello(ClientName); err != nil {
		return nil, "hello", err
	}
	return client, "", nil
}

// maxPlainBytes bounds what a server may say before TLS.
const maxPlainBytes = 64 << 10

// startTLS does the part of the conversation before TLS. go-smtp would do it too, but always calls itself
// "localhost" there.
func startTLS(ctx context.Context, conn net.Conn, config *tls.Config) (net.Conn, error) {
	plain := textproto.NewReader(bufio.NewReader(io.LimitReader(conn, maxPlainBytes)))
	if _, err := readReply(plain, 220); err != nil {
		return nil, err
	}
	if _, err := io.WriteString(conn, "EHLO "+ClientName+"\r\n"); err != nil {
		return nil, err
	}
	offered, err := readReply(plain, 250)
	if err != nil {
		return nil, err
	}
	// The first line is the server's name; each other one is an extension.
	_, extensions, _ := strings.Cut(offered, "\n")
	supported := false
	for line := range strings.SplitSeq(extensions, "\n") {
		supported = supported || strings.EqualFold(strings.TrimSpace(line), "STARTTLS")
	}
	if !supported {
		return nil, errors.New("smtp: server does not support STARTTLS")
	}
	if _, err := io.WriteString(conn, "STARTTLS\r\n"); err != nil {
		return nil, err
	}
	if _, err := readReply(plain, 220); err != nil {
		return nil, err
	}
	if plain.R.Buffered() > 0 {
		// Whatever came before the handshake would otherwise pass for something said under TLS (RFC 3207, 6).
		return nil, errors.New("smtp: data between STARTTLS and the handshake")
	}
	secure := tls.Client(conn, config)
	if err := secure.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	// The server greets once, before TLS, and go-smtp begins with the greeting.
	return &greetedConn{Conn: secure, greeting: strings.NewReader("220 STARTTLS\r\n")}, nil
}

// greetedConn hands out a greeting before what the connection itself says.
type greetedConn struct {
	net.Conn
	greeting *strings.Reader
}

func (c *greetedConn) Read(p []byte) (int, error) {
	if c.greeting.Len() > 0 {
		return c.greeting.Read(p)
	}
	return c.Conn.Read(p)
}

var enhancedCode = regexp.MustCompile(`^([245])\.(\d{1,3})\.(\d{1,3})(?: |$)`)

// readReply reads one reply. Any other status than the expected one is a *gosmtp.SMTPError, as go-smtp reports it.
func readReply(reader *textproto.Reader, expected int) (string, error) {
	_, text, err := reader.ReadResponse(expected)
	var refusal *textproto.Error
	if !errors.As(err, &refusal) {
		return text, err
	}
	reply := &gosmtp.SMTPError{Code: refusal.Code, EnhancedCode: gosmtp.EnhancedCodeNotSet, Message: refusal.Msg}
	if parts := enhancedCode.FindStringSubmatch(refusal.Msg); parts != nil {
		_, _ = fmt.Sscan(strings.Join(parts[1:], " "), &reply.EnhancedCode[0], &reply.EnhancedCode[1], &reply.EnhancedCode[2])
	}
	return "", reply
}
