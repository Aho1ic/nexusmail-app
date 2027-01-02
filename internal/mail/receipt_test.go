package mail

import (
	"bufio"
	"bytes"
	"net/mail"
	"reflect"
	"strings"
	"testing"

	"github.com/emersion/go-message/textproto"
)

func crlf(text string) string { return strings.ReplaceAll(text, "\n", "\r\n") }

func TestParseHeaderReadsWhoAsksForAReceipt(t *testing.T) {
	const from = "From: Ann <ann@example.test>\r\n"
	for name, c := range map[string]struct {
		raw  string
		want []string
	}{
		"nobody":                {from, []string{}},
		"163 and 126":           {from + "Disposition-Notification-To: ann@example.test\r\n", []string{"ann@example.test"}},
		"a name in base64":      {from + "Disposition-Notification-To: \"=?utf-8?B?5a6J?=\" <Ann@Example.test>\r\n", []string{"ann@example.test"}},
		"a folded line":         {from + "Disposition-Notification-To:\r\n \"Ann of Example\"\r\n <ann@example.test>\r\n", []string{"ann@example.test"}},
		"a broken name":         {from + "Disposition-Notification-To: \"=?GB2312?B?=?GB2312?B?=?=\"<ann@example.test>\r\n", []string{"ann@example.test"}},
		"two addresses":         {from + "Disposition-Notification-To: ann@example.test, Bob <bob@example.test>\r\n", []string{"ann@example.test", "bob@example.test"}},
		"two headers":           {from + "Disposition-Notification-To: ann@example.test\r\nDisposition-Notification-To: bob@example.test\r\n", []string{"ann@example.test", "bob@example.test"}},
		"one address twice":     {from + "Disposition-Notification-To: ann@example.test, ANN@example.test\r\n", []string{"ann@example.test"}},
		"the older header":      {from + "X-Confirm-Reading-To: ann@example.test\r\n", []string{"ann@example.test"}},
		"both, the older other": {from + "X-Confirm-Reading-To: old@example.test\r\nDisposition-Notification-To: ann@example.test\r\n", []string{"ann@example.test"}},
		// A delivery receipt, as Outlook writes it.
		"only a delivery receipt": {from + "Return-Receipt-To: \"Ann\" <ann@example.test>\r\n", []string{}},
		"no address":              {from + "Disposition-Notification-To: Ann\r\n", []string{}},
		"empty":                   {from + "Disposition-Notification-To:\r\n", []string{}},
	} {
		raw := []byte(c.raw + "\r\n")
		if got := ParseHeader(raw).AsksReceipt; !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		message := append(raw, "Disposition-Notification-To: body@example.test\r\n"...)
		if got := ReceiptRequestFromMessage(message); !reflect.DeepEqual(got, ReceiptRequest{To: c.want}) {
			t.Errorf("%s in a message: %+v, want %q", name, got, c.want)
		}
	}
	many := from + "Disposition-Notification-To: " + strings.Repeat("x", 3) + "@example.test"
	for i := range 300 {
		many += ",\r\n a" + strings.Repeat("b", i%50) + strings.Repeat("c", i/50) + "@example.test"
	}
	if got := ParseHeader([]byte(many + "\r\n\r\n")).AsksReceipt; len(got) != maxReceiptAddresses {
		t.Errorf("%d addresses kept of 301", len(got))
	}
}

func TestAReceiptRequestSaysWhetherAListSentIt(t *testing.T) {
	for header, want := range map[string]bool{
		"List-Id: <news.example.test>": true, "List-Unsubscribe: <mailto:leave@example.test>": true, "List-Post: <mailto:dev@example.test>": true,
		"Precedence: Bulk": true, "Precedence: list": true, "Precedence: first-class": false,
		// The office system that writes to one person is no list.
		"Auto-Submitted: auto-generated": false, "Subject: List": false,
	} {
		if got := ReceiptRequestFromMessage([]byte("From: a@example.test\r\n" + header + "\r\n\r\nhi\r\n")).List; got != want {
			t.Errorf("%s: %v", header, got)
		}
	}
}

