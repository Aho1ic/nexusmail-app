package mobilebridge

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// watchedMailbox is an INBOX, a session that reads it, and the commands the server was sent.
type watchedMailbox struct {
	*Session
	user     *imapmemserver.User
	mu       sync.Mutex
	partial  string
	commands []string
}

func (m *watchedMailbox) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lines := strings.Split(m.partial+string(p), "\r\n")
	m.partial = lines[len(lines)-1]
	for _, line := range lines[:len(lines)-1] {
		fields := strings.Fields(line)
		if len(fields) > 1 && strings.HasPrefix(fields[0], "T") && fields[1] != "OK" && fields[1] != "NO" && fields[1] != "BAD" {
			command := fields[1]
			if command == "UID" {
				command += " " + fields[2]
			}
			m.commands = append(m.commands, command)
		}
	}
	return len(p), nil
}

// asked is what the server was sent since the last call.
func (m *watchedMailbox) asked() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	defer func() { m.commands = nil }()
	return strings.Join(m.commands, ", ")
}

func (m *watchedMailbox) deliver(t *testing.T, body string) {
	t.Helper()
	raw := "From: a@example.com\r\nSubject: x\r\n\r\n" + body
	if _, err := m.user.Append("INBOX", bytes.NewReader([]byte(raw)), &goimap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
}

func startWatchedMailbox(t *testing.T) *watchedMailbox {
	t.Helper()
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	_ = user.Create("INBOX", nil)
	_ = user.Create("Other", nil)
	backend.AddUser(user)
	mailbox := &watchedMailbox{user: user}
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return backend.NewSession(), nil, nil
		},
		Caps: goimap.CapSet{goimap.CapIMAP4rev1: {}, goimap.CapMove: {}}, InsecureAuth: true, DebugWriter: mailbox,
	})
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() { defer close(served); _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = listener.Close(); <-served; _ = server.Close() })
	session, err := Dial(&ConnectConfig{
		Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "user", TLSMode: "implicit",
	}, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	mailbox.Session = session
	previous := openedFresh
	openedFresh = time.Hour
	t.Cleanup(func() { openedFresh = previous })
	return mailbox
}

