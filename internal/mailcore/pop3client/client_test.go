package pop3client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testUser     = "me@example.com"
	testPassword = "s3cret-pass"
)

// fakeServer is a scripted POP3 server on loopback. It records every command line it receives. Tests set its
// fields before the first config() or options() call, which starts it.
type fakeServer struct {
	t        *testing.T
	listener net.Listener
	cert     tls.Certificate
	roots    *x509.CertPool
	implicit bool
	started  sync.Once

	mu       sync.Mutex
	commands []string
	// handle answers one command; it returns the reply lines (without CRLF). A nil reply means the default.
	handle func(state *serverState, command string) []string
	// greeting replaces "+OK ready".
	greeting string
	caps     []string
	messages []fakeMessage
	quitErr  string
	authErr  string
}

type fakeMessage struct {
	uidl string
	body string // CRLF lines, not yet dot-stuffed
}

type serverState struct {
	authed  bool
	user    string
	deleted map[int]bool
}

func newFakeServer(t *testing.T, implicit bool) *fakeServer {
	t.Helper()
	cert, roots := testCertificate(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &fakeServer{
		t: t, listener: listener, cert: cert, roots: roots, implicit: implicit,
		caps: []string{"USER", "UIDL", "TOP", "LOGIN-DELAY 120", "EXPIRE NEVER"},
		messages: []fakeMessage{
			{uidl: "uid-a", body: "Subject: one\r\n\r\nhello\r\n"},
			{uidl: "uid-b", body: "Subject: two\r\n\r\n.starts with a dot\r\n..two dots\r\nend\r\n"},
		},
	}
	if !implicit {
		server.caps = append(server.caps, "STLS")
	}
	t.Cleanup(func() { _ = listener.Close() })
	return server
}

// start serves once the test has configured the server: the fields are written before the goroutine starts, so
// the sessions read them without a race.
func (f *fakeServer) start() { f.started.Do(func() { go f.serve() }) }

func (f *fakeServer) config() Config {
	f.start()
	port := f.listener.Addr().(*net.TCPAddr).Port
	mode := "starttls"
	if f.implicit {
		mode = "implicit"
	}
	return Config{Host: "localhost", Port: port, TLSMode: mode, Username: testUser}
}

func (f *fakeServer) options() Options {
	f.start()
	return Options{Timeout: 5 * time.Second, Roots: f.roots, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, f.listener.Addr().String())
	}}
}

func (f *fakeServer) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.commands...)
}

func (f *fakeServer) serve() {
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			return
		}
		go f.session(conn)
	}
}