func TestParseHeaderKnowsAReportByItsType(t *testing.T) {
	for name, c := range map[string]struct{ contentType, want string }{
		"a receipt":              {"multipart/report; report-type=disposition-notification; boundary=b", ReportReceipt},
		"in capitals and quotes": {"Multipart/Report;\r\n\tboundary=\"b\"; Report-Type=\"Disposition-Notification\"", ReportReceipt},
		"broken after the type":  {"multipart/report; report-type=disposition-notification; boundary=b; name=收条 1", ReportReceipt},
		"a bounce":               {"multipart/report; report-type=delivery-status; boundary=b", ReportDelivery},
		"the machine half alone": {"message/disposition-notification", ReportReceipt},
		"an abuse report":        {"multipart/report; report-type=feedback-report; boundary=b", ""},
		"a report of no type":    {"multipart/report; boundary=b", ""},
		"a letter":               {"multipart/mixed; boundary=b", ""},
		"nothing":                {"", ""},
	} {
		raw := "From: Ann <ann@example.test>\r\nPrecedence: bulk\r\n"
		if c.contentType != "" {
			raw += "Content-Type: " + c.contentType + "\r\n"
		}
		header := ParseHeader([]byte(raw + "\r\n"))
		if header.Report != c.want {
			t.Errorf("%s: %q, want %q", name, header.Report, c.want)
		}
		// Google sends its receipts as bulk mail, which would file them with the newsletters.
		want := CategorySubscription
		if c.want != "" {
			want = CategoryNotification
		}
		if header.Category != want {
			t.Errorf("%s: category %q, want %q", name, header.Category, want)
		}
	}
	// The words of the subject say nothing.
	if got := ParseHeader([]byte("Subject: 已读: 报价\r\nFrom: ann@example.test\r\n\r\n")); got.Report != "" || got.Category != CategoryPrimary {
		t.Errorf("a subject made it a %q in %q", got.Report, got.Category)
	}
}

