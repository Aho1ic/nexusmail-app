package mobilebridge

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"
)

type submissionSMTPBackend struct {
	mu            sync.Mutex
	code          int
	dropAfterData bool
	plainOnly     bool
	rejectAuth    bool
	received      []byte
	recipients    []string
	accepted      chan struct{}
	holdCommit    <-chan struct{}
	authEntered   chan struct{}
	holdAuth      <-chan struct{}
	quitEntered   chan struct{}
	holdQuit      <-chan struct{}
	quitOnce      sync.Once

	// oauth makes the server offer only XOAUTH2 (accepting the token "secret"); xoauth2 is the last exchange.
	oauth   bool
	xoauth2 *xoauth2Server
	// refused is the one recipient that code answers; empty for all of them.
	refused string
}

func (b *submissionSMTPBackend) NewSession(conn *gosmtp.Conn) (gosmtp.Session, error) {
	return &submissionSMTPSession{backend: b, conn: conn}, nil
}

type submissionSMTPSession struct {
	backend *submissionSMTPBackend
	conn    *gosmtp.Conn
}

func (*submissionSMTPSession) Reset() {}
func (s *submissionSMTPSession) Logout() error {
	if s.backend.quitEntered != nil {
		s.backend.quitOnce.Do(func() { close(s.backend.quitEntered) })
	}
	if s.backend.holdQuit != nil {
		<-s.backend.holdQuit
	}
	return nil
}
func (s *submissionSMTPSession) AuthMechanisms() []string {
	if s.backend.plainOnly {
		return []string{"PLAIN"}
	}
	if s.backend.oauth {
		return []string{"XOAUTH2"}
	}
	return []string{"LOGIN"}
}
func (s *submissionSMTPSession) Auth(mechanism string) (sasl.Server, error) {
	if s.backend.authEntered != nil {
		close(s.backend.authEntered)
	}
	if s.backend.holdAuth != nil {
		<-s.backend.holdAuth
	}
	if s.backend.rejectAuth {
		return nil, &gosmtp.SMTPError{Code: 535, Message: "DO_NOT_EXPOSE_SERVER_PAYLOAD"}
	}
	if mechanism == "PLAIN" {
		return sasl.NewPlainServer(func(_, _, _ string) error { return nil }), nil
	}
	if mechanism == "XOAUTH2" {
		server := &xoauth2Server{check: func(user, token string) error {
			if user == "sender@example.test" && token == "secret" {
				return nil
			}
			return &gosmtp.SMTPError{Code: 535, Message: "bad token"}
		}}
		s.backend.mu.Lock()
		s.backend.xoauth2 = server
		s.backend.mu.Unlock()
		return server, nil
	}
	return &submissionLoginServer{}, nil
}

type submissionLoginServer struct{ step int }

func (s *submissionLoginServer) Next([]byte) ([]byte, bool, error) {
	s.step++
	if s.step == 1 {
		return []byte("Password:"), false, nil
	}
	return nil, true, nil
}
func (s *submissionSMTPSession) Mail(string, *gosmtp.MailOptions) error { return nil }
func (s *submissionSMTPSession) Rcpt(address string, _ *gosmtp.RcptOptions) error {
	if s.backend.code > 0 && (s.backend.refused == "" || s.backend.refused == address) {
		return &gosmtp.SMTPError{Code: s.backend.code, Message: "DO_NOT_EXPOSE_SERVER_PAYLOAD"}
	}
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	s.backend.recipients = append(s.backend.recipients, address)
	return nil
}
func (s *submissionSMTPSession) Data(reader io.Reader) error {
	data, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	s.backend.mu.Lock()
	s.backend.received = data
	s.backend.mu.Unlock()
	if s.backend.accepted != nil {
		close(s.backend.accepted)
	}
	if s.backend.holdCommit != nil {
		<-s.backend.holdCommit
	}
	if s.backend.dropAfterData {
		_ = s.conn.Conn().Close()
		return errors.New("lost after data")
	}
	return nil
}