func (f *fakeServer) session(raw net.Conn) {
	defer raw.Close()
	var conn net.Conn = raw
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{f.cert}}
	if f.implicit {
		secure := tls.Server(raw, tlsConfig)
		if secure.Handshake() != nil {
			return
		}
		conn = secure
	}
	reader := bufio.NewReader(conn)
	write := func(lines ...string) {
		for _, line := range lines {
			_, _ = conn.Write([]byte(line + "\r\n"))
		}
	}
	greeting := f.greeting
	if greeting == "" {
		greeting = "+OK ready"
	}
	write(greeting)
	state := &serverState{deleted: map[int]bool{}}
	pendingAuth := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		f.mu.Lock()
		f.commands = append(f.commands, line)
		f.mu.Unlock()
		if pendingAuth {
			pendingAuth = false
			decoded, _ := base64.StdEncoding.DecodeString(line)
			if f.authErr != "" || string(decoded) != "\x00"+testUser+"\x00"+testPassword {
				write(orDefault(f.authErr, "-ERR [AUTH] bad credentials for "+testUser))
				continue
			}
			state.authed = true
			write("+OK logged in")
			continue
		}
		if f.handle != nil {
			if reply := f.handle(state, line); reply != nil {
				write(reply...)
				if strings.HasPrefix(line, "STLS") && strings.HasPrefix(reply[0], "+OK") {
					secure := tls.Server(conn, tlsConfig)
					if secure.Handshake() != nil {
						return
					}
					conn = secure
					reader = bufio.NewReader(conn)
				}
				continue
			}
		}
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "CAPA":
			write("+OK capabilities")
			write(f.caps...)
			write(".")
		case "STLS":
			write("+OK begin TLS")
			secure := tls.Server(conn, tlsConfig)
			if secure.Handshake() != nil {
				return
			}
			conn = secure
			reader = bufio.NewReader(conn)
		case "AUTH":
			if strings.EqualFold(arg, "PLAIN") {
				write("+ ")
				pendingAuth = true
			} else {
				write("-ERR unknown mechanism")
			}
		case "USER":
			state.user = arg
			write("+OK")
		case "PASS":
			if f.authErr != "" {
				write(f.authErr)
			} else if state.user == testUser && arg == testPassword {
				state.authed = true
				write("+OK logged in")
			} else {
				write("-ERR invalid password for " + state.user)
			}
		case "STAT":
			write("+OK " + strconv.Itoa(len(f.live(state))) + " 100")
		case "UIDL":
			if arg != "" {
				n, _ := strconv.Atoi(arg)
				if n < 1 || n > len(f.messages) || state.deleted[n] {
					write("-ERR no such message")
				} else {
					write("+OK " + arg + " " + f.messages[n-1].uidl)
				}
				continue
			}
			write("+OK")
			for _, n := range f.live(state) {
				write(strconv.Itoa(n) + " " + f.messages[n-1].uidl)
			}
			write(".")
		case "LIST":
			write("+OK")
			for _, n := range f.live(state) {
				write(strconv.Itoa(n) + " " + strconv.Itoa(len(f.messages[n-1].body)))
			}
			write(".")
		case "RETR", "TOP":
			fields := strings.Fields(arg)
			n, _ := strconv.Atoi(fields[0])
			if n < 1 || n > len(f.messages) || state.deleted[n] {
				write("-ERR no such message")
				continue
			}
			body := f.messages[n-1].body
			if verb == "TOP" {
				header, _, _ := strings.Cut(body, "\r\n\r\n")
				body = header + "\r\n\r\n"
			}
			write("+OK message follows")
			for _, l := range strings.Split(strings.TrimSuffix(body, "\r\n"), "\r\n") {
				if strings.HasPrefix(l, ".") {
					l = "." + l
				}
				write(l)
			}
			write(".")
		case "DELE":
			n, _ := strconv.Atoi(arg)
			state.deleted[n] = true
			write("+OK marked")
		case "RSET":
			state.deleted = map[int]bool{}
			write("+OK")
		case "NOOP":
			write("+OK")
		case "QUIT":
			if f.quitErr != "" {
				write(f.quitErr)
				return
			}
			write("+OK bye")
			return
		default:
			write("-ERR unknown command")
		}
	}
}

func (f *fakeServer) live(state *serverState) []int {
	var numbers []int
	for i := range f.messages {
		if !state.deleted[i+1] {
			numbers = append(numbers, i+1)
		}
	}
	return numbers
}

