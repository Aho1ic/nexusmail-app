package mobilebridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	goimap "github.com/emersion/go-imap/v2"

	"nexusmail/internal/mail"
)

func TestParsedReaderPresentationCarriesSanitizedVariantsAndSafeInlineImages(t *testing.T) {
	raw := []byte("MIME-Version: 1.0\r\nContent-Type: multipart/related; boundary=x\r\n\r\n--x\r\nContent-Type: text/html\r\n\r\n<p>Full body</p><img src='https://example.test/pixel'><img src='cid:local'><script>evil()</script>\r\n--x\r\nContent-Type: image/png\r\nContent-ID: <local>\r\nContent-Transfer-Encoding: base64\r\n\r\niVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==\r\n--x--\r\n")
	encoded, err := ParseMIMEJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(parsed.HTML, ` src="https:`) || !strings.Contains(parsed.HTML, "data-nexusmail-remote-src") {
		t.Fatal("default HTML can fetch remotely")
	}
	if !strings.Contains(parsed.RemoteImagesHTML, `src="https://example.test/pixel"`) || strings.Contains(parsed.RemoteImagesHTML, "<script") {
		t.Fatal("opted-in HTML lost image or restored script")
	}
	var images []struct {
		ContentID string `json:"contentId"`
		MIMEType  string `json:"mimeType"`
		Data      []byte `json:"data"`
	}
	if err := json.Unmarshal([]byte(parsed.InlineImagesJSON), &images); err != nil {
		t.Fatal(err)
	}
	if len(images) != 1 || images[0].ContentID != "local" || images[0].MIMEType != "image/png" || len(images[0].Data) == 0 {
		t.Fatal("safe CID presentation was not returned")
	}
}

func TestFetchReaderRejectsStaleMailboxEpochAndDoesNotMarkSeen(t *testing.T) {
	for _, uid := range []int64{0, -1, 1 << 32} {
		_, err := (&Session{}).FetchReaderJSON("INBOX", uid, 1)
		var bridgeError *BridgeError
		if !errors.As(err, &bridgeError) || bridgeError.Code != CodeInvalidArgument {
			t.Fatalf("invalid UID %d accepted", uid)
		}
	}
	server := startStubIMAPServer(t)
	session, err := Dial(&ConnectConfig{Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10}, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	selected, err := session.SelectFolderJSON("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	var mailbox struct {
		Validity int64 `json:"uidvalidity"`
	}
	if err := json.Unmarshal([]byte(selected), &mailbox); err != nil {
		t.Fatal(err)
	}
	if _, err := session.FetchReaderJSON("INBOX", 1, mailbox.Validity+1); err == nil {
		t.Fatal("stale epoch accepted")
	}
	encoded, err := session.FetchReaderJSON("INBOX", 1, mailbox.Validity)
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.UID != 1 || parsed.Text == "" {
		t.Fatal("reader did not receive full requested body")
	}
	session.mu.Lock()
	items, err := session.client.Fetch(goimap.UIDSetNum(1), &goimap.FetchOptions{Flags: true}).Collect()
	session.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		for _, flag := range item.Flags {
			if flag == goimap.FlagSeen {
				t.Fatal("reader fetch implicitly marked message seen")
			}
		}
	}
}

