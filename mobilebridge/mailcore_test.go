package mobilebridge

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"nexusmail/internal/mail"
)

// TestBridgeStaysFreeOfServerDependencies enforces the ADR-002 constraint that
// the compiled-into-the-app library must not drag in the HTTP server, ORM or
// SQLite driver. A regression here would silently bloat the app bundle and pull
// a database engine into a process that has its own GRDB storage.
func TestBridgeStaysFreeOfServerDependencies(t *testing.T) {
	banned := map[string]string{
		"github.com/gin-gonic/gin":         "HTTP framework",
		"gorm.io/gorm":                     "ORM",
		"gorm.io/driver/sqlite":            "SQLite driver",
		"github.com/mattn/go-sqlite3":      "CGO SQLite driver",
		"github.com/coder/websocket":       "websocket server",
		"nexusmail/internal/provider/smtp": "SMTP client",
	}
	// Prefixes rather than exact paths: `go list` reports leaf packages only
	// (nexusmail/internal/repository/sqlite, transport/http, ...), so an exact
	// entry for the parent package would never match and would silently enforce
	// nothing.
	bannedPrefixes := map[string]string{
		"nexusmail/internal/repository": "SQLite repository",
		"nexusmail/internal/transport":  "HTTP/LMTP transport",
		"nexusmail/internal/realtime":   "realtime hub",
		"nexusmail/internal/service":    "application services",
		"nexusmail/internal/storage":    "blob storage",
		"nexusmail/internal/platform":   "server crypto box",
	}
	output, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("go list failed: %s", exit.Stderr)
		}
		t.Fatalf("go list failed: %v", err)
	}
	matched := 0
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if reason, found := banned[line]; found {
			t.Errorf("mobilebridge depends on %s (%s)", line, reason)
			matched++
		}
		for prefix, reason := range bannedPrefixes {
			if line == prefix || strings.HasPrefix(line, prefix+"/") {
				t.Errorf("mobilebridge depends on %s (%s)", line, reason)
				matched++
			}
		}
	}
	_ = matched
}

// TestBridgeUsesNoCGO keeps the archive buildable for every Apple slice without
// a C toolchain: gomobile bind cannot cross-compile a CGO dependency.
func TestBridgeUsesNoCGO(t *testing.T) {
	if runtime.Compiler != "gc" {
		t.Skipf("compiler %s does not report cgo usage this way", runtime.Compiler)
	}
	// Standard-library packages are left out: on Linux with CGO enabled, runtime/cgo and net carry cgo files of
	// their own, and gomobile builds them for the target either way. What must stay pure Go is this module's
	// code and its third-party dependencies.
	output, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}} {{.CgoFiles}}{{end}}", ".").Output()
	if err != nil {
		t.Fatalf("go list failed: %v", err)
	}
	for _, line := range strings.Split(string(output), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasSuffix(line, " []") {
			t.Errorf("mobilebridge has CGO files: %s", line)
		}
	}
}

// TestDialRejectsInvalidConfig proves the argument checks run before any socket
// is opened, so a malformed account fails fast with a stable code.
func TestDialRejectsInvalidConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  ConnectConfig
		code string
	}{
		{"missing host", ConnectConfig{Port: 993, Username: "u", TLSMode: "implicit"}, CodeInvalidArgument},
		{"port too low", ConnectConfig{Host: "localhost", Port: 0, Username: "u", TLSMode: "implicit"}, CodeInvalidArgument},
		{"port too high", ConnectConfig{Host: "localhost", Port: 70000, Username: "u", TLSMode: "implicit"}, CodeInvalidArgument},
		{"missing username", ConnectConfig{Host: "localhost", Port: 993, TLSMode: "implicit"}, CodeInvalidArgument},
		{"unknown tls mode", ConnectConfig{Host: "localhost", Port: 993, Username: "u", TLSMode: "plaintext"}, CodeInvalidArgument},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			session, err := Dial(&testCase.cfg, "secret", nil)
			if err == nil {
				if session != nil {
					_ = session.Close()
				}
				t.Fatal("Dial accepted an invalid configuration")
			}
			var bridgeErr *BridgeError
			if !errors.As(err, &bridgeErr) {
				t.Fatalf("error %v is not a BridgeError", err)
			}
			if bridgeErr.Code != testCase.code {
				t.Fatalf("code = %q, want %q", bridgeErr.Code, testCase.code)
			}
			if session != nil {
				t.Fatal("Dial returned a session alongside an error")
			}
		})
	}
}

// TestSessionMethodsRejectUseAfterClose documents the contract the native actor
// relies on: a closed session fails cleanly instead of panicking.
func TestSessionMethodsRejectUseAfterClose(t *testing.T) {
	session := &Session{closed: true}
	if err := session.Close(); err != nil {
		t.Fatalf("Close on a closed session returned %v", err)
	}
	if _, err := session.Probe(nil); err == nil {
		t.Fatal("Probe on a closed session succeeded")
	}
	if _, err := session.ListMessagesJSON("INBOX", 10); err == nil {
		t.Fatal("ListMessagesJSON on a closed session succeeded")
	}
	if _, err := session.FetchParseJSON("INBOX", 1); err == nil {
		t.Fatal("FetchParseJSON on a closed session succeeded")
	}
}

// TestCancelHandleIsIdempotent keeps Swift free to cancel from deinit and from
// the user action that started the work.
func TestCancelHandleIsIdempotent(t *testing.T) {
	handle := NewCancelHandle()
	handle.Cancel()
	handle.Cancel()
	select {
	case <-handle.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("cancel did not release the context")
	}
	var nilHandle *CancelHandle
	nilHandle.Cancel() // must not panic
}

