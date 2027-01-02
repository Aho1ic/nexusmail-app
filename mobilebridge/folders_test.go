package mobilebridge

import (
	"crypto/tls"
	"encoding/json"
	"net"
	"strings"
	"testing"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// specialUseStub reports the German-named sent folder's \Sent flag only when the LIST asks for it with RETURN
// (SPECIAL-USE), as some real servers do. The in-memory server cannot stand in here: its Create ignores special-use.
type specialUseStub struct{ imapserver.Session }

func (s *specialUseStub) List(w *imapserver.ListWriter, ref string, patterns []string, options *goimap.ListOptions) error {
	if err := w.WriteList(&goimap.ListData{Mailbox: "INBOX", Delim: '/'}); err != nil {
		return err
	}
	sent := &goimap.ListData{Mailbox: "Gesendet", Delim: '/'}
	if options != nil && options.ReturnSpecialUse {
		sent.Attrs = []goimap.MailboxAttr{goimap.MailboxAttrSent}
	}
	return w.WriteList(sent)
}

// specialUseSession connects to a server that has a sent folder named in German.
func specialUseSession(t *testing.T, advertise bool) *Session {
	t.Helper()
	caps := goimap.CapSet{goimap.CapIMAP4rev1: {}}
	if advertise {
		caps[goimap.CapSpecialUse] = struct{}{}
		caps[goimap.CapListExtended] = struct{}{}
	}
	return folderSession(t, []string{"INBOX", "Gesendet"}, caps,
		func(session imapserver.Session) imapserver.Session { return &specialUseStub{Session: session} })
}

// folderSession connects to a server with these mailboxes, whose sessions the test may change.
func folderSession(t *testing.T, mailboxes []string, caps goimap.CapSet, change func(imapserver.Session) imapserver.Session) *Session {
	t.Helper()
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	for _, mailbox := range mailboxes {
		_ = user.Create(mailbox, nil)
	}
	backend.AddUser(user)
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return change(backend.NewSession()), nil, nil
		},
		Caps: caps, InsecureAuth: true,
	})
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); _ = listener.Close() })
	session, err := Dial(&ConnectConfig{Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "user", TLSMode: "implicit"}, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestListFoldersAsksForSpecialUseFlags(t *testing.T) {
	for _, advertise := range []bool{true, false} {
		session := specialUseSession(t, advertise)
		raw, err := session.ListFoldersJSON()
		if err != nil {
			t.Fatalf("advertise=%v: list: %v", advertise, err)
		}
		var folders []folderInfo
		if err := json.Unmarshal([]byte(raw), &folders); err != nil {
			t.Fatal(err)
		}
		flagged := false
		for _, folder := range folders {
			if folder.Name != "Gesendet" {
				continue
			}
			for _, attribute := range folder.Attributes {
				if strings.EqualFold(attribute, string(goimap.MailboxAttrSent)) {
					flagged = true
				}
			}
		}
		// A server without SPECIAL-USE gets the plain LIST it always got, so the flag is only expected when advertised.
		if flagged != advertise {
			t.Errorf("advertise=%v: Gesendet flagged \\Sent = %v", advertise, flagged)
		}
	}
}

// statusStub answers STATUS of the mailbox "Asked" with whatever the test says, and of any other as the server does.
type statusStub struct {
	imapserver.Session
	answer error
}

func (s *statusStub) Status(mailbox string, options *goimap.StatusOptions) (*goimap.StatusData, error) {
	if mailbox == "Asked" && s.answer != nil {
		return nil, s.answer
	}
	return s.Session.Status(mailbox, options)
}

// A folder the list left out is gone only when the server says so of its name; anything else says nothing about it.
func TestMailboxMissingBelievesOnlyThatAnswer(t *testing.T) {
	no := func(code goimap.ResponseCode, text string) error {
		return &goimap.Error{Type: goimap.StatusResponseTypeNo, Code: code, Text: text}
	}
	for _, test := range []struct {
		name    string
		mailbox string
		answer  error
		missing bool
		fails   bool
	}{
		{name: "there", mailbox: "Asked"},
		{name: "gone", mailbox: "Nowhere", missing: true},
		{name: "gone, without a code", mailbox: "Asked", answer: no("", "STATUS Mailbox doesn't exist"), missing: true},
		{name: "gone, may be created", mailbox: "Asked", answer: no(goimap.ResponseCodeTryCreate, "No such mailbox"), missing: true},
		{name: "QQ is busy", mailbox: "Asked", answer: no("", "System busy!"), fails: true},
		{name: "NetEase holds the account", mailbox: "Asked", answer: no("", "STATUS Unsafe Login. Please contact kefu@188.com for help"), fails: true},
		{name: "in use", mailbox: "Asked", answer: no(goimap.ResponseCodeInUse, "Mailbox is in use"), fails: true},
		{name: "no permission", mailbox: "Asked", answer: no(goimap.ResponseCodeNoPerm, "Permission denied"), fails: true},
		{name: "not understood", mailbox: "Asked", answer: &goimap.Error{Type: goimap.StatusResponseTypeBad, Text: "Unknown command"}, fails: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := statusSession(t, test.answer)
			if _, err := session.SelectFolderJSON("INBOX"); err != nil {
				t.Fatal(err)
			}
			missing, err := session.MailboxMissing(test.mailbox)
			if missing != test.missing || (err != nil) != test.fails {
				t.Errorf("missing=%v err=%v", missing, err)
			}
			if session.opened.name != "INBOX" {
				t.Errorf("the open mailbox is %q", session.opened.name)
			}
		})
	}
}

// statusSession connects to a server with an INBOX and the mailbox "Asked".
func statusSession(t *testing.T, answer error) *Session {
	t.Helper()
	return folderSession(t, []string{"INBOX", "Asked"}, goimap.CapSet{goimap.CapIMAP4rev1: {}},
		func(session imapserver.Session) imapserver.Session {
			return &statusStub{Session: session, answer: answer}
		})
}