// Written after the forms real programs send, with made-up names: each differs from the standard in its own way.
func TestReportFromMessageReadsReceiptsAsTheyAreSent(t *testing.T) {
	const sent = "<quote-1@example.test>"
	for name, c := range map[string]struct {
		raw  string
		want Report
	}{
		// In-Reply-To alone names the message; the field of the report for it is missing.
		"Exchange": {`From: Lin <lin@corp.test>
Subject: Gelesen: Angebot
In-Reply-To: ` + sent + `
Content-Type: multipart/report; report-type=disposition-notification;
	boundary="_000_x_"

--_000_x_
Content-Type: text/html; charset="utf-8"

<p>Ihre Nachricht wurde gelesen.</p>
--_000_x_
Content-Type: message/disposition-notification

Final-recipient: RFC822; Lin@corp.test
Disposition: automatic-action/MDN-sent-automatically; displayed
X-Display-Name: Lin

--_000_x_--
`, Report{Kind: ReportReceipt, Outcome: ReceiptDisplayed, OriginalIDs: []string{sent}, Recipient: "lin@corp.test"}},
		// References alone, and plain text that is called base64.
		"Google Workspace": {`From: Lin <lin@corp.test>
Subject: Read: Offer
References: <older@example.test> ` + sent + `
Auto-Submitted: auto-replied
Precedence: bulk
Content-Type: multipart/report; boundary="b"; report-type="disposition-notification"

--b
Content-Type: text/plain; charset=UTF-8

Your message was read.
--b
Content-Type: message/disposition-notification
Content-Transfer-Encoding: base64

Reporting-UA: 구글; Gmail
Final-Recipient: rfc822;lin@corp.test
Disposition: automatic-action/MDN-sent-automatically;displayed

--b--
`, Report{Kind: ReportReceipt, Outcome: ReceiptDisplayed, OriginalIDs: []string{sent}, Recipient: "lin@corp.test"}},
		// The part has a name, which makes it a file to a reader, and the headers of the original follow.
		"Thunderbird": {`From: Lin <lin@corp.test>
Subject: 回执（已显示） - 报价
References: ` + sent + `
Content-Type: multipart/report; report-type=disposition-notification; boundary="b"

--b
Content-Type: text/plain; charset=UTF-8

这是您发送给 lin@corp.test 的邮件的回执。
--b
Content-Type: message/disposition-notification; name="MDNPart2.txt"
Content-Disposition: inline
Content-Transfer-Encoding: 7bit

Reporting-UA: SMail 1.0
Final-Recipient: rfc822;lin@corp.test
Original-Message-ID: ` + sent + `
Disposition: manual-action/MDN-sent-manually; displayed

--b
Content-Type: text/rfc822-headers; name="MDNPart3.txt"

Message-ID: ` + sent + `
Subject: other
--b--
`, Report{Kind: ReportReceipt, Outcome: ReceiptDisplayed, OriginalIDs: []string{sent}, Recipient: "lin@corp.test"}},
		"Outlook, not read": {`From: Lin <lin@corp.test>
Subject: Not read: Offer
Content-Type: multipart/report; report-type=disposition-notification; boundary="b"

--b
Content-Type: text/plain

Your message was deleted without being read.
--b
Content-Type: message/disposition-notification

Reporting-UA: corp.test; Microsoft Outlook 16.0
Final-Recipient: rfc822;lin@corp.test
Original-Message-ID: ` + sent + `
Disposition: automatic-action/MDN-sent-automatically; deleted

--b--
`, Report{Kind: ReportReceipt, Outcome: ReceiptDeleted, OriginalIDs: []string{sent}, Recipient: "lin@corp.test"}},
		// No spaces, and a part that nobody named.
		"163": {`From: lin@163.test
Subject: 已读: 报价
In-Reply-To: ` + sent + `
Content-Type: multipart/mixed; boundary="b"

--b
Content-Type: text/plain; charset=UTF-8

这是邮件收条, 2026-12-30 09:20 发给 lin@163.test 主题为 报价 的信件已被接收
--b
Content-Type: application/octet-stream; name="ATT00002.bin"

Reporting-UA:wmsvr
Final-Recipient:rfc822;lin@163.test
Original-Message-ID:` + sent + `
Disposition:manual-action/MDN-sent-manually;displayed

--b--
`, Report{Kind: ReportReceipt, Outcome: ReceiptDisplayed, OriginalIDs: []string{sent}, Recipient: "lin@163.test"}},
		"a mailing list around it": {`From: Lin <lin@corp.test>
Content-Type: multipart/mixed; boundary="o"

--o
Content-Type: multipart/report; report-type=disposition-notification; boundary="b"

--b
Content-Type: text/plain

Read.
--b
Content-Type: message/disposition-notification

Final-Recipient: rfc822;other@corp.test
Original-Message-ID: ` + sent + `
Disposition: manual-action/MDN-sent-manually; displayed

--b--
--o
Content-Type: text/plain

A footer.
--o--
`, Report{Kind: ReportReceipt, Outcome: ReceiptDisplayed, OriginalIDs: []string{sent}, Recipient: "other@corp.test"}},
		// The outer type says so and the machine's half is lost: a receipt that does not say it was read.
		"without its half": {`From: Lin <lin@corp.test>
In-Reply-To: ` + sent + `
Content-Type: multipart/report; report-type=disposition-notification; boundary="b"

--b
Content-Type: text/plain

Read.
--b--
`, Report{Kind: ReportReceipt, Outcome: ReceiptOther, OriginalIDs: []string{sent}}},
	} {
		if got := ReportFromMessage([]byte(crlf(c.raw)), ""); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
		if got := ReportFromMessage([]byte(c.raw), ""); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s with bare line ends: %+v, want %+v", name, got, c.want)
		}
	}
}

func TestReceiptOutcomes(t *testing.T) {
	for value, want := range map[string]string{
		"manual-action/MDN-sent-manually; displayed":        ReceiptDisplayed,
		"Automatic-Action/MDN-Sent-Automatically;DISPLAYED": ReceiptDisplayed,
		"displayed": ReceiptDisplayed,
		"automatic-action/MDN-sent-automatically; deleted":         ReceiptDeleted,
		"automatic-action/MDN-sent-automatically; dispatched":      ReceiptOther,
		"automatic-action/MDN-sent-automatically; processed":       ReceiptOther,
		"manual-action/MDN-sent-manually; denied":                  ReceiptOther,
		"automatic-action/MDN-sent-automatically; failed":          ReceiptOther,
		"automatic-action/MDN-sent-automatically; displayed/error": ReceiptOther,
		"": ReceiptOther,
	} {
		if got := dispositionOutcome(value); got != want {
			t.Errorf("%q: %s, want %s", value, got, want)
		}
	}
}