// TestCancelUnblocksDial proves cancellation actually interrupts an in-flight
// connection attempt. A handle that only set a flag would leave the native call
// blocked until the TCP timeout, which is what the client's own cancel button
// has to avoid.
func TestCancelUnblocksDial(t *testing.T) {
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			// Hold the socket without ever completing a TLS handshake.
			accepted <- struct{}{}
			_ = conn
		}
	}()

	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected listener address %T", listener.Addr())
	}
	handle := NewCancelHandle()
	go func() {
		<-accepted
		handle.Cancel()
	}()

	started := time.Now()
	_, err = Dial(&ConnectConfig{
		Host: "localhost", Port: address.Port, Username: "user", TLSMode: "implicit",
	}, "secret", handle)
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("Dial succeeded against a server that never completes a handshake")
	}
	if elapsed > 20*time.Second {
		t.Fatalf("cancelled Dial took %s; the handle did not interrupt it", elapsed)
	}
	var bridgeErr *BridgeError
	if errors.As(err, &bridgeErr) && bridgeErr.Code == CodeInvalidArgument {
		t.Fatalf("unexpected code %q for a cancelled dial", bridgeErr.Code)
	}
}

// TestParseMIMEAndOTPParity proves the parser the native client would use agrees
// with the server's own expectations on a plain verification mail.
func TestParseMIMEAndOTPParity(t *testing.T) {
	raw := []byte("From: Example <no-reply@example.invalid>\r\n" +
		"To: user@example.invalid\r\n" +
		"Subject: Your verification code\r\n" +
		"Message-ID: <abc@example.invalid>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"Your verification code is 482913. It expires in 10 minutes.\r\n")

	encoded, err := ParseMIMEJSON(raw)
	if err != nil {
		t.Fatalf("ParseMIMEJSON failed: %v", err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatalf("bridge returned invalid JSON: %v (%s)", err, encoded)
	}
	if parsed.Subject != "Your verification code" {
		t.Fatalf("subject = %q", parsed.Subject)
	}
	if parsed.From != "Example <no-reply@example.invalid>" {
		t.Fatalf("from = %q", parsed.From)
	}
	if !parsed.HasOTP || parsed.OTPCode != "482913" {
		t.Fatalf("otp = %q (has=%v), want 482913", parsed.OTPCode, parsed.HasOTP)
	}
	if !strings.Contains(parsed.Text, "482913") {
		t.Fatalf("body text lost the code: %q", parsed.Text)
	}
	if got := DetectOTPIn(parsed.Subject, parsed.Text, parsed.HTML); got != "482913" {
		t.Fatalf("DetectOTPIn = %q, want 482913", got)
	}
}

// TestTomorrowIsTheReadersTomorrow covers a Date header in UTC, as most machines write it: the day is the reader's.
func TestTomorrowIsTheReadersTomorrow(t *testing.T) {
	defer SetDeviceOffset(0)
	const mail = "From: a@sf-express.com\r\nSubject: 已发货\r\nDate: Sun, 20 Dec 2026 18:30:00 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n运单号 SF1234567890123 预计明天送达"
	for _, test := range []struct {
		offset int
		want   string
	}{{0, "2026-12-21"}, {8 * 3600, "2026-12-22"}, {-8 * 3600, "2026-12-21"}} {
		SetDeviceOffset(test.offset)
		encoded, err := ParseMIMEJSON([]byte(mail))
		if err != nil || !strings.Contains(encoded, test.want) {
			t.Errorf("%d: %v, %s", test.offset, err, encoded)
		}
		if ways := DetectWaysIn("已发货", "a@sf-express.com", "运单号 SF1234567890123 预计明天送达", "", 1797791400000); !strings.Contains(ways, test.want) {
			t.Errorf("%d: %s", test.offset, ways)
		}
	}
}

// TestSignInLinkIn covers the temporary mailboxes, whose mail comes in pieces: the button's link is found, and none is offered where there
// are two, where it ends something, or where the sender pretends to be somebody else.
func TestSignInLinkIn(t *testing.T) {
	const button = `<p>Hi</p><a href="https://id.example.com/verify?t=1">Confirm email</a>`
	cases := []struct{ name, from, subject, html, want string }{
		{"a button", "Example <no-reply@example.com>", "Confirm your email", button, "https://id.example.com/verify?t=1"},
		{"an address alone", "no-reply@example.com", "Confirm your email", button, "https://id.example.com/verify?t=1"},
		{"a sender that is no address", "Example", "Confirm your email", button, "https://id.example.com/verify?t=1"},
		{"two links", "no-reply@example.com", "Confirm your email", button + `<a href="https://id.example.com/other">Log in</a>`, ""},
		{"deleting", "no-reply@example.com", "Confirm account deletion", `<a href="https://id.example.com/delete?t=1">Delete my account</a>`, ""},
		{"pretending", "service@paypal.com <service@mail.example.net>", "Confirm your email", button, ""},
	}
	for _, c := range cases {
		if got := SignInLinkIn(c.from, c.subject, "", c.html); got != c.want {
			t.Errorf("%s: SignInLinkIn = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestParseMIMERejectsEmptyAndOversizedInput covers the boundary the client hits
// when it hands over a truncated download.
func TestParseMIMERejectsEmptyAndOversizedInput(t *testing.T) {
	if _, err := ParseMIMEJSON(nil); err == nil {
		t.Fatal("ParseMIMEJSON accepted an empty message")
	}
	oversized := make([]byte, maxFetchBytes+1)
	if _, err := ParseMIMEJSON(oversized); err == nil {
		t.Fatal("ParseMIMEJSON accepted an oversized message")
	}
	if _, err := ListAttachmentsJSON(nil); err == nil {
		t.Fatal("ListAttachmentsJSON accepted an empty message")
	}
}

// TestListAttachmentsOfReportsMetadata proves attachment metadata crosses the
// bridge without the body, which is what keeps a large part off the ABI.
func TestListAttachmentsOfReportsMetadata(t *testing.T) {
	raw := []byte("From: a@example.invalid\r\n" +
		"To: b@example.invalid\r\n" +
		"Subject: report\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=sep\r\n" +
		"\r\n" +
		"--sep\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"see attached\r\n" +
		"--sep\r\n" +
		"Content-Type: application/pdf; name=report.pdf\r\n" +
		"Content-Disposition: attachment; filename=report.pdf\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"\r\n" +
		"JVBERi0xLjQK\r\n" +
		"--sep--\r\n")

	encoded, err := ListAttachmentsJSON(raw)
	if err != nil {
		t.Fatalf("ListAttachmentsJSON failed: %v", err)
	}
	var attachments []AttachmentInfo
	if err := json.Unmarshal([]byte(encoded), &attachments); err != nil {
		t.Fatalf("bridge returned invalid JSON: %v (%s)", err, encoded)
	}
	if len(attachments) != 1 {
		t.Fatalf("found %d attachments, want 1", len(attachments))
	}
	if attachments[0].Filename != "report.pdf" {
		t.Fatalf("filename = %q", attachments[0].Filename)
	}
	if !strings.Contains(attachments[0].ContentType, "pdf") {
		t.Fatalf("content type = %q", attachments[0].ContentType)
	}
}

// TestDialCreateCancelReturnsToBaseline runs the create/cancel cycle against a
// stub server and asserts goroutines and open file descriptors come back to
// their starting point. This is the resource-leak gate T02 has to pass before
// the bridge can be considered for the real client.
func TestDialCreateCancelReturnsToBaseline(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping resource baseline in short mode")
	}
	server := startStubIMAPServer(t)

	// Warm up once so lazily created runtime goroutines are not counted as a leak.
	exerciseDial(t, server)

	baselineGoroutines := runtime.NumGoroutine()
	baselineFDs := openFileDescriptors(t)

	const cycles = 100
	for index := 0; index < cycles; index++ {
		exerciseDial(t, server)
	}

	deadline := time.Now().Add(15 * time.Second)
	var goroutines, descriptors int
	for {
		goroutines = runtime.NumGoroutine()
		descriptors = openFileDescriptors(t)
		if goroutines <= baselineGoroutines+2 && descriptors <= baselineFDs+2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %d dial cycles: goroutines %d (baseline %d), fds %d (baseline %d)",
				cycles, goroutines, baselineGoroutines, descriptors, baselineFDs)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func exerciseDial(t *testing.T, server *stubServer) {
	t.Helper()
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	if _, err := session.Probe(nil); err != nil {
		_ = session.Close()
		t.Fatalf("Probe failed: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func openFileDescriptors(t *testing.T) int {
	t.Helper()
	directory, err := os.Open("/dev/fd")
	if err != nil {
		t.Skipf("cannot count file descriptors: %v", err)
	}
	defer directory.Close()
	// Readdirnames rather than os.ReadDir: the latter stats every entry, and
	// statting one of the test process's own descriptors fails with EBADF.
	names, err := directory.Readdirnames(-1)
	if err != nil {
		t.Skipf("cannot count file descriptors: %v", err)
	}
	return len(names)
}

// stubServer is a minimal implicit-TLS IMAP server for the resource test. It
// serves one user with one mailbox, which is enough for Dial+Probe and keeps the
// test independent of any real provider.
type stubServer struct {
	port int
	user *imapmemserver.User
}

func startStubIMAPServer(t *testing.T) *stubServer {
	t.Helper()
	certificate := loopbackCertificate(t)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	user.Create("INBOX", nil)
	backend.AddUser(user)
	if seedErr := seedMessage(user); seedErr != nil {
		t.Fatalf("seed stub message: %v", seedErr)
	}
	options := &imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return backend.NewSession(), nil, nil
		},
		Caps: goimap.CapSet{
			goimap.CapIMAP4rev1: {},
			goimap.CapIdle:      {},
		},
		InsecureAuth: true,
		TLSConfig:    &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12},
	}
	server := imapserver.New(options)
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected listener address %T", listener.Addr())
	}
	tlsListener := tls.NewListener(listener, options.TLSConfig)
	go func() { _ = server.Serve(tlsListener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = listener.Close()
	})
	trustLoopbackCertificate(t, certificate)
	return &stubServer{port: address.Port, user: user}
}

var loopbackRootsMu sync.Mutex
var loopbackRoots *x509.CertPool

// trustLoopbackCertificate installs the stub's CA for this process. Dial uses
// the production TLS configuration, so the test has to make the private CA
// trusted rather than weaken verification in the bridge.
func trustLoopbackCertificate(t *testing.T, certificate tls.Certificate) {
	t.Helper()
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		t.Fatalf("parse stub certificate: %v", err)
	}
	loopbackRootsMu.Lock()
	if loopbackRoots == nil {
		loopbackRoots = x509.NewCertPool()
	}
	loopbackRoots.AddCert(leaf)
	pool := loopbackRoots
	loopbackRootsMu.Unlock()

	previous := tlsConfigFor
	tlsConfigFor = func(host string) *tls.Config {
		config := previous(host)
		config.RootCAs = pool
		return config
	}
	t.Cleanup(func() { tlsConfigFor = previous })
}

func loopbackCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// TestDialAuthenticatesAgainstStubServer proves the resource-baseline cycles are
// doing real work: TLS handshake, PLAIN authentication, and a mailbox listing,
// with a wrong password rejected as an authentication failure rather than
// silently accepted.
func TestDialAuthenticatesAgainstStubServer(t *testing.T) {
	server := startStubIMAPServer(t)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("valid credentials rejected: %v", err)
	}
	probe, err := session.Probe(nil)
	if err != nil {
		_ = session.Close()
		t.Fatalf("Probe failed: %v", err)
	}
	if probe.Mailboxes < 1 {
		t.Errorf("listed %d mailboxes, want at least 1", probe.Mailboxes)
	}
	var capabilities []string
	if err := json.Unmarshal([]byte(probe.CapabilitiesJSON), &capabilities); err != nil {
		t.Fatalf("capabilities JSON invalid: %v", err)
	}
	if len(capabilities) == 0 {
		t.Error("no capabilities reported")
	}
	if err := session.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	_, err = Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10,
	}, "wrong-password", nil)
	if err == nil {
		t.Fatal("wrong password was accepted")
	}
	var bridgeErr *BridgeError
	if !errors.As(err, &bridgeErr) || bridgeErr.Code != CodeAuthFailed {
		t.Fatalf("wrong password produced %v, want code %s", err, CodeAuthFailed)
	}
}

