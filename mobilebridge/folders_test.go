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
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	_ = user.Create("INBOX", nil)
	_ = user.Create("Gesendet", nil)
	backend.AddUser(user)
	caps := goimap.CapSet{goimap.CapIMAP4rev1: {}}
	if advertise {
		caps[goimap.CapSpecialUse] = struct{}{}
		caps[goimap.CapListExtended] = struct{}{}
	}
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &specialUseStub{Session: backend.NewSession()}, nil, nil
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