func submissionSMTP(t *testing.T, backend *submissionSMTPBackend, mode string) *ConnectConfig {
	t.Helper()
	cert := loopbackCertificate(t)
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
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
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(served) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = served.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("SMTP server did not stop")
		}
	})
	return &ConnectConfig{Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "sender@example.test", TLSMode: mode,
		RootCAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))}
}

func outgoingFixture() outgoingSubmission {
	return outgoingSubmission{MessageID: "<stable-id@example.test>", To: "Recipient <to@example.test>", CC: "cc@example.test", BCC: "private-bcc@example.test", Subject: "主题", Text: "正文\nSecond line", InReplyTo: "<parent@example.test>", References: []string{"<parent@example.test>"}}
}

func submitFixture(t *testing.T, smtp, imap *ConnectConfig, saves bool, message outgoingSubmission, handle *CancelHandle) (submissionResult, string) {
	t.Helper()
	encoded, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	resultJSON, err := Submit(smtp, "secret", imap, "secret", saves, false, string(encoded), handle)
	if err != nil {
		t.Fatal(err)
	}
	var result submissionResult
	if err := json.Unmarshal([]byte(resultJSON), &result); err != nil {
		t.Fatal(err)
	}
	return result, resultJSON
}

func TestSubmitUsesRealVerifiedTLSAndSTARTTLSAndDoesNotExposeBCC(t *testing.T) {
	for _, mode := range []string{"implicit", "starttls"} {
		for _, plainOnly := range []bool{false, true} {
			t.Run(mode+map[bool]string{false: "/LOGIN", true: "/PLAIN"}[plainOnly], func(t *testing.T) {
				backend := &submissionSMTPBackend{plainOnly: plainOnly}
				cfg := submissionSMTP(t, backend, mode)
				result, _ := submitFixture(t, cfg, nil, true, outgoingFixture(), nil)
				if result.Outcome != "sent" || result.SentArchiveFailed {
					t.Fatalf("unexpected result %#v", result)
				}
				backend.mu.Lock()
				defer backend.mu.Unlock()
				if len(backend.recipients) != 3 || !bytes.Contains(backend.received, []byte("Message-ID: <stable-id@example.test>")) {
					t.Fatal("missing envelope recipient or stable Message-ID")
				}
				if bytes.Contains(backend.received, []byte("private-bcc")) || bytes.Contains(bytes.ToLower(backend.received), []byte("bcc:")) {
					t.Fatal("BCC leaked into MIME")
				}
				if !bytes.Contains(backend.received, []byte("In-Reply-To: <parent@example.test>")) || !bytes.Contains(backend.received, []byte("References: <parent@example.test>")) {
					t.Fatal("reply threading headers missing")
				}
			})
		}
	}
}