func orDefault(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

func testCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"}, DNSNames: []string{"localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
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

func dial(t *testing.T, server *fakeServer) *Session {
	t.Helper()
	session, err := Dial(context.Background(), server.config(), testPassword, server.options())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func indexOf(commands []string, prefix string) int {
	for i, command := range commands {
		if strings.HasPrefix(command, prefix) {
			return i
		}
	}
	return -1
}

func TestImplicitTLSLoginReadsCapabilities(t *testing.T) {
	server := newFakeServer(t, true)
	session := dial(t, server)
	caps := session.Capabilities()
	if !caps.Known || !caps.UIDL || !caps.TOP || caps.LoginDelay != 120 || caps.Expire != "NEVER" {
		t.Fatalf("capabilities = %+v", caps)
	}
	commands := server.recorded()
	if indexOf(commands, "USER "+testUser) < 0 || indexOf(commands, "PASS "+testPassword) < 0 {
		t.Fatalf("commands = %q", commands)
	}
	// CAPA again after login: LOGIN-DELAY and EXPIRE may be stated per user only then (RFC 2449 §6.0).
	if last := strings.LastIndex(strings.Join(commands, "\n"), "CAPA"); last < strings.Index(strings.Join(commands, "\n"), "PASS") {
		t.Fatalf("no CAPA after login: %q", commands)
	}
}

func TestSTLSUpgradesBeforeCredentials(t *testing.T) {
	server := newFakeServer(t, false)
	dial(t, server)
	commands := server.recorded()
	stls, user := indexOf(commands, "STLS"), indexOf(commands, "USER")
	if stls < 0 || user < stls {
		t.Fatalf("credentials before STLS: %q", commands)
	}
}

func TestRefusedSTLSNeverSendsCredentials(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps []string
	}{
		{"refused", []string{"USER", "UIDL", "STLS"}},
		{"not advertised", []string{"USER", "UIDL"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newFakeServer(t, false)
			server.caps = tc.caps
			server.handle = func(_ *serverState, command string) []string {
				if command == "STLS" {
					return []string{"-ERR not now"}
				}
				return nil
			}
			_, err := Dial(context.Background(), server.config(), testPassword, server.options())
			if KindOf(err) != KindUnsupported {
				t.Fatalf("err = %v, want unsupported", err)
			}
			if indexOf(server.recorded(), "USER") >= 0 || indexOf(server.recorded(), "PASS") >= 0 {
				t.Fatalf("credentials sent in the clear: %q", server.recorded())
			}
		})
	}
}

func TestUntrustedCertificateIsRefused(t *testing.T) {
	server := newFakeServer(t, true)
	options := server.options()
	options.Roots = x509.NewCertPool()
	_, err := Dial(context.Background(), server.config(), testPassword, options)
	if KindOf(err) != KindTLS {
		t.Fatalf("err = %v, want tls", err)
	}
	if indexOf(server.recorded(), "USER") >= 0 {
		t.Fatal("credentials sent over an untrusted connection")
	}
}

// netEase is what pop.yeah.net, pop.163.com and pop.126.com listed on 2026-12-28.
var netEase = []string{"TOP", "USER", "PIPELINING", "UIDL", "LANG", "UTF8", "SASL PLAIN XOAUTH2", "STLS", "ID"}

// A server that lists both is logged in to with USER/PASS: AUTH PLAIN may be there and refuse a password that is good.
func TestUserPassGoesBeforeAuthPlain(t *testing.T) {
	server := newFakeServer(t, true)
	server.caps = netEase
	server.handle = func(_ *serverState, command string) []string {
		if strings.HasPrefix(command, "AUTH") {
			return []string{"-ERR Unable to log on"}
		}
		return nil
	}
	dial(t, server)
	commands := server.recorded()
	if indexOf(commands, "PASS "+testPassword) < 0 || indexOf(commands, "AUTH PLAIN") >= 0 {
		t.Fatalf("commands = %q", commands)
	}
}

func TestAuthPlainWhereUserIsNotListed(t *testing.T) {
	server := newFakeServer(t, true)
	server.caps = []string{"UIDL", "TOP", "SASL PLAIN LOGIN"}
	dial(t, server)
	commands := server.recorded()
	if indexOf(commands, "AUTH PLAIN") < 0 || indexOf(commands, "USER") >= 0 {
		t.Fatalf("commands = %q", commands)
	}
}

// What is refused before the password went out leaves the other way to be tried, whichever came first.
func TestARefusalUpFrontLeavesTheOtherLogin(t *testing.T) {
	for _, tc := range []struct {
		refused string
		caps    []string
		then    string
	}{
		{"AUTH PLAIN", []string{"UIDL", "TOP", "SASL PLAIN"}, "PASS " + testPassword},
		{"USER " + testUser, netEase, "AUTH PLAIN"},
	} {
		t.Run(tc.refused, func(t *testing.T) {
			server := newFakeServer(t, true)
			server.caps = tc.caps
			server.handle = func(_ *serverState, command string) []string {
				if command == tc.refused {
					return []string{"-ERR disabled"}
				}
				return nil
			}
			dial(t, server)
			if indexOf(server.recorded(), tc.then) < 0 {
				t.Fatalf("no %s after %s was refused: %q", tc.then, tc.refused, server.recorded())
			}
		})
	}
}

// A refused password is sent once, whichever way it went.
func TestARefusedPasswordIsNotSentTwice(t *testing.T) {
	for _, caps := range [][]string{netEase, {"UIDL", "TOP", "SASL PLAIN"}, {"USER", "UIDL", "TOP"}} {
		server := newFakeServer(t, true)
		server.caps = caps
		server.authErr = "-ERR Unable to log on"
		_, err := Dial(context.Background(), server.config(), testPassword, server.options())
		if KindOf(err) != KindAuth {
			t.Fatalf("%q: err = %v, want auth", caps, err)
		}
		if commands := server.recorded(); (indexOf(commands, "PASS "+testPassword) >= 0) == (indexOf(commands, "AUTH PLAIN") >= 0) {
			t.Fatalf("%q: the password was not sent exactly once: %q", caps, commands)
		}
	}
}

func TestLoginErrorsAreClassifiedWithoutServerText(t *testing.T) {
	for _, tc := range []struct {
		reply string
		kind  Kind
		code  string
	}{
		{"-ERR [IN-USE] mailbox locked by another session of " + testUser, KindTemporary, "IN-USE"},
		{"-ERR [LOGIN-DELAY] wait", KindTemporary, "LOGIN-DELAY"},
		{"-ERR [SYS/TEMP] try later", KindTemporary, "SYS/TEMP"},
		{"-ERR [SYS/PERM] account disabled", KindRefused, "SYS/PERM"},
		{"-ERR [AUTH] bad password", KindAuth, "AUTH"},
		{"-ERR invalid password for " + testUser, KindAuth, ""},
	} {
		t.Run(tc.code, func(t *testing.T) {
			server := newFakeServer(t, true)
			server.authErr = tc.reply
			_, err := Dial(context.Background(), server.config(), testPassword, server.options())
			var pop *Error
			if !errors.As(err, &pop) || pop.Kind != tc.kind || pop.Code != tc.code {
				t.Fatalf("err = %#v, want %s [%s]", err, tc.kind, tc.code)
			}
			if text := err.Error(); strings.Contains(text, testUser) || strings.Contains(text, testPassword) ||
				strings.Contains(text, "locked") || strings.Contains(text, "invalid") {
				t.Fatalf("error text leaks the server's words: %q", text)
			}
		})
	}
}

func TestGreetingRefusalIsClassified(t *testing.T) {
	server := newFakeServer(t, true)
	server.greeting = "-ERR [SYS/TEMP] too many connections"
	_, err := Dial(context.Background(), server.config(), testPassword, server.options())
	if KindOf(err) != KindTemporary {
		t.Fatalf("err = %v, want temporary", err)
	}
}

func TestListRetrieveAndTop(t *testing.T) {
	server := newFakeServer(t, true)
	session := dial(t, server)
	messages, err := session.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 || messages[0].UIDL != "uid-a" || messages[1].Number != 2 || messages[1].Size != int64(len(server.messages[1].body)) {
		t.Fatalf("messages = %+v", messages)
	}
	var buffer bytes.Buffer
	if _, err := session.Retrieve(2, "uid-b", &buffer, 1<<20); err != nil {
		t.Fatal(err)
	}
	if buffer.String() != server.messages[1].body {
		t.Fatalf("retrieved %q, want %q (dot-unstuffed)", buffer.String(), server.messages[1].body)
	}
	header, err := session.Top(1, 0, 1<<16)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(header), "Subject: one\r\n") || strings.Contains(string(header), "hello") {
		t.Fatalf("top = %q", header)
	}
	if count, _, err := session.Stat(); err != nil || count != 2 {
		t.Fatalf("stat = %d, %v", count, err)
	}
}

