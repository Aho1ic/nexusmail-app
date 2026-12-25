package mobilebridge

import (
	"bytes"
	"crypto/tls"
	"encoding/pem"
	"net"
	"testing"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// sentCopyServer serves INBOX plus `boxes` (declared with their special-use attributes), the messages in `sent`
// appended to "Sent" by Message-ID, and returns the config TrashSentCopy dials with and the memory user to inspect.
func sentCopyServer(t *testing.T, move bool, sent []string, boxes ...*goimap.ListData) (*ConnectConfig, *imapmemserver.User) {
	t.Helper()
	return sentCopyServerSearching(t, move, true, sent, boxes...)
}

// sentCopyServerSearching is sentCopyServer on a server whose header search finds nothing unless headerSearch is set.
func sentCopyServerSearching(t *testing.T, move, headerSearch bool, sent []string, boxes ...*goimap.ListData) (*ConnectConfig, *imapmemserver.User) {
	t.Helper()
	cert := loopbackCertificate(t)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	_ = user.Create("INBOX", nil)
	declared := []*goimap.ListData{{Mailbox: "INBOX", Delim: '/'}}
	for _, box := range boxes {
		_ = user.Create(box.Mailbox, nil)
		declared = append(declared, box)
	}
	for _, id := range sent {
		raw := []byte("From: me@example.test\r\nTo: you@example.test\r\nSubject: Report\r\nMessage-ID: " + id +
			"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nhello\r\n")
		if _, err := user.Append("Sent", bytes.NewReader(raw), &goimap.AppendOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	backend.AddUser(user)
	caps := goimap.CapSet{goimap.CapIMAP4rev1: {}, goimap.CapUIDPlus: {}}
	if move {
		caps[goimap.CapMove] = struct{}{}
	}
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &roleStubSession{Session: backend.NewSession(), declared: declared, noHeaderSearch: !headerSearch}, nil, nil
		},
		Caps: caps, InsecureAuth: true,
	})
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); _ = listener.Close() })
	return &ConnectConfig{Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "user", TLSMode: "implicit",
		RootCAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))}, user
}

func mailboxCount(t *testing.T, user *imapmemserver.User, mailbox string) uint32 {
	t.Helper()
	status, err := user.Status(mailbox, &goimap.StatusOptions{NumMessages: true})
	if err != nil || status.NumMessages == nil {
		t.Fatalf("status %s: %v", mailbox, err)
	}
	return *status.NumMessages
}

var (
	sentCopySent  = &goimap.ListData{Mailbox: "Sent", Delim: '/', Attrs: []goimap.MailboxAttr{goimap.MailboxAttrSent}}
	sentCopyTrash = &goimap.ListData{Mailbox: "Trash", Delim: '/', Attrs: []goimap.MailboxAttr{goimap.MailboxAttrTrash}}
)

// Only the message with exactly that Message-ID goes, to the trash: one whose ID merely contains it stays.
func TestTrashSentCopyMovesOnlyThatMessageToTheTrash(t *testing.T) {
	for _, move := range []bool{true, false} {
		cfg, user := sentCopyServer(t, move,
			[]string{"<a1@nexusmail.local>", "<xa1@nexusmail.local>", "<other@example.test>"}, sentCopySent, sentCopyTrash)
		moved, err := TrashSentCopy(cfg, "secret", "<a1@nexusmail.local>", nil)
		if err != nil || moved != 1 {
			t.Fatalf("move=%v: moved %d, %v", move, moved, err)
		}
		if sent, trash := mailboxCount(t, user, "Sent"), mailboxCount(t, user, "Trash"); sent != 2 || trash != 1 {
			t.Fatalf("move=%v: sent %d, trash %d", move, sent, trash)
		}
		// Already gone: nothing to move, and no error.
		if moved, err := TrashSentCopy(cfg, "secret", "<a1@nexusmail.local>", nil); err != nil || moved != 0 {
			t.Fatalf("move=%v: second call moved %d, %v", move, moved, err)
		}
	}
}

// Without a Trash mailbox nothing is erased and the caller hears why; without a Sent mailbox there is nothing to do.
func TestTrashSentCopyNeverErases(t *testing.T) {
	cfg, user := sentCopyServer(t, true, []string{"<a1@nexusmail.local>"}, sentCopySent)
	if _, err := TrashSentCopy(cfg, "secret", "<a1@nexusmail.local>", nil); err == nil {
		t.Fatal("no trash mailbox must fail")
	}
	if mailboxCount(t, user, "Sent") != 1 {
		t.Fatal("the sent copy must stay")
	}
	cfg, _ = sentCopyServer(t, true, nil, sentCopyTrash)
	if moved, err := TrashSentCopy(cfg, "secret", "<a1@nexusmail.local>", nil); err != nil || moved != 0 {
		t.Fatalf("no sent mailbox: moved %d, %v", moved, err)
	}
	if _, err := TrashSentCopy(cfg, "secret", "not-an-id", nil); err == nil {
		t.Fatal("an invalid Message-ID must be refused before dialing")
	}
}
