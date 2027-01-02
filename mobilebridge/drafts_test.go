package mobilebridge

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

func TestDraftCopyReadsBackAsItWasWritten(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "photo.png")
	if err := os.WriteFile(image, []byte("png bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	rich := `{"version":1,"length":5,"spans":[{"start":0,"length":5,"style":{"rawValue":1}}],"images":[{"at":5,"id":"i1@nexusmail.local"}]}`
	raw, err := composeDraft("me@example.com", outgoingDraft{
		outgoingSubmission: outgoingSubmission{
			MessageID: "<0d9e-41@nexusmail.local>", To: "Zhang San <z@example.com>", BCC: "hidden@example.com",
			Subject: "周报草稿", Text: "hello", HTML: `<p><b>hello</b><img src="cid:i1@nexusmail.local"></p>`,
			Attachments: []outgoingAttachment{{Path: image, Filename: "photo.png", ContentType: "image/png", ContentID: "i1@nexusmail.local"}},
		},
		Rich: rich,
	})
	if err != nil {
		t.Fatal(err)
	}
	draft, err := readDraft(raw, filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	if draft.MessageID != "<0d9e-41@nexusmail.local>" || draft.Subject != "周报草稿" || draft.Text != "hello" {
		t.Fatalf("draft = %+v", draft)
	}
	// A draft keeps its Bcc: it is read back by the author, never delivered as is.
	if !strings.Contains(draft.To, "z@example.com") || draft.BCC != "hidden@example.com" {
		t.Fatalf("recipients = %q / %q", draft.To, draft.BCC)
	}
	if draft.Rich != rich {
		t.Fatalf("rich = %q", draft.Rich)
	}
	if len(draft.Attachments) != 1 || draft.Attachments[0].ContentID != "i1@nexusmail.local" || draft.Attachments[0].Filename != "photo.png" {
		t.Fatalf("attachments = %+v", draft.Attachments)
	}
	if data, err := os.ReadFile(draft.Attachments[0].Path); err != nil || string(data) != "png bytes" {
		t.Fatalf("attachment bytes = %q, %v", data, err)
	}
}

// The self-hosted web page writes drafts with more files than one message carries. Such a draft goes to the app and back
// whole; it is sending that refuses it.
func TestADraftHoldsMoreFilesThanOneMessageCarries(t *testing.T) {
	dir := t.TempDir()
	file := func(name string, size int) outgoingAttachment {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, bytes.Repeat([]byte("x"), size), 0o600); err != nil {
			t.Fatal(err)
		}
		return outgoingAttachment{Path: path, Filename: name, ContentType: "application/pdf"}
	}
	many := []outgoingAttachment{}
	for i := range maxSubmissionAttachments + 1 {
		many = append(many, file(fmt.Sprintf("%d.pdf", i), 1))
	}
	for name, files := range map[string][]outgoingAttachment{"large": {file("large.pdf", maxSubmissionAttachmentBytes+1)}, "many": many} {
		input := outgoingSubmission{MessageID: "<a1@nexusmail.local>", To: "z@example.com", Subject: "Files", Text: "see attached", Attachments: files}
		raw, err := composeDraft("me@example.com", outgoingDraft{outgoingSubmission: input})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		draft, err := readDraft(raw, filepath.Join(dir, "out", name))
		if err != nil || len(draft.Attachments) != len(files) {
			t.Fatalf("%s: read back %d files, %v", name, len(draft.Attachments), err)
		}
		if _, _, _, err := composeSubmission("me@example.com", input, false); err == nil {
			t.Fatalf("%s: it could be sent", name)
		}
	}
	tooMany := outgoingSubmission{MessageID: "<a1@nexusmail.local>", Attachments: []outgoingAttachment{file("huge.pdf", maxDraftAttachmentBytes+1)}}
	if _, err := composeDraft("me@example.com", outgoingDraft{outgoingSubmission: tooMany}); err == nil {
		t.Fatal("a copy no device could read back was written")
	}
}

// A reply left empty on the Mac is taken away there. The answer written in the same draft on the phone since stays.
func TestDeletingADraftUpToACopyLeavesTheNewerOne(t *testing.T) {
	drafts := &goimap.ListData{Mailbox: "Drafts", Delim: '/', Attrs: []goimap.MailboxAttr{goimap.MailboxAttrDrafts}}
	cfg, user := sentCopyServer(t, true, nil, drafts)
	save := func(id, text string) int64 {
		raw := "Message-ID: " + id + "\r\nFrom: me@example.com\r\nSubject: x\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + text + "\r\n"
		data, err := user.Append("Drafts", strings.NewReader(raw), &goimap.AppendOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return int64(data.UID)
	}
	listed := func() []listedDraft {
		out, err := ListDraftsJSON(cfg, "secret", nil)
		if err != nil {
			t.Fatal(err)
		}
		var listing draftListing
		if err := json.Unmarshal([]byte(out), &listing); err != nil {
			t.Fatal(err)
		}
		return listing.Drafts
	}
	first, other := save("<a1@nexusmail.local>", "quote"), save("<b2@nexusmail.local>", "another draft")
	newer := save("<a1@nexusmail.local>", "the answer")
	if err := DeleteDraft(cfg, "secret", "<a1@nexusmail.local>", first, nil); err != nil {
		t.Fatal(err)
	}
	if left := listed(); len(left) != 2 || left[0].UID != newer || left[1].UID != other || left[0].TooLarge {
		t.Fatalf("left %+v", left)
	}

	// One that will not be read is said to be so in the listing, before anything of it is downloaded.
	defer func(limit int64) { fetchLimit = limit }(fetchLimit)
	fetchLimit = 10
	if left := listed(); !left[0].TooLarge {
		t.Fatalf("left %+v", left)
	}

	// Deleted by the person, or sent: every copy goes.
	save("<a1@nexusmail.local>", "one more")
	if err := DeleteDraft(cfg, "secret", "<a1@nexusmail.local>", 0, nil); err != nil {
		t.Fatal(err)
	}
	if left := listed(); len(left) != 1 || left[0].UID != other {
		t.Fatalf("left %+v", left)
	}
}

func TestADraftNeedsNoRecipients(t *testing.T) {
	raw, err := composeDraft("me@example.com", outgoingDraft{outgoingSubmission: outgoingSubmission{
		MessageID: "<a1@nexusmail.local>", To: "still typing <", Subject: "想法", Text: "先记下来",
	}})
	if err != nil {
		t.Fatal(err)
	}
	draft, err := readDraft(raw, t.TempDir())
	if err != nil || draft.Text != "先记下来" || draft.To != "" {
		t.Fatalf("draft = %+v, %v", draft, err)
	}
}

// The formatting record counts every character of the body, blank lines and spaces at its ends included.
func TestADraftKeepsTheBlankLinesAroundItsText(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "photo.png")
	if err := os.WriteFile(image, []byte("png bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"\n\nhello \n", "请看图\n", "  a \n b\t", "\n\n", " " + strings.Repeat("长 ", 60)} {
		rich := fmt.Sprintf(`{"version":1,"length":%d,"spans":[],"images":[{"at":0,"id":"i1@nexusmail.local"}]}`, len(utf16.Encode([]rune(text))))
		formatted := outgoingDraft{outgoingSubmission: outgoingSubmission{
			MessageID: "<a1@nexusmail.local>", Subject: "s", Text: text, HTML: `<p><br><img src="cid:i1@nexusmail.local"></p>`,
			Attachments: []outgoingAttachment{{Path: image, Filename: "photo.png", ContentType: "image/png", ContentID: "i1@nexusmail.local"}},
		}, Rich: rich}
		plain := outgoingDraft{outgoingSubmission: outgoingSubmission{MessageID: "<a1@nexusmail.local>", Subject: "s", Text: text}}
		for name, input := range map[string]outgoingDraft{"formatted": formatted, "plain": plain} {
			raw, err := composeDraft("me@example.com", input)
			if err != nil {
				t.Fatal(err)
			}
			want := text
			if name == "plain" {
				want = strings.TrimSuffix(text, "\n")
			}
			draft, err := readDraft(raw, filepath.Join(dir, "out"))
			if err != nil || draft.Text != want || draft.Rich != input.Rich {
				t.Errorf("%s %q came back as %q (rich %q), %v", name, text, draft.Text, draft.Rich, err)
			}
		}
	}
}

// A server that writes the draft down in its own form may end the text with a line of its own.
func TestALineTheServerAddsIsNotPartOfADraft(t *testing.T) {
	rich := `{"version":1,"length":5,"spans":[{"start":0,"length":5,"bold":true}],"images":[]}`
	for _, record := range []string{rich, ""} {
		raw, err := composeDraft("me@example.com", outgoingDraft{
			outgoingSubmission: outgoingSubmission{MessageID: "<a1@nexusmail.local>", Subject: "s", Text: "hello", HTML: "<p><b>hello</b></p>"}, Rich: record,
		})
		if err != nil {
			t.Fatal(err)
		}
		stored := bytes.Replace(raw, []byte("\r\nhello"), []byte("\r\nhello\r\n"), 1)
		if bytes.Equal(stored, raw) {
			t.Fatal("the text part was not found")
		}
		if draft, err := readDraft(stored, t.TempDir()); err != nil || draft.Text != "hello" || draft.Rich != record {
			t.Errorf("came back as %q (rich %q), %v", draft.Text, draft.Rich, err)
		}
	}
}

func TestOnlyTheAppsOwnDraftsTakePart(t *testing.T) {
	for id, want := range map[string]bool{
		"<a1@nexusmail.local>": true,
		"<A1@NexusMail.Local>": true,
		"<a1@example.com>":     false,
		"a1@nexusmail.local":   false,
		"<@nexusmail.local>":   false,
	} {
		if got := isAppDraftID(id); got != want {
			t.Errorf("isAppDraftID(%q) = %v", id, got)
		}
	}
	if _, err := readDraftOf(t, "<a1@example.com>"); err == nil {
		t.Fatal("another client's draft was read as the app's")
	}
}

func readDraftOf(t *testing.T, id string) (fetchedDraft, error) {
	t.Helper()
	raw := "Message-ID: " + id + "\r\nFrom: me@example.com\r\nSubject: x\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nbody\r\n"
	return readDraft([]byte(raw), t.TempDir())
}

// TestTwoDevicesSavingTheSameDraftAtOnceLeaveACopy: phone and Mac append the same draft at the same moment and each
// sees both new copies. Each save removes only copies older than its own, so the newer copy always survives.
func TestTwoDevicesSavingTheSameDraftAtOnceLeaveACopy(t *testing.T) {
	copies := []goimap.UID{7, 10, 11} // 7 an earlier save; 10 the phone's; 11 the Mac's
	phoneKeep, phoneRemoves := draftCopiesToRemove(copies, 10)
	macKeep, macRemoves := draftCopiesToRemove(copies, 11)
	if phoneKeep != 10 || macKeep != 11 {
		t.Fatalf("kept %d and %d", phoneKeep, macKeep)
	}
	removed := map[goimap.UID]bool{}
	for _, uid := range append(phoneRemoves, macRemoves...) {
		removed[uid] = true
	}
	if removed[11] {
		t.Fatal("a save removed a newer copy than its own")
	}
	if !removed[7] || !removed[10] {
		t.Errorf("older copies left: removed %v", removed)
	}
	// Without a UID from the server, the newest copy is kept.
	if keep, older := draftCopiesToRemove(copies, 0); keep != 11 || len(older) != 2 {
		t.Errorf("no UIDPLUS: kept %d, removing %v", keep, older)
	}
	// A reported UID the listing does not show yet: the newest is kept, nothing newer removed.
	if keep, _ := draftCopiesToRemove([]goimap.UID{7, 9}, 12); keep != 9 {
		t.Errorf("unlisted UID: kept %d", keep)
	}
}

// cutSession is a server whose connection ends during a save, once: "append" stores the copy and never answers, "select" answers
// and is gone at the next command, "refused" stores nothing and says so.
type cutSession struct {
	*roleStubSession
	conn     *imapserver.Conn
	at       *string
	appended bool
}

func (s *cutSession) Append(mailbox string, r goimap.LiteralReader, options *goimap.AppendOptions) (*goimap.AppendData, error) {
	if *s.at == "refused" {
		return nil, &goimap.Error{Type: goimap.StatusResponseTypeNo, Code: goimap.ResponseCodeOverQuota, Text: "the mailbox is full"}
	}
	data, err := s.roleStubSession.Append(mailbox, r, options)
	s.appended = true
	if *s.at == "append" {
		_ = s.conn.NetConn().Close()
	}
	return data, err
}

func (s *cutSession) Select(mailbox string, options *goimap.SelectOptions) (*goimap.SelectData, error) {
	if s.appended && *s.at == "select" {
		_ = s.conn.NetConn().Close()
	}
	return s.roleStubSession.Select(mailbox, options)
}

// Once the whole draft has gone out, a connection that ends does not mean that no copy is there: the app would send its own up
// again later, and SaveDraft would remove what another device has written on top of this one meanwhile.
func TestASaveWithoutAnAnswerSaysThatACopyMayBeThere(t *testing.T) {
	for _, at := range []string{"append", "select", "refused", ""} {
		backend, user := imapmemserver.New(), imapmemserver.NewUser("user", "secret")
		_ = user.Create("Drafts", nil)
		backend.AddUser(user)
		cert := loopbackCertificate(t)
		server := imapserver.New(&imapserver.Options{
			NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
				stub := &roleStubSession{Session: backend.NewSession(), declared: []*goimap.ListData{
					{Mailbox: "Drafts", Delim: '/', Attrs: []goimap.MailboxAttr{goimap.MailboxAttrDrafts}},
				}}
				return &cutSession{roleStubSession: stub, conn: conn, at: &at}, nil, nil
			},
			Caps: goimap.CapSet{goimap.CapIMAP4rev1: {}, goimap.CapUIDPlus: {}}, InsecureAuth: true,
		})
		listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = server.Serve(listener) }()
		cfg := &ConnectConfig{Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "user", TLSMode: "implicit",
			RootCAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))}
		out, err := SaveDraft(cfg, "secret", `{"messageId":"<a1@nexusmail.local>","fromAddress":"me@example.com","subject":"x","text":"half a mail"}`, nil)
		_, _ = server.Close(), listener.Close()

		stored := mailboxCount(t, user, "Drafts")
		if at == "refused" {
			if err == nil || stored != 0 {
				t.Errorf("%q: %s, %v with %d copies", at, out, err, stored)
			}
			continue
		}
		var saved savedDraft
		if err != nil || json.Unmarshal([]byte(out), &saved) != nil || stored != 1 {
			t.Errorf("%q: %s, %v with %d copies", at, out, err, stored)
			continue
		}
		if known := saved.Mailbox == "Drafts" && saved.UID == 1; known != (at == "") || !known && saved != (savedDraft{}) {
			t.Errorf("%q: %+v", at, saved)
		}
	}
}