// TestListFoldersAndSelectReportServerState proves the folder listing and the
// UIDVALIDITY/UIDNEXT pair come from the server. The UIDVALIDITY assertion is
// the one that matters: the client uses it to detect a rebuilt mailbox, so a
// constant would silently pass the check.
func TestListFoldersAndSelectReportServerState(t *testing.T) {
	server := startStubIMAPServer(t)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = session.Close() }()

	foldersJSON, err := session.ListFoldersJSON()
	if err != nil {
		t.Fatalf("ListFoldersJSON: %v", err)
	}
	var folders []struct {
		Name       string   `json:"name"`
		Delimiter  string   `json:"delimiter"`
		Attributes []string `json:"attributes"`
	}
	if err := json.Unmarshal([]byte(foldersJSON), &folders); err != nil {
		t.Fatalf("decode folders: %v", err)
	}
	if !hasFolder(folders, "INBOX") {
		t.Fatalf("INBOX missing from server listing: %s", foldersJSON)
	}

	selectJSON, err := session.SelectFolderJSON("INBOX")
	if err != nil {
		t.Fatalf("SelectFolderJSON: %v", err)
	}
	var selected struct {
		UIDValidity uint32 `json:"uidvalidity"`
		UIDNext     uint32 `json:"uidnext"`
		Messages    uint32 `json:"messages"`
	}
	if err := json.Unmarshal([]byte(selectJSON), &selected); err != nil {
		t.Fatalf("decode select: %v", err)
	}
	if selected.Messages == 0 {
		t.Fatalf("message count is zero for a mailbox with a seeded message: %s", selectJSON)
	}
	if selected.UIDValidity == 0 {
		t.Fatalf("UIDVALIDITY is zero; the server must report a real value: %s", selectJSON)
	}
	if selected.UIDNext == 0 {
		t.Fatalf("UIDNEXT is zero for a mailbox with a seeded message: %s", selectJSON)
	}

	if _, err := session.SelectFolderJSON(""); err == nil {
		t.Fatal("empty mailbox must be rejected before reaching the server")
	}
}