// UIDLs lists with UIDL alone: the official watcher sends nothing that reads the mail.
func TestUIDLsSendsOnlyUIDL(t *testing.T) {
	server := newFakeServer(t, true)
	session := dial(t, server)
	messages, err := session.UIDLs()
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 || messages[0].UIDL != "uid-a" || messages[1].Number != 2 || messages[1].Size != 0 {
		t.Fatalf("messages = %+v", messages)
	}
	for _, command := range server.recorded() {
		if verb := strings.Fields(command)[0]; verb == "LIST" || verb == "TOP" || verb == "RETR" || verb == "DELE" {
			t.Fatalf("UIDLs sent %s", verb)
		}
	}
}

// A header longer than wanted, or a server that sends the message with it, is cut; the session goes on.
func TestTopKeepsTheFirstBytes(t *testing.T) {
	server := newFakeServer(t, true)
	session := dial(t, server)
	header, err := session.Top(1, 0, 15)
	if err != nil || string(header) != "Subject: one\r\n" {
		t.Fatalf("top = %q, %v", header, err)
	}
	if err := session.Noop(); err != nil {
		t.Fatalf("the session ended: %v", err)
	}
}

func TestRetrieveStopsAtLimit(t *testing.T) {
	server := newFakeServer(t, true)
	session := dial(t, server)
	_, err := session.Retrieve(2, "uid-b", &bytes.Buffer{}, 10)
	if KindOf(err) != KindTooLarge {
		t.Fatalf("err = %v, want too_large", err)
	}
	// The rest of the message is still on the wire, so the session is closed rather than reused.
	if err := session.Noop(); KindOf(err) != KindNetwork {
		t.Fatalf("session still usable after an oversized message: %v", err)
	}
}