const bounce = `From: Mail Delivery System <MAILER-DAEMON@mx.example.test>
Subject: 已读: Undelivered Mail Returned to Sender
Content-Type: multipart/report; report-type=delivery-status; boundary="b"

--b
Content-Type: text/plain

Your message could not be delivered.
--b
Content-Type: message/delivery-status

Reporting-MTA: dns; mx.example.test

Final-Recipient: rfc822; lin@corp.test
Original-Recipient: rfc822;lin@corp.test
Action: failed
Status: 5.1.1
Disposition: displayed

Final-Recipient: rfc822; bob@corp.test
Action: delayed

--b
Content-Type: message/rfc822

Message-ID: <quote-1@example.test>
Subject: Offer

Hello
--b--
`

// A bounce has nearly the fields of a receipt. As one it would say that somebody read what never arrived.
func TestABounceIsNotAReceipt(t *testing.T) {
	want := Report{Kind: ReportDelivery, Outcome: "failed", OriginalIDs: []string{"<quote-1@example.test>"}, Recipient: "lin@corp.test"}
	if got := ReportFromMessage([]byte(crlf(bounce)), ""); !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, want %+v", got, want)
	}
	// Also where the outer type is wrong, or says nothing.
	for _, outer := range []string{"multipart/report; report-type=disposition-notification;", "multipart/report;", "multipart/mixed;"} {
		raw := strings.Replace(bounce, "multipart/report; report-type=delivery-status;", outer, 1)
		if got := ReportFromMessage([]byte(crlf(raw)), ""); got.Kind != ReportDelivery {
			t.Errorf("%s: %+v", outer, got)
		}
	}
}

// Somebody who passes a report on writes a letter.
func TestALetterWithAReportInItIsALetter(t *testing.T) {
	forwarded := func(part string) string {
		return crlf(`From: Ann <ann@example.test>
Subject: Fwd: Read: Offer
In-Reply-To: <quote-1@example.test>
Content-Type: multipart/mixed; boundary="b"

--b
Content-Type: text/plain

He says he has read it.
--b
` + part + `
Final-Recipient: rfc822;lin@corp.test
Action: failed
Disposition: manual-action/MDN-sent-manually; displayed

--b--
`)
	}
	for name, part := range map[string]string{
		"a receipt as a file": "Content-Type: message/disposition-notification; name=\"MDNPart2.txt\"\n",
		"a bounce as a file":  "Content-Type: message/delivery-status; name=\"details.txt\"\n",
		"a part of no type":   "Content-Disposition: inline\n",
		"a mail as a file":    "Content-Type: message/rfc822\n\nContent-Type: message/disposition-notification\n",
		"text":                "Content-Type: text/plain\n",
	} {
		if got := ReportFromMessage([]byte(forwarded(part)), "He says he has read it."); !reflect.DeepEqual(got, Report{}) {
			t.Errorf("%s: %+v", name, got)
		}
	}
	// The fields as the text of the letter itself, which has no type.
	plain := "From: lin@corp.test\r\n\r\nFinal-Recipient: rfc822;lin@corp.test\r\nDisposition: x; displayed\r\n"
	if got := ReportFromMessage([]byte(plain), ""); got.Kind != "" {
		t.Errorf("plain text: %+v", got)
	}
}