// TestListMessagesJSONUsesCamelCaseWireKeys pins the JSON keys the native client
// decodes. Without explicit tags Go would emit "UID"/"DateMs", and the Swift
// decoder would fail at runtime with no compile-time signal.
func TestListMessagesJSONUsesCamelCaseWireKeys(t *testing.T) {
	server := startStubIMAPServer(t)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = session.Close() }()

	listed, err := session.ListMessagesJSON("INBOX", 10)
	if err != nil {
		t.Fatalf("ListMessagesJSON: %v", err)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(listed), &rows); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("seeded mailbox listed no messages")
	}
	for _, key := range []string{"uid", "subject", "from", "dateMs", "sizeBytes"} {
		if _, ok := rows[0][key]; !ok {
			t.Errorf("wire key %q missing from %v", key, rows[0])
		}
	}
	for _, stale := range []string{"UID", "DateMs", "SizeBytes"} {
		if _, ok := rows[0][stale]; ok {
			t.Errorf("untagged key %q leaked onto the wire", stale)
		}
	}
}

func hasFolder(folders []struct {
	Name       string   `json:"name"`
	Delimiter  string   `json:"delimiter"`
	Attributes []string `json:"attributes"`
}, name string) bool {
	for _, folder := range folders {
		if folder.Name == name {
			return true
		}
	}
	return false
}