// The original under an answer comes back apart from the person's words, laid out as it was, with the note that says so.
func TestADraftSaysWhereItsOriginalBegins(t *testing.T) {
	draft := outgoingDraft{
		outgoingSubmission: outgoingSubmission{
			MessageID: "<quoted@nexusmail.local>", To: "b@example.test", Subject: "Re: 平面图", Important: true,
			Text: "好的，没问题。\n\nFrom: A\n\n区域 面积",
			HTML: `<html><body><div>好的，没问题。</div><div id="isReplyContent"><div><b>From:</b> A</div><table><tr><td>区域</td><td>面积</td></tr></table></div></body></html>`,
		},
		Quote: &draftQuote{Own: 7, At: 9},
	}
	raw, err := composeDraft("me@example.test", draft)
	if err != nil {
		t.Fatal(err)
	}
	read, err := readDraft(raw, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if read.Quote == nil || read.Quote.Own != 7 || read.Quote.At != 9 || !strings.Contains(read.Quote.HTML, "<td>面积</td>") || strings.Contains(read.Quote.HTML, "From:") {
		t.Fatalf("quote = %+v", read.Quote)
	}
	if !read.Important || read.Text != draft.Text {
		t.Fatalf("important = %v, text = %q", read.Important, read.Text)
	}
	// Shortened by another program: nobody knows any more which words are whose.
	draft.Text = "好的"
	if raw, err = composeDraft("me@example.test", draft); err != nil {
		t.Fatal(err)
	}
	if read, err = readDraft(raw, t.TempDir()); err != nil || read.Quote != nil {
		t.Fatalf("quote = %+v, %v", read.Quote, err)
	}
	draft.Quote = &draftQuote{Own: 9, At: 7}
	if _, err = composeDraft("me@example.test", draft); err == nil {
		t.Fatal("an original before the words was taken")
	}
	for _, value := range []string{"", "7", "7 9 11", "a 9", "9 7", "-1 4"} {
		if quote := readDraftQuote(value); quote != nil {
			t.Errorf("%q gave %+v", value, quote)
		}
	}
}

func TestAReplyAddressIsOneBareAddress(t *testing.T) {
	message := outgoingSubmission{MessageID: "<r@nexusmail.local>", To: "b@example.test", Text: "T", ReplyTo: "answers@example.test"}
	raw, _, _, err := composeSubmission("alias@example.test", message, false)
	if err != nil || !strings.Contains(string(raw), "Reply-To: <answers@example.test>") {
		t.Fatalf("%v\n%s", err, raw)
	}
	for _, bad := range []string{"no address", "Name <a@example.test>", "a@example.test, b@example.test", "a@example.test\r\nBcc: c@example.test"} {
		message.ReplyTo = bad
		if _, _, _, err := composeSubmission("alias@example.test", message, false); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}