func TestReaderListsAttachmentsAndSavesOneToAFile(t *testing.T) {
	server := startStubIMAPServer(t)
	payload := []byte("%PDF-1.4 attachment body\n")
	raw := []byte("From: Sender <sender@example.invalid>\r\nTo: user@example.invalid\r\nSubject: Report\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nSee attached.\r\n" +
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"report.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQgYXR0YWNobWVudCBib2R5Cg==\r\n--b--\r\n")
	if _, err := server.user.Append("INBOX", bytes.NewReader(raw), &goimap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	session, err := Dial(&ConnectConfig{Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 10}, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	selected, err := session.SelectFolderJSON("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	var mailbox struct {
		Validity int64 `json:"uidvalidity"`
	}
	if err := json.Unmarshal([]byte(selected), &mailbox); err != nil {
		t.Fatal(err)
	}
	encoded, err := session.FetchReaderJSON("INBOX", 2, mailbox.Validity)
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	var listed []AttachmentInfo
	if err := json.Unmarshal([]byte(parsed.AttachmentsJSON), &listed); err != nil {
		t.Fatal(err)
	}
	if parsed.AttachmentNo != 1 || len(listed) != 1 || listed[0].Filename != "report.pdf" || listed[0].ContentType != "application/pdf" {
		t.Fatalf("attachments = %+v", listed)
	}

	dest := filepath.Join(t.TempDir(), "attachments", "2", "report.pdf")
	saved, err := session.SaveAttachment("INBOX", 2, mailbox.Validity, int64(listed[0].Index), dest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(saved, "report.pdf") {
		t.Fatalf("saved = %s", saved)
	}
	written, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(written, payload) {
		t.Fatalf("written = %q, %v", written, err)
	}
	if info, err := os.Stat(dest); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v", info.Mode().Perm(), err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(dest), ".part-*")); len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}

	// The original, whole and unread, for an export.
	original := filepath.Join(t.TempDir(), "export", "2.eml")
	size, err := session.SaveRawMessage("INBOX", 2, mailbox.Validity, original)
	if err != nil {
		t.Fatal(err)
	}
	if written, err := os.ReadFile(original); err != nil || !bytes.Equal(written, raw) || size != int64(len(raw)) {
		t.Fatalf("original = %d bytes (%v), want %d", len(written), err, len(raw))
	}
	session.mu.Lock()
	flagged, err := session.client.Fetch(goimap.UIDSetNum(2), &goimap.FetchOptions{Flags: true}).Collect()
	session.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range flagged {
		for _, flag := range item.Flags {
			if flag == goimap.FlagSeen {
				t.Fatal("saving the original marked the message seen")
			}
		}
	}
	if _, err := session.SaveRawMessage("INBOX", 2, mailbox.Validity+1, original+".x"); err == nil {
		t.Fatal("stale epoch accepted for the original")
	}
	if _, err := session.SaveRawMessage("INBOX", 2, mailbox.Validity, "2.eml"); err == nil {
		t.Fatal("relative path accepted for the original")
	}

	for name, call := range map[string]func() error{
		"missing index": func() error { _, err := session.SaveAttachment("INBOX", 2, mailbox.Validity, 5, dest+".x"); return err },
		"relative path": func() error {
			_, err := session.SaveAttachment("INBOX", 2, mailbox.Validity, 0, "report.pdf")
			return err
		},
		"unclean path": func() error {
			_, err := session.SaveAttachment("INBOX", 2, mailbox.Validity, 0, dest+"/../x")
			return err
		},
		"stale epoch": func() error {
			_, err := session.SaveAttachment("INBOX", 2, mailbox.Validity+1, 0, dest+".y")
			return err
		},
		"negative index": func() error {
			_, err := session.SaveAttachment("INBOX", 2, mailbox.Validity, -1, dest+".z")
			return err
		},
	} {
		if call() == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestParsedMessageCarriesListUnsubscribe(t *testing.T) {
	raw := []byte("From: News <news@list.example.com>\r\nSubject: Weekly\r\nList-Id: Weekly <Weekly.List.Example.com>\r\n" +
		"List-Unsubscribe: <mailto:leave@list.example.com?subject=unsubscribe>, <https://list.example.com/u/abc>\r\n" +
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n" +
		"Content-Type: text/plain\r\n\r\nHello\r\n")
	encoded, err := ParseMIMEJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.UnsubscribeHTTPS != "https://list.example.com/u/abc" || !parsed.UnsubscribeOneClick ||
		parsed.UnsubscribeMailto != "mailto:leave@list.example.com?subject=unsubscribe" {
		t.Fatalf("unsubscribe = %q %q %v", parsed.UnsubscribeHTTPS, parsed.UnsubscribeMailto, parsed.UnsubscribeOneClick)
	}
	// The Swift side decodes these exact keys (BridgeParsed.CodingKeys); a rename must fail here first.
	if parsed.UnsubscribeListID != "weekly.list.example.com" {
		t.Fatalf("list id = %q", parsed.UnsubscribeListID)
	}
	for _, key := range []string{`"UnsubscribeHTTPS"`, `"UnsubscribeMailto"`, `"UnsubscribeOneClick"`, `"UnsubscribeListID"`} {
		if !strings.Contains(encoded, key) {
			t.Fatalf("encoded message lacks %s", key)
		}
	}

	plain, err := ParseMIMEJSON([]byte("From: a@example.com\r\nSubject: hi\r\nContent-Type: text/plain\r\n\r\nHi\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	var none ParsedMessage
	if err := json.Unmarshal([]byte(plain), &none); err != nil {
		t.Fatal(err)
	}
	if none.UnsubscribeHTTPS != "" || none.UnsubscribeMailto != "" || none.UnsubscribeOneClick {
		t.Fatal("a message without List-Unsubscribe offered a way to unsubscribe")
	}
}

func TestParsedMessageCarriesPhishingSignals(t *testing.T) {
	raw := []byte("From: \"PayPal Support\" <paypal.help.desk@gmail.com>\r\nSubject: Your account is limited\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		`<p>Sign in at <a href="https://login-pp.xyz/a">www.paypal.com</a></p>` + "\r\n")
	encoded, err := ParseMIMEJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	var signals []mail.PhishingSignal
	if err := json.Unmarshal([]byte(parsed.PhishingJSON), &signals); err != nil {
		t.Fatalf("PhishingJSON %q: %v", parsed.PhishingJSON, err)
	}
	kinds := map[string]bool{}
	for _, signal := range signals {
		kinds[signal.Kind] = true
	}
	if !kinds[mail.PhishingBrandDisplayName] || !kinds[mail.PhishingLinkTextMismatch] {
		t.Fatalf("signals = %+v", signals)
	}
	// The Swift side decodes this key (BridgeParsed.CodingKeys).
	if !strings.Contains(encoded, `"PhishingJSON"`) {
		t.Fatal("encoded message lacks PhishingJSON")
	}

	quiet, err := ParseMIMEJSON([]byte("From: PayPal <service@paypal.com>\r\nSubject: Receipt\r\n\r\nThanks\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	var plain ParsedMessage
	if err := json.Unmarshal([]byte(quiet), &plain); err != nil {
		t.Fatal(err)
	}
	if plain.PhishingJSON != "" {
		t.Fatalf("PayPal's own mail has signals: %s", plain.PhishingJSON)
	}
}

func TestApplySenderAuthAddsTheVerdict(t *testing.T) {
	var verified ParsedMessage
	applySenderAuth(&verified, mail.SenderAuth{VerifiedDomain: "paypal.com", FromDomain: "paypal.com"})
	if verified.VerifiedDomain != "paypal.com" || verified.PhishingJSON != "" {
		t.Fatalf("verified = %+v", verified)
	}

	failed := ParsedMessage{PhishingJSON: `[{"kind":"brand-display-name","level":"danger","brand":"PayPal"}]`}
	applySenderAuth(&failed, mail.SenderAuth{DMARCFailed: true, FromDomain: "example-shop.com"})
	var signals []mail.PhishingSignal
	if err := json.Unmarshal([]byte(failed.PhishingJSON), &signals); err != nil {
		t.Fatal(err)
	}
	if len(signals) != 2 || signals[0].Kind != mail.PhishingBrandDisplayName ||
		signals[1] != (mail.PhishingSignal{Kind: mail.PhishingSenderUnverified, Level: mail.PhishingLevelCaution, Actual: "example-shop.com"}) {
		t.Fatalf("signals = %+v", signals)
	}
	// The Swift side decodes this key (BridgeParsed.CodingKeys).
	encoded, _ := json.Marshal(verified)
	if !strings.Contains(string(encoded), `"VerifiedDomain"`) {
		t.Fatal("encoded message lacks VerifiedDomain")
	}
}

func TestParsedMessageCarriesTheSignInLink(t *testing.T) {
	raw := []byte("From: Example <no-reply@example.com>\r\nSubject: Sign in to Example\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		`<p>Hi</p><a href="https://app.example.com/magic?t=1">Sign in</a>` + "\r\n")
	encoded, err := ParseMIMEJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.SignInLink != "https://app.example.com/magic?t=1" {
		t.Fatalf("SignInLink = %q", parsed.SignInLink)
	}
	// The Swift side decodes this key (BridgeParsed.CodingKeys).
	if !strings.Contains(encoded, `"SignInLink"`) {
		t.Fatal("encoded message lacks SignInLink")
	}
}

// The corpus mail with the everyday kinds of buttons, as the app receives it: each keeps the colour its white label
// stands on and the address it leads to, with the pictures blocked and with them allowed.
func TestParsedMessageKeepsItsButtons(t *testing.T) {
	raw, err := os.ReadFile("../tests/fixtures/mail/native-reader/11-buttons.eml")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := ParseMIMEJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	const verify = "https://signup.example.invalid/verify?token=3f9c&lang=en"
	for name, body := range map[string]string{"blocked": parsed.HTML, "allowed": parsed.RemoteImagesHTML} {
		for _, want := range []string{
			`href="` + strings.ReplaceAll(verify, "&", "&amp;") + `"`, "background-color: #C74634", "linear-gradient(180deg,#1c7bd0 0%,#0572ce 100%)",
			`href="https://signup.example.invalid/survey?id=7"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: %q is gone: %s", name, want, body)
			}
		}
	}
	if strings.Contains(parsed.HTML, "url(") || !strings.Contains(parsed.RemoteImagesHTML, `background-image:url(&#34;https://track.invalid/cell.png&#34;)`) {
		t.Errorf("the cell's picture did not wait for consent, or did not come back with it")
	}
	if parsed.SignInLink != verify {
		t.Errorf("SignInLink = %q, want the button's address", parsed.SignInLink)
	}
}