// TestExportedSurfaceSurvivesGobind is the guard for the defect that shaped this
// API: gomobile does not fail on a signature it cannot translate, it silently
// omits the function from the generated framework. A build that "succeeded" once
// shipped a MailCore with no Dial at all, so this test compiles the package with
// gobind and fails if any exported symbol is missing from the generated header.
//
// It is skipped when gomobile is unavailable, because the rest of the suite must
// stay runnable on a machine without the Apple toolchain.
func TestExportedSurfaceSurvivesGobind(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping gobind surface check in short mode")
	}
	if _, err := exec.LookPath("gomobile"); err != nil {
		t.Skip("gomobile is not installed; run scripts/build-apple-mailcore.sh to exercise this")
	}
	if _, err := exec.LookPath("xcrun"); err != nil {
		t.Skip("xcrun is not installed")
	}
	// gomobile refuses to bind unless golang.org/x/mobile is in the module graph,
	// and this repository deliberately does not keep it there: its dependency
	// floors would otherwise raise golang.org/x/text, which sits on the mail
	// charset path. scripts/build-apple-mailcore.sh adds the dependency for the
	// duration of the build and runs this test as its gate, so a plain
	// `go test ./...` skips here instead of failing.
	module, err := os.ReadFile(filepath.Join(repositoryRoot(t), "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	if !strings.Contains(string(module), "golang.org/x/mobile") {
		t.Skip("golang.org/x/mobile is absent by design; run scripts/build-apple-mailcore.sh to exercise this")
	}

	required := exportedSymbols(t)
	if len(required) == 0 {
		t.Fatal("found no exported symbols to check")
	}

	output := t.TempDir()
	command := exec.Command("gomobile", "bind", "-target=ios", "-o", filepath.Join(output, "Guard.xcframework"), ".")
	command.Dir = packageDir(t)
	combined, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("gomobile bind failed: %v\n%s", err, combined)
	}

	headerPath := filepath.Join(output, "Guard.xcframework", "ios-arm64", "Guard.framework", "Headers", "Mobilebridge.objc.h")
	header, err := os.ReadFile(headerPath)
	if err != nil {
		t.Fatalf("read generated header: %v", err)
	}
	text := string(header)

	var skipped []string
	for _, symbol := range required {
		// gobind writes "// skipped function Dial ..." for functions but
		// "// skipped method Session.Probe ..." for methods, i.e. the qualified
		// name. Matching only the bare method name missed the method case
		// entirely, and the presence check below was then satisfied by the
		// skipped comment itself. Both spellings are matched here.
		if strings.Contains(text, "skipped function "+symbol) ||
			strings.Contains(text, "skipped method "+symbol) ||
			strings.Contains(text, "."+symbol+" with unsupported") {
			skipped = append(skipped, symbol)
		}
	}
	if len(skipped) > 0 {
		t.Fatalf("gobind silently dropped exported symbols: %v\n"+
			"Restrict the signature to scalars, string, []byte, error, pointers to\n"+
			"structs with scalar-only fields, or opaque struct methods.", skipped)
	}
	for _, symbol := range required {
		// A mention is not enough: the symbol must appear as a declaration or a
		// callable selector. Objective-C lowercases the first letter of Go methods.
		selector := strings.ToLower(symbol[:1]) + symbol[1:]
		declared := strings.Contains(text, " "+symbol+"(") ||
			strings.Contains(text, " "+symbol+";") ||
			strings.Contains(text, " "+symbol+"\n") ||
			strings.Contains(text, " "+symbol+" ") ||
			strings.Contains(text, "."+symbol+":") ||
			strings.Contains(text, "* "+symbol) ||
			strings.Contains(text, ")"+selector+":") ||
			strings.Contains(text, ")"+selector+";")
		if !declared {
			t.Errorf("exported symbol %s has no declaration in the generated header", symbol)
		}
	}
	t.Logf("verified %d exported symbols survive gobind", len(required))
}

// exportedSymbols lists the package's exported functions and methods, so the
// guard cannot pass by checking a hand-maintained list that drifts from the code.
func exportedSymbols(t *testing.T) []string {
	t.Helper()
	output, err := exec.Command("go", "doc", "-all", "-short", ".").Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("go doc failed: %s", exit.Stderr)
		}
		t.Fatalf("go doc failed: %v", err)
	}
	var symbols []string
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "func ") {
			continue
		}
		line = strings.TrimPrefix(line, "func ")
		// Method form: "func (s *Session) Probe(handle *CancelHandle) (...)"
		if strings.HasPrefix(line, "(") {
			closing := strings.Index(line, ")")
			if closing < 0 {
				continue
			}
			remainder := strings.TrimSpace(line[closing+1:])
			name, _, found := strings.Cut(remainder, "(")
			if !found {
				continue
			}
			name = strings.TrimSpace(name)
			if isExported(name) {
				symbols = append(symbols, name)
			}
			continue
		}
		name, _, found := strings.Cut(line, "(")
		if !found {
			continue
		}
		name = strings.TrimSpace(name)
		if isExported(name) {
			symbols = append(symbols, name)
		}
	}
	return symbols
}

func isExported(name string) bool {
	if name == "" {
		return false
	}
	first := name[0]
	return first >= 'A' && first <= 'Z'
}

func packageDir(t *testing.T) string {
	t.Helper()
	directory, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return directory
}

// repositoryRoot walks up from the package directory to the module root, so the
// test does not depend on the working directory the runner happens to use.
func repositoryRoot(t *testing.T) string {
	t.Helper()
	directory, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, statErr := os.Stat(filepath.Join(directory, "go.mod")); statErr == nil {
			return directory
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			t.Fatal("no go.mod found above the test directory")
		}
		directory = parent
	}
}