func TestReceiptsThatLookLikeOrdinaryMail(t *testing.T) {
	receipts := map[string]string{
		"QQ":                     "您发送的这封邮件已经被打开。",
		"QQ with the original":   "您发送的这封邮件已经被打开。\n\n\n------------------ 原始邮件 ------------------\n发件人: \"我\"<me@example.test>;\n主题: 报价\n\n请查收。谢谢！",
		"飞书":                     "您发送的邮件已被阅读，详情如下：\n主题：报价，请查收。谢谢！\n收件人：林可\n发送时间：2026年12月30日 10:24\n阅读时间：2026年12月30日 10:42",
		"飞书, on one line":        "您发送的邮件已被阅读，详情如下： 主题：报价收件人：林可发送时间：10:24阅读时间：10:42",
		"飞书 in English":          "Your message has been read. Details:\nSubject: Offer\nTo: Lin\nSent: Dec 30, 2026 10:24\nRead: Dec 30, 2026 10:42",
		"Foxmail":                "此收条表明收件人的电脑上曾显示过此邮件，显示时间: 2026-12-30 10:42:22",
		"Outlook Express":        "这是邮件收条，收件人: lin@corp.test 于 2026-12-30 10:24\r\n\r\n此收条表明收件人的计算机上曾显示此邮件，显示时间: 2026-12-30 10:42",
		"163 without its part":   "这是邮件收条, 2026-12-30 10:24 发给 lin@163.test 主题为 报价 的信件已被接收\n此收条只表明收件人的计算机上曾显示过此邮件",
		"with characters unseen": "\u200b您发送的这封邮件\u00a0已经被打开。\ufeff",
	}
	letters := map[string]string{
		"a letter that quotes it": "我收到的是“您发送的这封邮件已经被打开。”这是什么意思？",
		"a letter that goes on":   "您发送的这封邮件已经被打开。我明天回你。",
		"words before it":         "你好，您发送的这封邮件已经被打开。",
		"an answer above it":      "谢谢\n> 您发送的这封邮件已经被打开。",
		"an answer below it":      "您发送的邮件已被阅读，详情如下：\n主题：报价\n阅读时间：10:42\n\n还没收到合同，麻烦再发一次。谢谢！另外周四我不在，有事打电话。",
		"only its beginning":      "您发送的邮件已被阅读，详情如下：见附件",
		"a letter":                "报价收到了。",
		"nothing":                 "",
		"a very long one":         "您发送的这封邮件已经被打开。------------------ 原始邮件 " + strings.Repeat("长", 9000),
	}
	answers := "From: lin@corp.test\r\nSubject: Re: 报价\r\nIn-Reply-To: <quote-1@example.test>\r\n\r\n"
	for name, text := range receipts {
		want := Report{Kind: ReportReceipt, Outcome: ReceiptDisplayed, OriginalIDs: []string{"<quote-1@example.test>"}, Worded: true}
		if got := ReportFromMessage([]byte(answers), text); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v", name, got)
		}
		// It answers nothing: nobody can say what it is a receipt of.
		if got := ReportFromMessage([]byte("From: lin@corp.test\r\n\r\n"), text); got.Kind != "" {
			t.Errorf("%s without a reference: %+v", name, got)
		}
	}
	for name, text := range letters {
		if got := ReportFromMessage([]byte(answers), text); got.Kind != "" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// Reading a report leaves what the reader shows as it is, for temporary mail and the gateway too.
func TestAReportShowsAsItAlwaysDid(t *testing.T) {
	parsed, err := Parse(strings.NewReader(crlf(bounce)))
	if err != nil || parsed.Text != "Your message could not be delivered." || parsed.HTML != "" {
		t.Errorf("text %q, html %q, %v", parsed.Text, parsed.HTML, err)
	}
}

// A letter with a large file is not read to its end a second time.
func TestLookingForAReportStopsAtAFile(t *testing.T) {
	raw := "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nhi\r\n--b\r\nContent-Type: application/pdf\r\n\r\n" +
		strings.Repeat(strings.Repeat("x", 78)+"\r\n", 40<<10) + "\r\n--b\r\nContent-Type: message/disposition-notification\r\n\r\nDisposition: x; displayed\r\n--b--\r\n"
	reader := bufio.NewReader(strings.NewReader(raw))
	fields, err := textproto.ReadHeader(reader)
	if err != nil {
		t.Fatal(err)
	}
	walk := reportWalk{from: ""}
	if walk.read(fields, reader, 0, false); !walk.over || walk.receipt != nil {
		t.Errorf("over %v, receipt %v", walk.over, walk.receipt)
	}
}

func TestComposeWritesAReceiptOurOwnReaderKnows(t *testing.T) {
	// As QQ writes them.
	original := `<1154821451.JavaMail."ann@example.test"@host-07>`
	raw, err := Compose(Outgoing{
		MessageID: "<receipt@example.test>", From: mail.Address{Name: "林可", Address: "lin@corp.test"}, To: []mail.Address{{Address: "ann@example.test"}},
		Subject: "已读回执：报价", BodyText: "你的邮件已经显示。",
		Receipt: &OutgoingReceipt{FinalRecipient: "lin@corp.test", OriginalMessageID: original},
	})
	if err != nil {
		t.Fatal(err)
	}
	header := ParseHeader(raw[:bytes.Index(raw, []byte("\r\n\r\n"))+4])
	if header.Report != ReportReceipt || !header.AutoReply || len(header.InReplyTo) != 0 || header.Category != CategoryNotification || header.Subject != "已读回执：报价" {
		t.Errorf("header %+v", header)
	}
	want := Report{Kind: ReportReceipt, Outcome: ReceiptDisplayed, OriginalIDs: []string{original}, Recipient: "lin@corp.test"}
	if got := ReportFromMessage(raw, ""); !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, want %+v", got, want)
	}
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	tree := parseNode(t, message.Header.Get("Content-Type"), "", "", message.Body)
	if tree.mediaType != "multipart/report" || tree.params["report-type"] != "disposition-notification" || len(tree.children) != 2 ||
		tree.children[0].mediaType != "text/plain" || tree.children[1].mediaType != "message/disposition-notification" {
		t.Fatalf("shape %+v", tree)
	}
	machine := "Reporting-UA: NexusMail\r\nFinal-Recipient: rfc822; lin@corp.test\r\nOriginal-Message-ID: " + original +
		"\r\nDisposition: manual-action/MDN-sent-manually; displayed\r\n"
	if tree.children[1].body != machine {
		t.Errorf("the machine's half:\n%q", tree.children[1].body)
	}
	if parsed, err := Parse(bytes.NewReader(raw)); err != nil || parsed.Text != "你的邮件已经显示。" {
		t.Errorf("text %q, %v", parsed.Text, err)
	}
	// Nobody else's files are listed under it.
	if files, err := ListAttachments(bytes.NewReader(raw)); err != nil || len(files) != 0 {
		t.Errorf("attachments %+v, %v", files, err)
	}
}