func TestSubmitSendsFromTheAccountAddressWhenTheLoginDiffers(t *testing.T) {
	backend := &submissionSMTPBackend{}
	cfg := submissionSMTP(t, backend, "implicit")
	cfg.Username = "login-name"
	message := outgoingFixture()
	message.FromAddress = "person@example.test"
	result, _ := submitFixture(t, cfg, nil, true, message, nil)
	if result.Outcome != "sent" {
		t.Fatalf("unexpected result %#v", result)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if !bytes.Contains(backend.received, []byte("From: <person@example.test>")) || bytes.Contains(backend.received, []byte("login-name")) {
		t.Fatalf("From was not the account address:\n%s", backend.received)
	}
}

func TestSubmitLogsInWithXOAUTH2InTheFormTheConfigurationAsks(t *testing.T) {
	for _, twoStep := range []bool{false, true} {
		backend := &submissionSMTPBackend{oauth: true}
		smtp := submissionSMTP(t, backend, "starttls")
		smtp.AuthType, smtp.TwoStepXOAUTH2 = "oauth2", twoStep
		result, _ := submitFixture(t, smtp, nil, true, outgoingFixture(), nil)
		if result.Outcome != "sent" {
			t.Fatalf("two-step %v: outcome = %+v", twoStep, result)
		}
		backend.mu.Lock()
		// The server asks with an empty 334 only when the AUTH line carried no response.
		asked := backend.xoauth2 != nil && backend.xoauth2.sent
		backend.mu.Unlock()
		if asked != twoStep {
			t.Errorf("two-step %v: the server had to ask for the response: %v", twoStep, asked)
		}
	}
}

func TestSubmitClassifiesSMTPRejectionsAndAmbiguousCommit(t *testing.T) {
	for _, test := range []struct {
		code    int
		drop    bool
		outcome string
	}{{451, false, "retryable"}, {550, false, "permanent"}, {0, true, "unknown"}} {
		backend := &submissionSMTPBackend{code: test.code, dropAfterData: test.drop}
		cfg := submissionSMTP(t, backend, "implicit")
		result, encoded := submitFixture(t, cfg, nil, true, outgoingFixture(), nil)
		if result.Outcome != test.outcome || result.SMTPCode != test.code {
			t.Fatalf("got %#v, want %s", result, test.outcome)
		}
		if strings.Contains(encoded, "DO_NOT_EXPOSE") || strings.Contains(encoded, "secret") {
			t.Fatal("result exposed server payload or credential")
		}
	}
}

// Of several recipients the refused one is named by its place, and nothing was submitted.
func TestSubmitSaysWhichRecipientWasRefused(t *testing.T) {
	message := outgoingFixture()
	message.To, message.CC, message.BCC = "Ann <ann@example.test>, bob@example.test", "", "carol@example.test"
	for address, place := range map[string]int{"ann@example.test": 1, "bob@example.test": 2, "carol@example.test": 3} {
		backend := &submissionSMTPBackend{code: 550, refused: address}
		cfg := submissionSMTP(t, backend, "implicit")
		result, encoded := submitFixture(t, cfg, nil, true, message, nil)
		if result.Outcome != "permanent" || result.Stage != "rcpt-to" || result.Recipient != place {
			t.Fatalf("%s: got %#v, want place %d", address, result, place)
		}
		if strings.Contains(encoded, address) || backend.received != nil {
			t.Fatal("the result names the address, or the message was handed over")
		}
	}
}

func TestSubmitRefusesUntrustedTLS(t *testing.T) {
	backend := &submissionSMTPBackend{}
	cfg := submissionSMTP(t, backend, "implicit")
	cfg.RootCAPEM = ""
	result, _ := submitFixture(t, cfg, nil, true, outgoingFixture(), nil)
	if result.Outcome == "sent" {
		t.Fatal("untrusted server accepted")
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.received) != 0 {
		t.Fatal("message sent to untrusted server")
	}
}

type submissionIMAPSession struct {
	imapserver.Session
	failAppend  bool
	sentMailbox string
	declared    bool
	appended    chan []byte
}

func (s *submissionIMAPSession) List(w *imapserver.ListWriter, _ string, _ []string, _ *goimap.ListOptions) error {
	if err := w.WriteList(&goimap.ListData{Mailbox: "INBOX", Delim: '/'}); err != nil {
		return err
	}
	if s.sentMailbox == "" {
		return nil
	}
	var attrs []goimap.MailboxAttr
	if s.declared {
		attrs = []goimap.MailboxAttr{goimap.MailboxAttrSent}
	}
	return w.WriteList(&goimap.ListData{Mailbox: s.sentMailbox, Delim: '/', Attrs: attrs})
}
func (s *submissionIMAPSession) Append(mailbox string, reader goimap.LiteralReader, options *goimap.AppendOptions) (*goimap.AppendData, error) {
	if s.failAppend {
		return nil, &goimap.Error{Type: goimap.StatusResponseTypeNo, Text: "DO_NOT_EXPOSE_APPEND_PAYLOAD"}
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if mailbox != s.sentMailbox {
		return nil, errors.New("unexpected append mailbox")
	}
	if len(options.Flags) != 1 || options.Flags[0] != goimap.FlagSeen {
		return nil, errors.New("Sent message was not seen")
	}
	s.appended <- data
	return &goimap.AppendData{}, nil
}

func submissionIMAP(t *testing.T, mailbox string, declared, fail bool) (*ConnectConfig, <-chan []byte) {
	t.Helper()
	cert := loopbackCertificate(t)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("sender@example.test", "secret")
	_ = user.Create("INBOX", nil)
	backend.AddUser(user)
	appended := make(chan []byte, 1)
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &submissionIMAPSession{Session: backend.NewSession(), sentMailbox: mailbox, declared: declared, failAppend: fail, appended: appended}, nil, nil
		}, Caps: goimap.CapSet{goimap.CapIMAP4rev1: {}}, InsecureAuth: true,
	})
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); _ = listener.Close() })
	return &ConnectConfig{Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "sender@example.test", TLSMode: "implicit",
		RootCAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))}, appended
}

