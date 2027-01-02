package mail

import (
	"net/mail"
	"strings"
	"testing"
)

func TestImportanceIsReadFromTheHeadersProgramsWrite(t *testing.T) {
	for header, want := range map[string]bool{
		"Importance: high": true, "Importance: High": true, "X-Priority: 1": true, "X-Priority: 1 (Highest)": true, "X-Priority: 2 (High)": true,
		"X-MSMail-Priority: High": true, "Priority: urgent": true,
		"Importance: normal": false, "Importance: low": false, "X-Priority: 3": false, "X-Priority: 3 (Normal)": false, "X-Priority: 5": false,
		"X-Priority: 10": false, "X-Priority:": false, "Subject: Importance: high": false,
	} {
		raw := []byte("From: a@x.test\r\n" + header + "\r\n\r\nImportance: high\r\n")
		if got := IsImportant(raw); got != want {
			t.Errorf("%q: %v, want %v", header, got, want)
		}
	}
}

func TestComposeWritesImportanceAndReplyTo(t *testing.T) {
	message := Outgoing{MessageID: "<m@x.test>", From: mail.Address{Address: "alias@x.test"}, To: []mail.Address{{Address: "b@x.test"}}, Subject: "S", BodyText: "T"}
	plain, err := Compose(message)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Importance", "X-Priority", "Reply-To", "X-NexusMail-Quote"} {
		if strings.Contains(string(plain), name+":") {
			t.Errorf("%s is in a message nobody asked it for", name)
		}
	}
	message.Important, message.ReplyTo, message.DraftQuote = true, &mail.Address{Address: "answers@x.test"}, "3 5"
	marked, err := Compose(message)
	if err != nil {
		t.Fatal(err)
	}
	if !IsImportant(marked) || !strings.Contains(string(marked), "\r\nReply-To: <answers@x.test>\r\n") {
		t.Fatalf("headers are missing:\n%s", marked)
	}
	if strings.Contains(string(marked), "X-NexusMail-Quote") {
		t.Fatal("the app's own record went out with a message")
	}
}

func TestDraftQuoteHTMLIsTheOriginalAlone(t *testing.T) {
	const original = `<p>table</p><table><tr><td>8</td></tr></table><div>last <div>inner</div></div>`
	page := `<html><body><div style="font-size:14px">my words</div><div id="isReplyContent"><div><b>From:</b> A<br><div>B</div></div>` + original +
		`<img src="https://pictures.example/a.png" width="300" height="200"></div></body></html>`
	parsed, err := Parse(strings.NewReader("From: a@x.test\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + page))
	if err != nil {
		t.Fatal(err)
	}
	got := DraftQuoteHTML(parsed.HTML)
	for _, piece := range []string{"<p>table</p>", "<td>8</td>", "<div>last <div>inner</div></div>", `src="https://pictures.example/a.png"`} {
		if !strings.Contains(got, piece) {
			t.Errorf("%q is missing from %q", piece, got)
		}
	}
	for _, piece := range []string{"my words", "From:", "data-nexusmail-remote-src"} {
		if strings.Contains(got, piece) {
			t.Errorf("%q is in %q", piece, got)
		}
	}
	for _, without := range []string{"", "<p>words</p>", `<div data-nexusmail-quote="reply">no end`, `<div data-nexusmail-quote="reply">no head</div>`} {
		if got := DraftQuoteHTML(without); got != "" {
			t.Errorf("%q gave %q", without, got)
		}
	}
}