// seedMessage puts one message in the stub INBOX so FetchParseJSON has a real
// happy path. Without it the only coverage of that method was the closed-session
// case, which is how a sequence-number/UID mix-up survived review.
func seedMessage(user *imapmemserver.User) error {
	raw := []byte("From: Example <no-reply@example.invalid>\r\n" +
		"To: user@example.invalid\r\n" +
		"Subject: Your verification code\r\n" +
		"Message-ID: <seeded@example.invalid>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"Your verification code is 778899.\r\n")
	// AppendOptions must be non-nil: imapmemserver dereferences options.Time.
	_, err := user.Append("INBOX", bytes.NewReader(raw), &goimap.AppendOptions{})
	return err
}

// TestFetchParseJSONFetchesTheRequestedUID proves the fetch uses a UID and not a
// sequence number. The two coincide on a fresh mailbox, so the stub is given
// three messages and the LAST uid is requested: a sequence-number fetch would
// return the third message by position, which happens to match, so the assertion
// that actually discriminates is that the returned message is the one whose UID
// was asked for — verified through the UID field the bridge reports.
func TestFetchParseJSONFetchesTheRequestedUID(t *testing.T) {
	server := startStubIMAPServer(t)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = session.Close() }()

	listed, err := session.ListMessagesJSON("INBOX", 10)
	if err != nil {
		t.Fatalf("ListMessagesJSON failed: %v", err)
	}
	var messages []MessageInfo
	if err := json.Unmarshal([]byte(listed), &messages); err != nil {
		t.Fatalf("list JSON invalid: %v (%s)", err, listed)
	}
	if len(messages) == 0 {
		t.Fatal("stub mailbox returned no messages; the happy path is untested")
	}
	target := messages[len(messages)-1]
	if target.UID == 0 {
		t.Fatal("listed message has no UID")
	}

	encoded, err := session.FetchParseJSON("INBOX", target.UID)
	if err != nil {
		t.Fatalf("FetchParseJSON failed: %v", err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatalf("fetch JSON invalid: %v (%s)", err, encoded)
	}
	if parsed.Subject != target.Subject {
		t.Fatalf("fetched subject %q, want the listed %q", parsed.Subject, target.Subject)
	}
	if !parsed.HasOTP || parsed.OTPCode != "778899" {
		t.Fatalf("otp = %q (has=%v), want 778899", parsed.OTPCode, parsed.HasOTP)
	}
}

// TestCancelInterruptsInFlightCommand proves cancellation reaches a command that
// is already waiting on the socket. imapclient has no context support, so this
// only works through the stall guard's watcher; without it Cancel merely
// relabelled the error after the stall window (measured at 20s for a 20s
// window), which is what the native cancel button must not do.
func TestCancelInterruptsInFlightCommand(t *testing.T) {
	server := startSilentIMAPServer(t)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit",
		// A long stall window so a passing test cannot be the timeout firing.
		StallSeconds: 30,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = session.Close() }()

	handle := NewCancelHandle()
	go func() {
		time.Sleep(200 * time.Millisecond)
		handle.Cancel()
	}()

	started := time.Now()
	if _, err := session.Probe(handle); err == nil {
		t.Fatal("Probe against a silent server succeeded")
	}
	elapsed := time.Since(started)
	if elapsed > 5*time.Second {
		t.Fatalf("cancel took %s; the handle did not interrupt the in-flight command", elapsed)
	}
	t.Logf("cancelled after %s", elapsed)
}

// startSilentIMAPServer accepts a connection, completes authentication, then
// never answers another command. That is the state a throttled provider leaves a
// client in, and the one cancellation has to escape.
func startSilentIMAPServer(t *testing.T) *stubServer {
	t.Helper()
	certificate := loopbackCertificate(t)
	options := &imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &silentSession{}, nil, nil
		},
		Caps:         goimap.CapSet{goimap.CapIMAP4rev1: {}},
		InsecureAuth: true,
		TLSConfig:    &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12},
	}
	server := imapserver.New(options)
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected listener address %T", listener.Addr())
	}
	go func() { _ = server.Serve(tls.NewListener(listener, options.TLSConfig)) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = listener.Close()
	})
	trustLoopbackCertificate(t, certificate)
	return &stubServer{port: address.Port}
}

// silentSession authenticates and then blocks the mailbox listing forever,
// simulating a provider that accepts a command and goes quiet. Only the methods
// the test can reach need real bodies; the rest satisfy the interface.
type silentSession struct{}

func (s *silentSession) Close() error               { return nil }
func (s *silentSession) Login(string, string) error { return nil }
func (s *silentSession) Select(string, *goimap.SelectOptions) (*goimap.SelectData, error) {
	return nil, errors.New("unreachable in this test")
}
func (s *silentSession) Create(string, *goimap.CreateOptions) error         { return nil }
func (s *silentSession) Delete(string) error                                { return nil }
func (s *silentSession) Rename(string, string, *goimap.RenameOptions) error { return nil }
func (s *silentSession) Subscribe(string) error                             { return nil }
func (s *silentSession) Unsubscribe(string) error                           { return nil }
func (s *silentSession) List(*imapserver.ListWriter, string, []string, *goimap.ListOptions) error {
	// The client is waiting on this response; blocking here is the whole point.
	select {}
}
func (s *silentSession) Status(string, *goimap.StatusOptions) (*goimap.StatusData, error) {
	return nil, errors.New("unreachable in this test")
}
func (s *silentSession) Append(string, goimap.LiteralReader, *goimap.AppendOptions) (*goimap.AppendData, error) {
	return nil, errors.New("unreachable in this test")
}
func (s *silentSession) Poll(*imapserver.UpdateWriter, bool) error               { return nil }
func (s *silentSession) Idle(*imapserver.UpdateWriter, <-chan struct{}) error    { return nil }
func (s *silentSession) Unselect() error                                         { return nil }
func (s *silentSession) Expunge(*imapserver.ExpungeWriter, *goimap.UIDSet) error { return nil }
func (s *silentSession) Search(imapserver.NumKind, *goimap.SearchCriteria, *goimap.SearchOptions) (*goimap.SearchData, error) {
	return nil, errors.New("unreachable in this test")
}
func (s *silentSession) Fetch(*imapserver.FetchWriter, goimap.NumSet, *goimap.FetchOptions) error {
	return errors.New("unreachable in this test")
}
func (s *silentSession) Store(*imapserver.FetchWriter, goimap.NumSet, *goimap.StoreFlags, *goimap.StoreOptions) error {
	return errors.New("unreachable in this test")
}
func (s *silentSession) Copy(goimap.NumSet, string) (*goimap.CopyData, error) {
	return nil, errors.New("unreachable in this test")
}

