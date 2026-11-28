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
	if row.DateMs == 0 {
		t.Error("DateMs is zero")
	}
}
