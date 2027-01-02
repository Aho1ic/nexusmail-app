package mobilebridge

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"

	"nexusmail/internal/mail"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

func receiptFixture() outgoingSubmission {
	return outgoingSubmission{
		MessageID: "<receipt-1@example.test>", FromAddress: "me@example.test", To: "ann@example.test", Subject: "已读回执：报价",
		Text: "你的邮件已经显示。", References: []string{},
		Receipt: &outgoingReceipt{FinalRecipient: "me@example.test", OriginalMessageID: `<1154.JavaMail."ann@example.test"@host-07>`},
	}
}

func TestSubmitSendsAReceiptFromTheMailboxAndFilesNoCopy(t *testing.T) {
	backend := &submissionSMTPBackend{}
	smtp := submissionSMTP(t, backend, "implicit")
	// serverSavesSent: nothing is appended, and no IMAP server is needed for it.
	result, _ := submitFixture(t, smtp, nil, true, receiptFixture(), nil)
	if result.Outcome != "sent" || result.MessageID != "<receipt-1@example.test>" {
		t.Fatalf("result %+v", result)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	report := mail.ReportFromMessage(backend.received, "")
	want := mail.Report{Kind: "receipt", Outcome: "displayed", OriginalIDs: []string{`<1154.JavaMail."ann@example.test"@host-07>`}, Recipient: "me@example.test"}
	if !reflect.DeepEqual(report, want) {
		t.Errorf("report %+v", report)
	}
	if bytes.Contains(backend.received, []byte("In-Reply-To")) || !bytes.Contains(backend.received, []byte("Auto-Submitted: auto-replied")) ||
		!reflect.DeepEqual(backend.recipients, []string{"ann@example.test"}) {
		t.Errorf("recipients %v, document:\n%s", backend.recipients, backend.received)
	}
}

// Nothing rides along with a receipt, and nothing in it can end a line of its machine half.
func TestASubmissionRefusesAReceiptThatIsMoreThanOne(t *testing.T) {
	for name, change := range map[string]func(*outgoingSubmission){
		"HTML":                    func(m *outgoingSubmission) { m.HTML = "<p>x</p>" },
		"an In-Reply-To":          func(m *outgoingSubmission) { m.InReplyTo = "<a@b.test>" },
		"references":              func(m *outgoingSubmission) { m.References = []string{"<a@b.test>"} },
		"a calendar":              func(m *outgoingSubmission) { m.CalendarReply = calendarReplyFixture },
		"a file":                  func(m *outgoingSubmission) { m.Attachments = []outgoingAttachment{{Path: "/x", Filename: "x"}} },
		"no address":              func(m *outgoingSubmission) { m.Receipt.FinalRecipient = "" },
		"a name with the address": func(m *outgoingSubmission) { m.Receipt.FinalRecipient = "Me <me@example.test>" },
		"another line":            func(m *outgoingSubmission) { m.Receipt.FinalRecipient = "me@example.test\r\nX: y" },
		"an address in Chinese":   func(m *outgoingSubmission) { m.Receipt.FinalRecipient = "我@example.test" },
		"an id with a line end":   func(m *outgoingSubmission) { m.Receipt.OriginalMessageID = "<a@b\r\nX: y>" },
		"an id with a space":      func(m *outgoingSubmission) { m.Receipt.OriginalMessageID = "<a@b c>" },
		"two ids":                 func(m *outgoingSubmission) { m.Receipt.OriginalMessageID = "<a@b><c@d>" },
		"an id without brackets":  func(m *outgoingSubmission) { m.Receipt.OriginalMessageID = "a@b.test" },
		"an id in Chinese":        func(m *outgoingSubmission) { m.Receipt.OriginalMessageID = "<信@b.test>" },
		"an endless id":           func(m *outgoingSubmission) { m.Receipt.OriginalMessageID = "<" + strings.Repeat("a", 900) + "@b.test>" },
	} {
		message := receiptFixture()
		change(&message)
		if _, _, _, err := composeSubmission("me@example.test", message, false); err == nil {
			t.Errorf("%s passed", name)
		}
	}
	message := receiptFixture()
	message.Receipt.OriginalMessageID = ""
	if raw, envelope, _, err := composeSubmission("me@example.test", message, false); err != nil || envelope != "me@example.test" || bytes.Contains(raw, []byte("References")) {
		t.Errorf("a receipt of mail without an id: %q, %v", envelope, err)
	}
}

func TestTheParsedMessageSaysWhoAsksAndWhatAReportSays(t *testing.T) {
	read := func(raw string) (asks mail.ReceiptRequest, report mail.Report) {
		encoded, err := ParseMIMEJSON([]byte(strings.ReplaceAll(raw, "\n", "\r\n")))
		if err != nil {
			t.Fatal(err)
		}
		var parsed ParsedMessage
		if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(parsed.ReceiptRequestJSON), &asks); err != nil || asks.To == nil {
			t.Fatalf("request %q: %v", parsed.ReceiptRequestJSON, err)
		}
		if err := json.Unmarshal([]byte(parsed.ReportJSON), &report); err != nil {
			t.Fatalf("report %q: %v", parsed.ReportJSON, err)
		}
		return asks, report
	}
	asks, report := read("From: ann@example.test\nDisposition-Notification-To: Ann@example.test, bob@example.test\n\nHello\n")
	if !reflect.DeepEqual(asks.To, []string{"ann@example.test", "bob@example.test"}) || asks.List || report.Kind != "" {
		t.Errorf("a letter that asks: %v, %+v", asks, report)
	}
	// HTML alone, as QQ's web mail writes it.
	asks, report = read("From: ann@example.test\nIn-Reply-To: <sent-1@example.test>\nContent-Type: text/html; charset=utf-8\n\n<div>您发送的这封邮件已经被打开。</div>&nbsp;\n")
	if len(asks.To) != 0 || report.Kind != "receipt" || !report.Worded || !reflect.DeepEqual(report.OriginalIDs, []string{"<sent-1@example.test>"}) {
		t.Errorf("a receipt in words: %v, %+v", asks, report)
	}
}