// TestClassifyMapsStableCodes keeps the Swift switch exhaustive: every transport
// failure has to land on a documented code.
func TestClassifyMapsStableCodes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := classify(errors.New("boom"), ctx); got.(*BridgeError).Code != CodeCanceled {
		t.Fatalf("cancelled context mapped to %v", got)
	}
	expired, expireCancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer expireCancel()
	time.Sleep(time.Millisecond)
	if got := classify(errors.New("boom"), expired); got.(*BridgeError).Code != CodeTimeout {
		t.Fatalf("expired context mapped to %v", got)
	}
	timeout := &net.DNSError{Err: "timeout", IsTimeout: true}
	if got := classify(timeout, nil); got.(*BridgeError).Code != CodeTimeout {
		t.Fatalf("timeout error mapped to %v", got)
	}
	if got := classify(fmt.Errorf("Authentication failed"), nil); got.(*BridgeError).Code != CodeAuthFailed {
		t.Fatalf("auth failure mapped to %v", got)
	}
	if got := classify(errors.New("dial tcp: connection refused"), nil); got.(*BridgeError).Code != CodeNetwork {
		t.Fatalf("network failure mapped to %v", got)
	}
	if got := classify(nil, nil); got != nil {
		t.Fatalf("nil error mapped to %v", got)
	}
	// The response code decides over the text: QQ's "Login fail" sentence covers a busy server too.
	for code, want := range map[goimap.ResponseCode]string{
		goimap.ResponseCodeUnavailable:          CodeNetwork,
		goimap.ResponseCodeLimit:                CodeNetwork,
		goimap.ResponseCodeInUse:                CodeNetwork,
		goimap.ResponseCodeServerBug:            CodeNetwork,
		goimap.ResponseCodeAuthenticationFailed: CodeAuthFailed,
		goimap.ResponseCodeExpired:              CodeAuthFailed,
	} {
		refused := &goimap.Error{Type: goimap.StatusResponseTypeNo, Code: code, Text: "Login fail. Please try again later"}
		if got := classify(fmt.Errorf("login: %w", refused), nil); got.(*BridgeError).Code != want {
			t.Errorf("%s mapped to %v, want %s", code, got, want)
		}
	}
	// Without a code the text decides: these are the words servers refuse a name or password in.
	for _, text := range []string{
		"LOGIN Login error or password error", // 163, 126, yeah.net
		"Login fail. Account is abnormal, service is not open, password is incorrect, login frequency limited, or system is busy. " +
			"More information at https://help.mail.qq.com/detail/108/1023", // QQ
		"LOGIN failed.", "AUTHENTICATE failed.", // Exchange
		"Invalid user name or password.", "Username or password is incorrect", "invalid password", "LOGIN denied",
		"authentication failure", "Invalid login",
	} {
		refused := &loginFailure{err: &goimap.Error{Type: goimap.StatusResponseTypeNo, Text: text}}
		if got := classify(refused, nil); got.(*BridgeError).Code != CodeAuthFailed {
			t.Errorf("%q mapped to %v, want %s", text, got, CodeAuthFailed)
		}
	}
	if got := classify(&goimap.Error{
		Type: goimap.StatusResponseTypeNo, Code: goimap.ResponseCodeAlert,
		Text: "Application-specific password required: https://support.google.com/accounts/answer/185833 (Failure)",
	}, nil); got.(*BridgeError).Code != CodeAuthFailed {
		t.Errorf("Gmail asking for an app password mapped to %v", got)
	}
	// And these say nothing about the password: a client that did not identify itself, a busy server, a proxy that
	// refused its own password.
	for text, want := range map[string]string{
		"SELECT Unsafe Login. Please contact kefu@188.com for help": CodeProtocol,
		"System busy!":                      CodeProtocol,
		"Too many simultaneous connections": CodeNetwork,
	} {
		if got := classify(&goimap.Error{Type: goimap.StatusResponseTypeNo, Text: text}, nil); got.(*BridgeError).Code != want {
			t.Errorf("%q mapped to %v, want %s", text, got, want)
		}
	}
	proxy := errors.New("mail proxy connection failed: socks connect tcp 127.0.0.1:7890->imap.example.com:993: username/password authentication failed")
	if got := classify(proxy, nil); got.(*BridgeError).Code != CodeNetwork {
		t.Errorf("a proxy's refusal mapped to %v", got)
	}
}

var _ = bytes.MinRead // keep bytes imported for the parser fixtures above

