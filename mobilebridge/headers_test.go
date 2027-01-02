package mobilebridge

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"testing"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// envelopeRefusingSession fails any FETCH that asks for ENVELOPE or for
// HEADER.FIELDS, the two requests QQ answers wrongly: some envelopes come back
// with unescaped quotes, which makes go-imap drop the connection, and
// HEADER.FIELDS (sent by go-imap with quoted names) comes back empty.
type envelopeRefusingSession struct{ imapserver.Session }

func (s envelopeRefusingSession) Fetch(w *imapserver.FetchWriter, numSet goimap.NumSet, options *goimap.FetchOptions) error {
	if options.Envelope {
		return errors.New("ENVELOPE requested")
	}
	for _, section := range options.BodySection {
		if len(section.HeaderFields) > 0 {
			return errors.New("HEADER.FIELDS requested")
		}
	}
	return s.Session.Fetch(w, numSet, options)
}

func TestFetchHeadersReadsRawHeaderNotEnvelope(t *testing.T) {
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	_ = user.Create("INBOX", nil)
	raw := "From: =?UTF-8?B?5bel5L+h6YOo?= <zwfw-info@miit.gov.cn>\r\n" +
		"To: user@example.invalid\r\n" +
		"Subject: say \"zap\" now\r\n" +
		"Date: Tue, 11 Nov 2026 01:22:03 +0000\r\n" +
		"Message-Id: <1154821451.JavaMail.\"zwfw-info@miit.gov.cn\"@jszt-idc07>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=B\r\n\r\n" +
		"--B\r\nContent-Type: text/plain\r\n\r\nhi\r\n--B--\r\n"
	if _, err := user.Append("INBOX", bytes.NewReader([]byte(raw)), &goimap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	backend.AddUser(user)
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return envelopeRefusingSession{backend.NewSession()}, nil, nil
		},
		Caps: goimap.CapSet{goimap.CapIMAP4rev1: {}}, InsecureAuth: true,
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

	data, err := session.FetchHeadersJSON("INBOX", "[1]")
	if err != nil {
		t.Fatal(err)
	}
	var rows []MessageInfo
	if err := json.Unmarshal([]byte(data), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("rows = %s (%v)", data, err)
	}
	row := rows[0]
	if row.Subject != `say "zap" now` {
		t.Errorf("Subject = %q", row.Subject)
	}
	if want := `<1154821451.JavaMail."zwfw-info@miit.gov.cn"@jszt-idc07>`; row.MessageID != want {
		t.Errorf("MessageID = %q, want %q", row.MessageID, want)
	}
	if row.From != "工信部 <zwfw-info@miit.gov.cn>" {
		t.Errorf("From = %q", row.From)
	}
	if !row.HasAttachments {
		t.Error("multipart/mixed lost its attachment hint")
	}
	if row.DateMs == 0 || row.ArrivedMs != 0 {
		t.Errorf("DateMs = %d, ArrivedMs = %d: the first is the server's time, and there is no other", row.DateMs, row.ArrivedMs)
	}
}

// The list fetch carries what the "待回复" view and reply tracking need: who the mail was addressed to, what it
// replies to, whether it was answered, and whether it came from a list or a machine.
func TestFetchHeadersCarriesRecipientsReplyAndBulk(t *testing.T) {
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	_ = user.Create("INBOX", nil)
	personal := "From: Ann <ann@example.test>\r\n" +
		"To: Me <ME@example.test>, other@example.test\r\n" +
		"Cc: copy@example.test\r\n" +
		"Subject: Re: plan\r\n" +
		"In-Reply-To: <sent-1@nexusmail.local> <older@example.test>\r\n" +
		"Message-Id: <reply-1@example.test>\r\n\r\nhello\r\n"
	news := "From: News <news@example.test>\r\nTo: me@example.test\r\nSubject: Weekly\r\n" +
		"List-Unsubscribe: <mailto:leave@example.test>\r\nMessage-Id: <n1@example.test>\r\n\r\nbody\r\n"
	away := "From: Ann <ann@example.test>\r\nTo: me@example.test\r\nSubject: Away\r\nAuto-Submitted: auto-replied\r\n" +
		"In-Reply-To: <sent-1@nexusmail.local>\r\nMessage-Id: <away-1@example.test>\r\n\r\nback Monday\r\n"
	if _, err := user.Append("INBOX", bytes.NewReader([]byte(personal)), &goimap.AppendOptions{Flags: []goimap.Flag{goimap.FlagAnswered}}); err != nil {
		t.Fatal(err)
	}
	if _, err := user.Append("INBOX", bytes.NewReader([]byte(news)), &goimap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := user.Append("INBOX", bytes.NewReader([]byte(away)), &goimap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	backend.AddUser(user)
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return backend.NewSession(), nil, nil
		},
		Caps: goimap.CapSet{goimap.CapIMAP4rev1: {}}, InsecureAuth: true,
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

	data, err := session.FetchHeadersJSON("INBOX", "[1,2]")
	if err != nil {
		t.Fatal(err)
	}
	var rows []MessageInfo
	if err := json.Unmarshal([]byte(data), &rows); err != nil || len(rows) != 2 {
		t.Fatalf("rows = %s (%v)", data, err)
	}
	reply, list := rows[0], rows[1]
	if reply.UID != 1 {
		reply, list = list, reply
	}
	if !reply.IsAnswered || reply.IsBulk {
		t.Errorf("reply answered=%v bulk=%v", reply.IsAnswered, reply.IsBulk)
	}
	if reply.InReplyTo != "<sent-1@nexusmail.local>" {
		t.Errorf("InReplyTo = %q", reply.InReplyTo)
	}
	if len(reply.To) != 2 || reply.To[0] != "me@example.test" || len(reply.Cc) != 1 || reply.Cc[0] != "copy@example.test" {
		t.Errorf("To = %v, Cc = %v", reply.To, reply.Cc)
	}
	if list.IsAnswered || !list.IsBulk || list.InReplyTo != "" {
		t.Errorf("list answered=%v bulk=%v inReplyTo=%q", list.IsAnswered, list.IsBulk, list.InReplyTo)
	}
	if reply.Category != "" || list.Category != "subscription" {
		t.Errorf("category reply=%q list=%q", reply.Category, list.Category)
	}

	// An automatic answer says so, and an ordinary one says it is not one rather than nothing.
	data, err = session.FetchHeadersJSON("INBOX", "[3]")
	if err != nil {
		t.Fatal(err)
	}
	rows = nil
	if err := json.Unmarshal([]byte(data), &rows); err != nil || len(rows) != 1 || !rows[0].IsAutoReply {
		t.Fatalf("automatic reply = %s (%v)", data, err)
	}
	if reply.IsAutoReply || list.IsAutoReply || !bytes.Contains([]byte(data), []byte(`"isAutoReply":true`)) {
		t.Errorf("isAutoReply reply=%v list=%v", reply.IsAutoReply, list.IsAutoReply)
	}
}