// flagSession is a server that keeps only the flags it names.
type flagSession struct {
	imapserver.Session
	kept   []goimap.Flag
	stored *[]goimap.Flag
}

func (s flagSession) Select(name string, options *goimap.SelectOptions) (*goimap.SelectData, error) {
	data, err := s.Session.Select(name, options)
	if err == nil {
		data.PermanentFlags = s.kept
	}
	return data, err
}

func (s flagSession) Store(w *imapserver.FetchWriter, set goimap.NumSet, flags *goimap.StoreFlags, options *goimap.StoreOptions) error {
	*s.stored = append(*s.stored, flags.Flags...)
	return s.Session.Store(w, set, flags, options)
}

func flaggingSession(t *testing.T, kept []goimap.Flag) (*Session, *[]goimap.Flag) {
	t.Helper()
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	_ = user.Create("INBOX", nil)
	raw := "From: Ann <ann@example.test>\r\nTo: me@example.test\r\nDisposition-Notification-To: ann@example.test\r\n" +
		"Message-Id: <quote@example.test>\r\n\r\nhello\r\n"
	for _, flags := range [][]goimap.Flag{nil, {"$mdnsent", goimap.FlagSeen}} {
		if _, err := user.Append("INBOX", bytes.NewReader([]byte(raw)), &goimap.AppendOptions{Flags: flags}); err != nil {
			t.Fatal(err)
		}
	}
	backend.AddUser(user)
	stored := &[]goimap.Flag{}
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return flagSession{Session: backend.NewSession(), kept: kept, stored: stored}, nil, nil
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
	return session, stored
}

func listed(t *testing.T, session *Session, uids string) []MessageInfo {
	t.Helper()
	data, err := session.FetchHeadersJSON("INBOX", uids)
	if err != nil {
		t.Fatal(err)
	}
	var rows []MessageInfo
	if err := json.Unmarshal([]byte(data), &rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestTheListSaysWhoAsksAndWhetherAReceiptWentOut(t *testing.T) {
	session, _ := flaggingSession(t, []goimap.Flag{goimap.FlagWildcard})
	rows := listed(t, session, "[1,2]")
	if len(rows) != 2 || !reflect.DeepEqual(rows[0].AsksReceipt, []string{"ann@example.test"}) || rows[0].IsReceiptSent || !rows[1].IsReceiptSent || rows[0].Report != "" {
		t.Fatalf("rows %+v", rows)
	}
	encoded, _ := json.Marshal(MessageInfo{UID: 1, Unavailable: true})
	if !strings.Contains(string(encoded), `"asksReceipt":null`) {
		t.Errorf("a header nobody read says that nobody asks: %s", encoded)
	}
}

func TestSetReceiptSentAsksOnlyAServerThatKeepsIt(t *testing.T) {
	for name, c := range map[string]struct {
		kept []goimap.Flag
		sets bool
	}{
		"any keyword":  {[]goimap.Flag{goimap.FlagSeen, goimap.FlagWildcard}, true},
		"this keyword": {[]goimap.Flag{goimap.FlagSeen, "$mdnsent"}, true},
		"no keyword":   {[]goimap.Flag{goimap.FlagSeen}, false},
		"says nothing": {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			session, stored := flaggingSession(t, c.kept)
			validity := actionValidity(t, session)
			err := session.SetReceiptSent("INBOX", validity, 1, nil)
			if c.sets {
				if err != nil || !slices.Contains(*stored, goimap.FlagMDNSent) || !listed(t, session, "[1]")[0].IsReceiptSent {
					t.Fatalf("not set: %v, %v", err, *stored)
				}
				if err := session.SetReceiptSent("INBOX", validity+1, 1, nil); err == nil {
					t.Error("set in a mailbox that was numbered anew")
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), CodeUnsupported) || len(*stored) != 0 {
				t.Fatalf("asked all the same: %v, %v", err, *stored)
			}
		})
	}
}