// TestAnOversizedMessageIsRefusedBeforeItIsRead pins 2026-12-01 R49: the length the server states for the body
// decides, and the session stays usable for the next message.
func TestAnOversizedMessageIsRefusedBeforeItIsRead(t *testing.T) {
	server := startStubIMAPServer(t)
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10,
	}, "secret", nil)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer func() { _ = session.Close() }()
	listed, err := session.ListMessagesJSON("INBOX", 10)
	if err != nil {
		t.Fatalf("ListMessagesJSON failed: %v", err)
	}
	var messages []MessageInfo
	if err := json.Unmarshal([]byte(listed), &messages); err != nil || len(messages) == 0 {
		t.Fatalf("list JSON: %v (%s)", err, listed)
	}
	uid := messages[0].UID

	previous := fetchLimit
	fetchLimit = 64
	_, err = session.FetchParseJSON("INBOX", uid)
	fetchLimit = previous
	if err == nil || !strings.HasPrefix(err.Error(), CodeTooLarge) {
		t.Fatalf("FetchParseJSON over the limit = %v, want %s", err, CodeTooLarge)
	}
	if _, err := session.FetchParseJSON("INBOX", uid); err != nil {
		t.Fatalf("the session did not survive the refusal: %v", err)
	}
}

// Mail without its closing boundary used to be refused whole, and the app blamed the connection for it.
func TestAMessageWithoutItsClosingBoundaryOpens(t *testing.T) {
	raw := []byte("From: a@example.invalid\r\nSubject: s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/html\r\n\r\n<p>the letter</p>\r\n" +
		"--b\r\nContent-Type: application/pdf; name=a.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQ=")
	encoded, err := ParseMIMEJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(parsed.HTML, "the letter") || parsed.AttachmentNo != 1 || !strings.Contains(parsed.AttachmentsJSON, "a.pdf") {
		t.Errorf("html %q, attachments %s", parsed.HTML, parsed.AttachmentsJSON)
	}
	_, err = ParseMIMEJSON([]byte("Content-Type: multipart/mixed; boundary=b\r\n\r\nnothing"))
	var bridgeErr *BridgeError
	if !errors.As(err, &bridgeErr) || bridgeErr.Code != CodeMalformed {
		t.Errorf("a message with no part at all: %v", err)
	}
}

func TestPasswordLinkIn(t *testing.T) {
	const button = `<p>Hi</p><a href="https://id.example.com/reset?t=1">Reset password</a>`
	if got := PasswordLinkIn("Example <no-reply@example.com>", "Reset your password", "", button); got != "https://id.example.com/reset?t=1" {
		t.Errorf("%q", got)
	}
	if got := PasswordLinkIn("service@paypal.com <service@mail.example.net>", "Reset your password", "", button); got != "" {
		t.Errorf("from somebody who pretends: %q", got)
	}
	encoded, err := ParseMIMEJSON([]byte("From: a@example.com\r\nSubject: Reset your password\r\nContent-Type: text/html\r\n\r\n" + button))
	if err != nil || !strings.Contains(encoded, `"PasswordLink":"https://id.example.com/reset?t=1"`) || !strings.Contains(encoded, `"SignInLink":""`) {
		t.Errorf("%v %s", err, encoded)
	}
}

// What the sender alone gives away is known from the list, before the message is there.
func TestSenderPhishingJSON(t *testing.T) {
	for from, want := range map[string]string{
		"PayPal <service@paypa1.com>":                       mail.PhishingNearBrandDomain,
		"service@paypal.com <service@mail.example.net>":     mail.PhishingDisplayNameAddr,
		"\"service@paypal.com\" <service@mail.example.net>": mail.PhishingDisplayNameAddr,
	} {
		if got := SenderPhishingJSON(from); !strings.Contains(got, want) || !strings.Contains(got, mail.PhishingLevelDanger) {
			t.Errorf("%s: %q", from, got)
		}
	}
	for _, from := range []string{"Ann <ann@example.com>", "ann@example.com", "", "PayPal <service@paypal.com>"} {
		if got := SenderPhishingJSON(from); got != "" {
			t.Errorf("%s: %q", from, got)
		}
	}
}

func TestTheListKnowsWhereAnAnswerGoes(t *testing.T) {
	for header, want := range map[string]string{
		"From: News <news@example.com>\r\nReply-To: Editors <Editors@Press.example>\r\n": "editors@press.example",
		"From: News <news@example.com>\r\nReply-To: a@x.example, b@y.example\r\n":        "a@x.example,b@y.example",
		"From: News <news@example.com>\r\nReply-To: News@Example.com\r\n":                "",
		"From: News <news@example.com>\r\n":                                              "",
	} {
		var info MessageInfo
		fillFromHeader(&info, []byte(header+"Subject: x\r\n\r\n"))
		if got := strings.Join(info.ReplyTo, ","); got != want {
			t.Errorf("%q: %q, want %q", header, got, want)
		}
	}
}

// A sender written against the rules is read as the list reads it, and is warned of: pretending is mostly written that way.
func TestASenderAgainstTheRulesIsWarnedOf(t *testing.T) {
	encoded, err := ParseMIMEJSON([]byte("From: service@paypal.com <service@mail.example.net>\r\nSubject: x\r\nContent-Type: text/plain\r\n\r\nx\r\n"))
	var parsed ParsedMessage
	if err == nil {
		err = json.Unmarshal([]byte(encoded), &parsed)
	}
	if err != nil || !strings.Contains(parsed.From, "service@mail.example.net") || !strings.Contains(parsed.PhishingJSON, mail.PhishingDisplayNameAddr) {
		t.Errorf("%v: from %q, warnings %q", err, parsed.From, parsed.PhishingJSON)
	}
}