func TestSubmitAppendsExactAcceptedMIMEToRealSentMailbox(t *testing.T) {
	for _, test := range []struct {
		mailbox  string
		declared bool
	}{{"Provider Outbox", true}, {"Sent Items", false}} {
		backend := &submissionSMTPBackend{}
		smtp := submissionSMTP(t, backend, "implicit")
		imap, appended := submissionIMAP(t, test.mailbox, test.declared, false)
		result, _ := submitFixture(t, smtp, imap, false, outgoingFixture(), nil)
		if result.Outcome != "sent" || result.SentArchiveFailed {
			t.Fatalf("unexpected result %#v", result)
		}
		select {
		case data := <-appended:
			backend.mu.Lock()
			sent := backend.received
			backend.mu.Unlock()
			// What was delivered names nobody it went to blindly; the person's own copy says so in a header of its own,
			// and is otherwise the same document.
			if bytes.Contains(sent, []byte("private-bcc")) || bytes.Contains(bytes.ToLower(sent), []byte("bcc:")) {
				t.Fatal("the delivered message names a Bcc recipient")
			}
			if want := append([]byte("Bcc: <private-bcc@example.test>\r\n"), sent...); !bytes.Equal(data, want) {
				t.Fatalf("Sent APPEND differed from accepted SMTP MIME with its Bcc header:\n%s", data)
			}
		case <-time.After(time.Second):
			t.Fatal("Sent APPEND did not arrive")
		}
	}
}

// Some mailboxes are set to file what they send themselves, whatever the preset says: the copy they made is found, by the
// server's search or, where that answers with nothing, among the newest messages.
func TestSubmitLeavesACopyTheServerMadeItselfAlone(t *testing.T) {
	others := make([]string, 0, 12)
	for n := range 12 {
		others = append(others, fmt.Sprintf("<other-%d@example.test>", n))
	}
	for _, headerSearch := range []bool{true, false} {
		for _, saved := range []bool{true, false} {
			filed := others
			if saved {
				filed = append(slices.Clone(others), "<stable-id@example.test>")
			}
			smtp := submissionSMTP(t, &submissionSMTPBackend{}, "implicit")
			imap, user := sentCopyServerSearching(t, false, headerSearch, filed, sentCopySent)
			result, _ := submitFixture(t, smtp, imap, false, outgoingFixture(), nil)
			if result.Outcome != "sent" || result.SentArchiveFailed {
				t.Fatalf("unexpected result %#v", result)
			}
			if got := mailboxCount(t, user, "Sent"); got != 13 {
				t.Errorf("search %v, saved by the server %v: %d messages in Sent, want 13", headerSearch, saved, got)
			}
		}
	}
}

func TestSubmitSentArchiveFailureNeverChangesAcceptedDelivery(t *testing.T) {
	for _, test := range []struct {
		mailbox string
		fail    bool
	}{{"Sent", true}, {"", false}} {
		backend := &submissionSMTPBackend{}
		smtp := submissionSMTP(t, backend, "implicit")
		imap, _ := submissionIMAP(t, test.mailbox, true, test.fail)
		result, encoded := submitFixture(t, smtp, imap, false, outgoingFixture(), nil)
		if result.Outcome != "sent" || !result.SentArchiveFailed || result.Stage != "sent-archive" {
			t.Fatalf("accepted mail became retryable: %#v", result)
		}
		if strings.Contains(encoded, "DO_NOT_EXPOSE") {
			t.Fatal("APPEND error payload leaked")
		}
	}
}