func TestComposeAReceiptOfMailWithoutAnID(t *testing.T) {
	raw, err := Compose(Outgoing{
		MessageID: "<receipt@example.test>", From: mail.Address{Address: "lin@corp.test"}, To: []mail.Address{{Address: "ann@example.test"}},
		BodyText: "Read.", Receipt: &OutgoingReceipt{FinalRecipient: "lin@corp.test"},
	})
	if err != nil || bytes.Contains(raw, []byte("Original-Message-ID")) || bytes.Contains(raw, []byte("References")) {
		t.Errorf("%v\n%s", err, raw)
	}
	// Nor does a line end in what is a stranger's text begin a line of our own.
	raw, err = Compose(Outgoing{
		MessageID: "<receipt@example.test>", From: mail.Address{Address: "lin@corp.test"}, To: []mail.Address{{Address: "ann@example.test"}},
		BodyText: "Read.", Receipt: &OutgoingReceipt{FinalRecipient: "lin@corp.test", OriginalMessageID: "<a\r\nBcc: x@y.test>"},
	})
	if err != nil || bytes.Contains(raw, []byte("\nBcc:")) {
		t.Errorf("%v\n%s", err, raw)
	}
	// A draft is read back by the person's other devices, and is never a receipt.
	raw, err = Compose(Outgoing{From: mail.Address{Address: "lin@corp.test"}, Draft: true, BodyText: "Read.", Receipt: &OutgoingReceipt{FinalRecipient: "lin@corp.test"}})
	if err != nil || bytes.Contains(raw, []byte("disposition-notification")) {
		t.Errorf("%v\n%s", err, raw)
	}
}