func (m *watchedMailbox) where(t *testing.T) (validity int64, next int64) {
	t.Helper()
	encoded, err := m.SelectFolderJSON("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	var state struct{ UIDValidity, UIDNext int64 }
	if err := json.Unmarshal([]byte(encoded), &state); err != nil {
		t.Fatal(err)
	}
	return state.UIDValidity, state.UIDNext
}

// A sync and the bodies of what it found open the mailbox once: every other SELECT was a round trip the person waited.
func TestAMailboxThatIsOpenIsNotOpenedAgain(t *testing.T) {
	mailbox := startWatchedMailbox(t)
	mailbox.deliver(t, "one")
	mailbox.deliver(t, "two")
	mailbox.asked()

	validity, _ := mailbox.where(t)
	if _, err := mailbox.ListMessagesJSON("INBOX", 50); err != nil {
		t.Fatal(err)
	}
	if _, err := mailbox.FetchReaderJSON("INBOX", 2, validity); err != nil {
		t.Fatal(err)
	}
	if got := mailbox.asked(); got != "SELECT, UID SEARCH, UID FETCH, UID FETCH" {
		t.Fatalf("asked %s", got)
	}
}

func TestAMailboxIsOpenedAgainForWhatTheLastTimeDidNotCount(t *testing.T) {
	mailbox := startWatchedMailbox(t)
	mailbox.deliver(t, "one")
	validity, _ := mailbox.where(t)
	mailbox.deliver(t, "two")
	mailbox.asked()

	encoded, err := mailbox.FetchReaderJSON("INBOX", 2, validity)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(encoded, "two") {
		t.Fatalf("the new message is not the one that was read: %s", encoded)
	}
	if got := mailbox.asked(); got != "SELECT, UID FETCH" {
		t.Fatalf("asked %s for mail newer than the last SELECT", got)
	}

	// Another mailbox in between.
	if _, err := mailbox.SelectFolderJSON("Other"); err != nil {
		t.Fatal(err)
	}
	mailbox.asked()
	if _, err := mailbox.FetchHeadersJSON("INBOX", "[1]"); err != nil {
		t.Fatal(err)
	}
	if got := mailbox.asked(); got != "SELECT, UID FETCH" {
		t.Fatalf("asked %s after another mailbox was open", got)
	}

	// A mailbox that cannot be opened leaves none open.
	if _, err := mailbox.SelectFolderJSON("Missing"); err == nil {
		t.Fatal("a missing mailbox was opened")
	}
	mailbox.asked()
	if _, err := mailbox.FetchReaderJSON("INBOX", 1, validity); err != nil {
		t.Fatal(err)
	}
	if got := mailbox.asked(); got != "SELECT, UID FETCH" {
		t.Fatalf("asked %s after a SELECT that failed", got)
	}
}

func (m *watchedMailbox) newest(t *testing.T) int {
	t.Helper()
	encoded, err := m.ListMessagesJSON("INBOX", 50)
	if err != nil {
		t.Fatal(err)
	}
	var listed []MessageInfo
	if err := json.Unmarshal([]byte(encoded), &listed); err != nil {
		t.Fatal(err)
	}
	return len(listed)
}

// Someone who comes back to an open mailbox is shown what came meanwhile, however soon: the push extension looks twice
// within a second or two when it finds nothing new at first.
func TestTheNewestPageIsNotReadFromAnOldCount(t *testing.T) {
	mailbox := startWatchedMailbox(t)
	mailbox.deliver(t, "one")
	mailbox.where(t)
	if got := mailbox.newest(t); got != 1 {
		t.Fatalf("%d messages, want 1", got)
	}
	mailbox.deliver(t, "two")
	if got := mailbox.newest(t); got != 2 {
		t.Fatalf("%d messages at the second look, want 2", got)
	}

	mailbox.where(t)
	openedFresh = 0
	mailbox.deliver(t, "three")
	if got := mailbox.newest(t); got != 3 {
		t.Fatalf("%d messages after a while, want 3", got)
	}

	// What this connection moved away is not counted either.
	openedFresh = time.Hour
	validity, _ := mailbox.where(t)
	if err := mailbox.MoveMessages("INBOX", validity, "[1]", "Other", nil); err != nil {
		t.Fatal(err)
	}
	if got := mailbox.newest(t); got != 2 {
		t.Fatalf("%d messages after a move, want 2", got)
	}
}

// Another device takes a message away, or another comes, between the look at the mailbox and its newest page: new mail is
// read by number there, and the server says so with it. A page counted from before would be short, and a sync takes a short
// page for all there is.
func TestTheNewestPageIsCountedAgainWhenTheServerSaysItChanged(t *testing.T) {
	mailbox := startWatchedMailbox(t)
	for range 60 {
		mailbox.deliver(t, "text")
	}
	validity, _ := mailbox.where(t)
	other, err := Dial(&mailbox.config, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if err := other.MoveMessages("INBOX", validity, "[60]", "Other", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mailbox.FetchHeadersJSON("INBOX", "[59]"); err != nil {
		t.Fatal(err)
	}
	if got := mailbox.newest(t); got != 50 {
		t.Fatalf("%d messages in the newest page, want 50", got)
	}

	mailbox.where(t)
	mailbox.deliver(t, "one more")
	if _, err := mailbox.FetchHeadersJSON("INBOX", "[59]"); err != nil {
		t.Fatal(err)
	}
	encoded, err := mailbox.ListMessagesJSON("INBOX", 50)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(encoded, `"uid":61,`) {
		t.Fatal("the message the server had already spoken of is not in the newest page")
	}
}

func TestAnOpenMailboxStillChecksItsEpoch(t *testing.T) {
	mailbox := startWatchedMailbox(t)
	mailbox.deliver(t, "one")
	validity, _ := mailbox.where(t)
	if _, err := mailbox.FetchReaderJSON("INBOX", 1, validity+1); err == nil {
		t.Fatal("a message was read under another epoch's number")
	}
}

func TestASmallMessageIsReadAndALargeOneLeftAlone(t *testing.T) {
	mailbox := startWatchedMailbox(t)
	mailbox.deliver(t, "short")
	mailbox.deliver(t, strings.Repeat("0123456789", 1000))
	validity, _ := mailbox.where(t)
	encoded, err := mailbox.FetchSmallReaderJSON("INBOX", 1, validity, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(encoded, "short") {
		t.Fatalf("the text is missing: %s", encoded)
	}
	_, err = mailbox.FetchSmallReaderJSON("INBOX", 2, validity, 4096)
	var bridge *BridgeError
	if !errors.As(err, &bridge) || bridge.Code != CodeTooLarge {
		t.Fatalf("err = %v, want %s", err, CodeTooLarge)
	}
	// The connection is as good as before, and the whole of it can still be had.
	if _, err := mailbox.FetchReaderJSON("INBOX", 2, validity); err != nil {
		t.Fatal(err)
	}
}