func TestShiftedMessageNumberTouchesNothing(t *testing.T) {
	server := newFakeServer(t, true)
	session := dial(t, server)
	if _, err := session.Retrieve(1, "uid-b", &bytes.Buffer{}, 0); KindOf(err) != KindMismatch {
		t.Fatalf("retrieve: err = %v, want mismatch", err)
	}
	if err := session.Delete(1, "uid-b"); KindOf(err) != KindMismatch {
		t.Fatalf("delete: err = %v, want mismatch", err)
	}
	if err := session.Delete(9, "uid-z"); KindOf(err) != KindMismatch {
		t.Fatalf("delete of a missing message: err = %v, want mismatch", err)
	}
	for _, command := range server.recorded() {
		if strings.HasPrefix(command, "RETR") || strings.HasPrefix(command, "DELE") {
			t.Fatalf("sent %q for a message number that names another message", command)
		}
	}
}

func TestDeleteChecksUIDLAndCommitsAtQuit(t *testing.T) {
	server := newFakeServer(t, true)
	session := dial(t, server)
	if err := session.Delete(1, "uid-a"); err != nil {
		t.Fatal(err)
	}
	if err := session.Quit(); err != nil {
		t.Fatal(err)
	}
	commands := server.recorded()
	check, dele, quit := indexOf(commands, "UIDL 1"), indexOf(commands, "DELE 1"), indexOf(commands, "QUIT")
	if check < 0 || dele < check || quit < dele {
		t.Fatalf("commands = %q, want UIDL 1, DELE 1, QUIT in order", commands)
	}
	if err := session.Quit(); err == nil {
		t.Fatal("a second Quit succeeded on a closed session")
	}
}

func TestFailedQuitIsAnError(t *testing.T) {
	server := newFakeServer(t, true)
	server.quitErr = "-ERR [SYS/TEMP] could not remove messages"
	session := dial(t, server)
	if err := session.Delete(1, "uid-a"); err != nil {
		t.Fatal(err)
	}
	if err := session.Quit(); KindOf(err) != KindTemporary {
		t.Fatalf("err = %v, want temporary: the deletion did not happen", err)
	}
}

func TestCloseSendsNoQuit(t *testing.T) {
	server := newFakeServer(t, true)
	session := dial(t, server)
	if err := session.Delete(1, "uid-a"); err != nil {
		t.Fatal(err)
	}
	_ = session.Close()
	_ = session.Close()
	time.Sleep(50 * time.Millisecond)
	if indexOf(server.recorded(), "QUIT") >= 0 {
		t.Fatal("Close sent QUIT, which would commit the deletion")
	}
}