func TestSubmitCancellationAfterDATAReturnsUnknown(t *testing.T) {
	committed := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	backend := &submissionSMTPBackend{accepted: committed, holdCommit: release}
	cfg := submissionSMTP(t, backend, "implicit")
	handle := NewCancelHandle()
	encoded, _ := json.Marshal(outgoingFixture())
	done := make(chan string, 1)
	go func() {
		result, err := Submit(cfg, "secret", nil, "", true, false, string(encoded), handle)
		if err != nil {
			done <- "error"
		} else {
			done <- result
		}
	}()
	select {
	case <-committed:
	case <-time.After(3 * time.Second):
		t.Fatal("DATA not received")
	}
	handle.Cancel()
	select {
	case resultJSON := <-done:
		var result submissionResult
		if json.Unmarshal([]byte(resultJSON), &result) != nil || result.Outcome != "unknown" {
			t.Fatalf("canceled DATA result: %s", resultJSON)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not release submission")
	}
}

func TestSubmitCancellationInterruptsTLSHandshakeAndReleasesSocket(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted, closed := make(chan struct{}), make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		_, _ = io.Copy(io.Discard, conn)
		close(closed)
	}()
	cfg := &ConnectConfig{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, Username: "sender@example.test", TLSMode: "implicit"}
	handle := NewCancelHandle()
	encoded, _ := json.Marshal(outgoingFixture())
	done := make(chan struct{})
	go func() { _, _ = Submit(cfg, "secret", nil, "", true, false, string(encoded), handle); close(done) }()
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("not accepted")
	}
	handle.Cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not interrupt TLS")
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("socket leaked after cancel")
	}
}

func TestSubmitCancellationInterruptsAuthentication(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	backend := &submissionSMTPBackend{authEntered: entered, holdAuth: release}
	cfg := submissionSMTP(t, backend, "starttls")
	handle := NewCancelHandle()
	message, _ := json.Marshal(outgoingFixture())
	done := make(chan string, 1)
	go func() {
		result, _ := Submit(cfg, "secret", nil, "", true, false, string(message), handle)
		done <- result
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("AUTH not reached")
	}
	handle.Cancel()
	select {
	case value := <-done:
		var result submissionResult
		if json.Unmarshal([]byte(value), &result) != nil || result.Outcome != "retryable" || result.Stage != "auth" {
			t.Fatal("cancelled AUTH lost its structured verdict")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not interrupt AUTH")
	}
}

func TestSubmitCancellationDuringQuitPreservesAcceptedDelivery(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	backend := &submissionSMTPBackend{quitEntered: entered, holdQuit: release}
	cfg := submissionSMTP(t, backend, "implicit")
	handle := NewCancelHandle()
	message, _ := json.Marshal(outgoingFixture())
	done := make(chan string, 1)
	go func() {
		result, _ := Submit(cfg, "secret", nil, "", true, false, string(message), handle)
		done <- result
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("QUIT not reached")
	}
	handle.Cancel()
	select {
	case value := <-done:
		var result submissionResult
		if json.Unmarshal([]byte(value), &result) != nil || result.Outcome != "sent" {
			t.Fatal("accepted delivery became retryable after QUIT cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not interrupt QUIT")
	}
}

func TestSubmitRejectsInvalidArgumentsBeforeDial(t *testing.T) {
	valid := &ConnectConfig{Host: "127.0.0.1", Port: 1, Username: "sender@example.test", TLSMode: "implicit"}
	for _, mutation := range []func(*outgoingSubmission){
		func(m *outgoingSubmission) { m.To = "bad <" },
		func(m *outgoingSubmission) { m.To = "to@example.test\r\nBcc: injected@example.test" },
		func(m *outgoingSubmission) { m.Subject = "subject\nX-Injected: yes" },
		func(m *outgoingSubmission) { m.To = ""; m.CC = ""; m.BCC = "" },
		func(m *outgoingSubmission) { m.To = strings.Repeat("to@example.test,", 101) + "last@example.test" },
		func(m *outgoingSubmission) { m.MessageID = "missing brackets" },
		func(m *outgoingSubmission) { m.InReplyTo = "<valid@example.test>\nX-Evil: yes" },
		func(m *outgoingSubmission) { m.References = []string{"invalid"} },
		func(m *outgoingSubmission) { m.Text = strings.Repeat("x", maxSubmissionTextBytes+1) },
	} {
		message := outgoingFixture()
		mutation(&message)
		data, _ := json.Marshal(message)
		if _, err := Submit(valid, "secret", nil, "", true, false, string(data), nil); err == nil {
			t.Fatal("invalid outgoing message passed validation")
		}
	}
	data, _ := json.Marshal(outgoingFixture())
	for _, cfg := range []*ConnectConfig{nil, {Host: "localhost", Port: 465, Username: "sender@example.test", TLSMode: "none"}, {Host: "localhost\nInjected", Port: 465, Username: "sender@example.test", TLSMode: "implicit"}} {
		if _, err := Submit(cfg, "secret", nil, "", true, false, string(data), nil); err == nil {
			t.Fatal("invalid account passed validation")
		}
	}
	copy := *valid
	copy.RootCAPEM = "not PEM"
	if _, err := Submit(&copy, "secret", nil, "", true, false, string(data), nil); err == nil {
		t.Fatal("invalid trust root passed validation")
	}
	if _, err := Submit(valid, "secret", valid, "", false, false, string(data), nil); err == nil {
		t.Fatal("missing IMAP credential passed validation")
	}
}

func TestSubmitCarriesAttachmentFilesAsMIMEParts(t *testing.T) {
	dir := t.TempDir()
	payload := []byte("%PDF-1.4 the attached report\n")
	path := filepath.Join(dir, "report.pdf")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	backend := &submissionSMTPBackend{}
	cfg := submissionSMTP(t, backend, "implicit")
	message := outgoingFixture()
	message.Attachments = []outgoingAttachment{{Path: path, Filename: "季度报告.pdf", ContentType: "application/pdf"}}
	result, _ := submitFixture(t, cfg, nil, true, message, nil)
	if result.Outcome != "sent" {
		t.Fatalf("unexpected result %#v", result)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	received := string(backend.received)
	if !strings.Contains(received, "multipart/mixed") || !strings.Contains(received, "application/pdf") {
		t.Fatal("the attachment is not a MIME part")
	}
	if !strings.Contains(strings.ReplaceAll(received, "\r\n", ""), base64.StdEncoding.EncodeToString(payload)) {
		t.Fatal("the attachment bytes did not arrive intact")
	}
	if strings.Contains(received, dir) {
		t.Fatal("the local file path leaked into the message")
	}
}

func TestSubmitRejectsUnusableAttachmentsBeforeDial(t *testing.T) {
	valid := &ConnectConfig{Host: "127.0.0.1", Port: 1, Username: "sender@example.test", TLSMode: "implicit"}
	dir := t.TempDir()
	small := filepath.Join(dir, "small.txt")
	if err := os.WriteFile(small, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(dir, "large.bin")
	file, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxSubmissionAttachmentBytes + 1); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	many := make([]outgoingAttachment, maxSubmissionAttachments+1)
	for i := range many {
		many[i] = outgoingAttachment{Path: small, Filename: "a.txt", ContentType: "text/plain"}
	}
	for name, attachments := range map[string][]outgoingAttachment{
		"relative path":     {{Path: "small.txt", Filename: "a.txt"}},
		"unclean path":      {{Path: dir + "/../x/small.txt", Filename: "a.txt"}},
		"missing file":      {{Path: filepath.Join(dir, "missing"), Filename: "a.txt"}},
		"directory":         {{Path: dir, Filename: "a.txt"}},
		"control in name":   {{Path: small, Filename: "a\r\nX-Evil: yes.txt"}},
		"empty name":        {{Path: small, Filename: ""}},
		"over the size cap": {{Path: large, Filename: "large.bin"}},
		"too many":          many,
	} {
		message := outgoingFixture()
		message.Attachments = attachments
		data, _ := json.Marshal(message)
		if _, err := Submit(valid, "secret", nil, "", true, false, string(data), nil); err == nil {
			t.Fatalf("%s passed validation", name)
		}
	}
}