func TestListWithoutUIDLIsUnsupported(t *testing.T) {
	server := newFakeServer(t, true)
	server.caps = []string{"USER", "TOP"}
	session := dial(t, server)
	if _, err := session.List(); KindOf(err) != KindUnsupported {
		t.Fatalf("err = %v, want unsupported", err)
	}
}

// A list without an end is a failure after a bounded read, before login as after it.
func TestEndlessListsEnd(t *testing.T) {
	for _, command := range []string{"CAPA", "UIDL"} {
		client, server := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			reader := bufio.NewReader(server)
			if _, err := io.WriteString(server, "+OK ready\r\n"); err != nil {
				return
			}
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				if strings.HasPrefix(line, command) {
					_, _ = io.WriteString(server, "+OK\r\n")
					block := strings.Repeat("1 a\r\n", 10_000)
					for {
						if _, err := io.WriteString(server, block); err != nil {
							return
						}
					}
				}
				_, _ = io.WriteString(server, "-ERR\r\n")
			}
		}()
		s := &Session{conn: client, reader: bufio.NewReader(client), timeout: 5 * time.Second, ctx: t.Context(), stop: func() bool { return true }}
		if err := s.greeting(); err != nil {
			t.Fatal(err)
		}
		most := maxListLines
		if command == "CAPA" {
			most = maxCapabilityLines
		}
		lines, err := s.multiCommand("list", command, most)
		if KindOf(err) != KindTooLarge || lines != nil {
			t.Errorf("%s: %d lines, error %v; want too_large", command, len(lines), err)
		}
		<-done
	}
}

func TestLineBreaksInCredentialsAreRefused(t *testing.T) {
	for _, pair := range [][2]string{{"ann\r\nDELE 1", "secret"}, {"ann", "secret\nDELE 1"}} {
		_, err := Dial(t.Context(), Config{Host: "127.0.0.1", Port: 1, TLSMode: "implicit", Username: pair[0]}, pair[1], Options{})
		if KindOf(err) != KindRefused {
			t.Errorf("got %v, want refused before any connection", err)
		}
	}
}

func TestServerWithoutCAPA(t *testing.T) {
	server := newFakeServer(t, true)
	server.handle = func(_ *serverState, command string) []string {
		if command == "CAPA" {
			return []string{"-ERR unknown command"}
		}
		return nil
	}
	session := dial(t, server)
	if session.Capabilities().Known {
		t.Fatal("capabilities known without CAPA")
	}
	// UIDL is tried when the server never said whether it has it.
	if messages, err := session.List(); err != nil || len(messages) != 2 {
		t.Fatalf("list = %v, %v", messages, err)
	}
}

func TestCancelClosesBlockedCommand(t *testing.T) {
	server := newFakeServer(t, true)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	server.handle = func(_ *serverState, command string) []string {
		if command == "NOOP" {
			<-release
			return []string{"+OK"}
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	session, err := Dial(ctx, server.config(), testPassword, server.options())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	done := make(chan error, 1)
	go func() { done <- session.Noop() }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if KindOf(err) != KindNetwork || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want a cancelled network error", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelling the context did not end the blocked command")
	}
}

func TestResponseCode(t *testing.T) {
	for line, want := range map[string]string{
		"-ERR [IN-USE] busy":     "IN-USE",
		"-ERR [sys/temp] later":  "SYS/TEMP",
		"-ERR no code":           "",
		"-ERR [bad code!] x":     "",
		"-ERR [AUTH]":            "AUTH",
		"-ERR [SYS/PERM/X] gone": "SYS/PERM/X",
	} {
		if got := responseCode([]byte(line)); got != want {
			t.Errorf("responseCode(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestInvalidConfigIsRefused(t *testing.T) {
	for _, config := range []Config{
		{Host: "", Port: 995, TLSMode: "implicit", Username: "u"},
		{Host: "h", Port: 995, TLSMode: "plain", Username: "u"},
		{Host: "h", Port: 0, TLSMode: "implicit", Username: "u"},
	} {
		if _, err := Dial(context.Background(), config, "p", Options{}); KindOf(err) != KindRefused {
			t.Errorf("Dial(%+v) = %v, want refused", config, err)
		}
	}
}
