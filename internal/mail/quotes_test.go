package mail

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// Replies as the programs write them. The words of the history are HISTORY and the person's own are OWN.
var replyBodies = map[string]string{
	"gmail": `<div dir="ltr">OWN</div><br><div class="gmail_quote gmail_quote_container"><div dir="ltr" class="gmail_attr">On Tue, Dec 1, 2026 at 10:00 AM A &lt;<a href="mailto:a@example.com">a@example.com</a>&gt; wrote:<br></div>` +
		`<blockquote class="gmail_quote" style="margin:0px 0px 0px 0.8ex;border-left:1px solid rgb(204,204,204);padding-left:1ex"><div>HISTORY 135790</div><blockquote class="gmail_quote">HISTORY</blockquote></blockquote></div>`,
	"gmail, as it was until 2018": `<div dir="ltr">OWN</div><div class="gmail_extra"><br><div class="gmail_quote">2016-12-01 10:00 GMT+08:00 A <span dir="ltr">&lt;<a href="mailto:a@example.com">a@example.com</a>&gt;</span>:<br>` +
		`<blockquote class="gmail_quote" style="margin:0 0 0 .8ex"><div>HISTORY 135790</div></blockquote></div><br></div>`,
	"apple mail":                  `<html><body>OWN<br><div><br><blockquote type="cite"><div>On Dec 1, 2026, at 10:00, A &lt;a@example.com&gt; wrote:</div><br class="Apple-interchange-newline"><div>HISTORY 135790</div></blockquote></div></body></html>`,
	"thunderbird, answered below": `<div class="moz-cite-prefix">On 12/1/26 10:00, A wrote:<br></div><blockquote type="cite" cite="mid:x@example.com"><p>HISTORY 135790</p></blockquote><p>OWN</p>`,
	"a program without a mark above its quote, answered below": `<div>On 12/1/26 10:00, A wrote:</div><blockquote type=cite><p>HISTORY 135790</p></blockquote><p>OWN</p>`,
	"outlook":                    `<div>OWN</div><hr style="display:inline-block;width:98%"><div id="divRplyFwdMsg" dir="ltr"><b>From:</b> A &lt;a@example.com&gt;<br><b>Subject:</b> HISTORY</div><div>HISTORY 135790</div>`,
	"outlook, quoted by outlook": `<div>OWN</div><div id="x_appendonsend"></div><div id="x_x_divRplyFwdMsg"><b>From:</b> A</div><div>HISTORY 135790</div>`,
	"yahoo":                      `<div>OWN</div><div id="yahoo_quoted_1234567" class="yahoo_quoted"><div>On Tuesday, A wrote:</div><div>HISTORY 135790</div></div>`,
	"proton":                     `<div>OWN</div><div class="protonmail_quote">On Tuesday, A wrote:<br><blockquote class="protonmail_quote" type="cite">HISTORY 135790</blockquote></div>`,
	"proton on a phone":          `<div>OWN</div><div class="protonmail_quote">-------- Original Message --------<br>On Tuesday, A &lt;<a href="mailto:a@example.com">a@example.com</a>&gt; wrote:<br><blockquote class="protonmail_quote">HISTORY 135790</blockquote></div>`,
	"netease":                    `<div>OWN</div><blockquote id="isReplyContent" style="PADDING-LEFT:1ex"><div>HISTORY 135790</div></blockquote>`,
	"qq":                         `<div>OWN</div><div style="font-size:12px"><div>------------------&nbsp;原始邮件&nbsp;------------------</div><div><b>发件人:</b>&nbsp;"A"&lt;a@example.com&gt;;</div></div><div>HISTORY 135790</div>`,
	"chinese apple mail":         `OWN<br><div><blockquote type="cite"><div>2026年12月1日 上午10:00，A &lt;a@example.com&gt; 写道：</div><div>HISTORY 135790</div></blockquote></div>`,
}

// Mail that was passed on, as the same programs write it.
var forwardBodies = map[string]string{
	"gmail":                  `<div dir="ltr"><br><br><div class="gmail_quote gmail_quote_container"><div dir="ltr" class="gmail_attr">---------- Forwarded message ---------<br>From: <strong class="gmail_sendername">Example</strong><br></div><div>您的验证码是 482913</div></div></div>`,
	"apple mail":             `<div>看一下<br><div><br><blockquote type="cite"><div>Begin forwarded message:</div><br><div><b>From: </b>Example</div><div>您的验证码是 482913</div></blockquote></div></div>`,
	"apple mail, said above": `<div>看一下</div><div>开始转发的邮件：</div><br><blockquote type="cite"><div><b>发件人: </b>Example</div><div>您的验证码是 482913</div></blockquote>`,
	"thunderbird":            `<p>看一下</p><div class="moz-forward-container">-------- Forwarded Message --------<table><tr><th>From: </th><td>Example</td></tr></table><p>您的验证码是 482913</p></div>`,
}

func markCount(cleaned string) int { return strings.Count(cleaned, quoteAttribute+`="`) }

func TestQuotedHistoryIsMarkedInWhatTheCleanerKeeps(t *testing.T) {
	for name, body := range replyBodies {
		cleaned := sanitizeHTML(body)
		if want := 1; name != "qq" && markCount(cleaned) < want {
			t.Errorf("%s: not marked: %q", name, cleaned)
		}
		if strings.Contains(cleaned, "gmail_quote") || !strings.Contains(cleaned, "HISTORY") {
			t.Errorf("%s: %q", name, cleaned)
		}
		own := ownText(cleaned)
		if !strings.Contains(own, "OWN") || strings.Contains(own, "HISTORY") {
			t.Errorf("%s: own words are %q", name, own)
		}
	}
	// On the line above it and on the outermost <blockquote>, and on nothing in that.
	if got := markCount(sanitizeHTML(replyBodies["gmail"])); got != 2 {
		t.Errorf("gmail: %d marks", got)
	}
	for name, body := range forwardBodies {
		if cleaned := sanitizeHTML(body); markCount(cleaned) != 0 || !strings.Contains(ownText(cleaned), "482913") {
			t.Errorf("forwarded, %s: %q", name, cleaned)
		}
	}
	// A pull quote in a newsletter is none.
	if cleaned := sanitizeHTML(`<blockquote cite="https://example.com/a">words</blockquote><blockquote>more</blockquote>`); markCount(cleaned) != 0 {
		t.Errorf("pull quote: %q", cleaned)
	}
}

// Whoever answers a letter point by point writes between the paragraphs it quotes. Gmail and Proton keep that in the element
// that holds the quote, and it is what the person wrote all the same.
func TestAnAnswerInsideTheQuoteIsTheWritersOwn(t *testing.T) {
	const line = `<div dir="ltr" class="gmail_attr">On Tue, Dec 1, 2026 at 10:00 AM A &lt;<a href="mailto:a@example.com">a@example.com</a>&gt; HISTORY wrote:<br></div>`
	quote := func(inner string) string {
		return `<blockquote class="gmail_quote" style="margin:0 0 0 .8ex"><div>` + inner + `</div></blockquote>`
	}
	between := quote("HISTORY 135790"+quote("HISTORY")) + `<div><br></div><div>OWN 1, the code is 246801</div><blockquote style="margin:0 0 0 40px;border:none"><div>OWN 2</div></blockquote>` +
		quote("HISTORY") + `<div>OWN 3</div>`
	for name, body := range map[string]string{
		"gmail":                 `<div>OWN 0</div><div class="gmail_quote gmail_quote_container">` + line + between + `</div><div>OWN 4</div>`,
		"gmail, line in it":     `<div>OWN 0</div><div class="gmail_quote">On 1 Dec, A HISTORY schreef: <br>` + between + `</div><div>OWN 4</div>`,
		"gmail, no line":        `<div>OWN 0</div><div class="gmail_quote">` + between + `</div><div>OWN 4</div>`,
		"gmail, open paragraph": `<div>OWN 0</div><div class="gmail_quote"><p>On 1 Dec, A HISTORY wrote:` + between + `</div><div>OWN 4</div>`,
		"proton":                `<div>OWN 0</div><div class="protonmail_quote">On Tuesday, A HISTORY wrote:<br>` + strings.ReplaceAll(between, `class="gmail_quote"`, `class="protonmail_quote" type="cite"`) + `</div><div>OWN 4</div>`,
		"what a forward says":   `<div>OWN 0</div><div class="gmail_quote">` + line + strings.Replace(between, "HISTORY", "---------- Forwarded message ---------<br>HISTORY", 1) + `</div><div>OWN 4</div>`,
	} {
		cleaned := sanitizeHTML(body)
		own := ownText(cleaned)
		for _, words := range []string{"OWN 0", "OWN 1", "OWN 2", "OWN 3", "OWN 4"} {
			if !strings.Contains(own, words) {
				t.Errorf("%s: %s is taken for history: %q", name, words, cleaned)
			}
		}
		if strings.Contains(own, "HISTORY") || strings.Contains(own, "wrote:") || strings.Contains(own, "---") {
			t.Errorf("%s: own words are %q", name, own)
		}
		if strings.Count(cleaned, "<div") != strings.Count(cleaned, "</div>") {
			t.Errorf("%s: the elements do not match: %q", name, cleaned)
		}
		if code, _ := DetectOTP("Re: login", "", strings.Replace(cleaned, "HISTORY 135790", "Your verification code is 135790", 1)); code != "246801" {
			t.Errorf("%s: code = %q, want the one in the answer", name, code)
		}
	}
	// Where the letter itself stands in the element, a <blockquote> further down is what that letter quotes.
	older := `<blockquote type="cite"><div>HISTORY</div></blockquote><div>HISTORY</div>`
	for name, body := range map[string]string{
		"yahoo":                            `<div>OWN</div><div id="yahoo_quoted_1" class="yahoo_quoted"><div>On Tuesday, A wrote:</div>` + older + `</div><div>OWN</div>`,
		"gmail's mark, by another program": `<div>OWN</div><div class="gmail_quote"><div>On Tuesday, A wrote:</div><div>HISTORY</div>` + older + `</div><div>OWN</div>`,
		"deeper in it":                     `<div>OWN</div><div class="gmail_quote"><div><div>On Tuesday, A wrote:</div>` + older + `</div></div><div>OWN</div>`,
		"a long line":                      `<div>OWN</div><div class="gmail_quote">HISTORY <b title="` + strings.Repeat("a", maxQuoteHeadBytes) + `">HISTORY</b>` + older + `</div><div>OWN</div>`,
	} {
		cleaned := sanitizeHTML(body)
		if own := ownText(cleaned); markCount(cleaned) != 1 || strings.Contains(own, "HISTORY") || strings.Count(own, "OWN") != 2 {
			t.Errorf("%s: own words are %q in %q", name, own, cleaned)
		}
	}
}

// The mark is ours alone: a sender's own is taken out, whatever it is written on and however it is spelled.
func TestASenderCannotWriteTheQuoteMark(t *testing.T) {
	for _, body := range []string{
		`<div data-nexusmail-quote="reply">words</div>`,
		`<div DATA-NEXUSMAIL-QUOTE=tail>words</div>`,
		`<blockquote data-nexusmail-quote='reply" onclick="x'>words</blockquote>`,
		`<p data-nexusmail-quote="reply">words</p>`,
		`<div/data-nexusmail-quote="reply">words</div>`,
		`<table><tr><td data-nexusmail-quote="reply">words</td></tr></table>`,
		`<div class="gmail_quote" data-nexusmail-quote="javascript:alert(1)">---------- Forwarded message ---------<br>words</div>`,
		`<noscript><div data-nexusmail-quote="reply">x</div></noscript><div>words</div>`,
	} {
		if cleaned := sanitizeHTML(body); strings.Contains(cleaned, quoteAttribute) || !strings.Contains(cleaned, "words") {
			t.Errorf("%s became %q", body, cleaned)
		}
	}
	cleaned := sanitizeHTML(`<div class="gmail_quote" data-nexusmail-quote="tail" onclick="x()">On 1 Dec A wrote: words</div>`)
	if cleaned != `<div data-nexusmail-quote="reply">On 1 Dec A wrote: words</div>` {
		t.Errorf("beside one of our own: %q", cleaned)
	}
}

func TestCodesInQuotedHistoryAreNotFoundAgain(t *testing.T) {
	for name, body := range replyBodies {
		cleaned := sanitizeHTML(strings.NewReplacer("HISTORY 135790", "您的验证码是 135790", "OWN", "收到了，谢谢").Replace(body))
		text := cleaned // stands in for the tag-stripped copy the parser makes of mail without a text part
		if code, found := DetectOTP("Re: 登录验证码", stripTags(text), cleaned); found {
			t.Errorf("%s: found %q in the history", name, code)
		}
		if scanned := OTPScanText("Re: 登录验证码", "", cleaned); strings.Contains(scanned, "135790") || !strings.Contains(scanned, "收到了") {
			t.Errorf("%s: scan text %q", name, scanned)
		}
		answered := sanitizeHTML(strings.NewReplacer("HISTORY 135790", "您的验证码是 135790", "OWN", "新的验证码是 246801").Replace(body))
		if code, _ := DetectOTP("Re: 登录验证码", "", answered); code != "246801" {
			t.Errorf("%s: code = %q, want the new one", name, code)
		}
	}
	for name, body := range forwardBodies {
		cleaned := sanitizeHTML(body)
		for _, subject := range []string{"Fwd: 登录", "登录"} {
			if code, _ := DetectOTP(subject, "", cleaned); code != "482913" {
				t.Errorf("forwarded, %s, %q: code = %q", name, subject, code)
			}
		}
	}
	history := "\n\n------------------ 原始邮件 ------------------\n发件人: \"Example\"\n\n您的验证码是 135790"
	quoted := "\n\n在 2026-12-01 10:00，A <a@example.com> 写道：\n> 您的验证码是 135790\n"
	for _, tc := range []struct{ name, subject, text, want string }{
		{"rule", "回复：登录", "好的" + history, ""},
		{"angle brackets", "Re: 登录", "好的" + quoted, ""},
		{"answered below", "Re: 登录", quoted + "新的验证码是 246801", "246801"},
		{"no angle brackets", "Re: login", "Thanks.\n\nOn Tue, Dec 1, 2026 at 10:00 AM Example\n<a@example.com> wrote:\n\nYour verification code is 135790.", ""},
		// Mail passed on is about what was passed on.
		{"forwarded with qq", "转发：登录", "你看看" + history, "135790"},
		{"forwarded with outlook", "[EXT] FW: login", "See below.\n\n-----Original Message-----\nFrom: Example\n\nYour verification code is 135790.", "135790"},
		{"nothing but the quote", "登录", history, "135790"},
		{"an answer to a forward", "Re: Fwd: 登录", "好的" + history, ""},
		{"a letter that says so", "login", "As we wrote:\nYour verification code is 135790.", "135790"},
	} {
		if code, _ := DetectOTP(tc.subject, tc.text, ""); code != tc.want {
			t.Errorf("%s: code = %q, want %q", tc.name, code, tc.want)
		}
	}
	// Outlook writes a forward like a reply; the subject tells.
	cleaned := sanitizeHTML(strings.Replace(replyBodies["outlook"], "HISTORY 135790", "您的验证码是 135790", 1))
	if code, _ := DetectOTP("转发: 登录", "", cleaned); code != "135790" {
		t.Errorf("forwarded with outlook on the web: code = %q", code)
	}
}

// A code in the quote is not offered, and is still found for hiding it from whoever reads the text.
func TestCodesInQuotedHistoryAreFoundForHiding(t *testing.T) {
	for name, body := range replyBodies {
		quoted := strings.NewReplacer("HISTORY 135790", "<p>您的登录验证码为：</p><p>135790</p>", "OWN", "好的，已经收到了").Replace(body)
		cleaned := sanitizeHTML(quoted)
		if codes := CodesToHide("Re: Fwd: 登录验证码", stripTags(cleaned), cleaned, ""); !slices.Equal(codes, []string{"135790"}) {
			t.Errorf("%s: codes = %q", name, codes)
		}
		// Beside a new one, which is offered.
		cleaned = sanitizeHTML(strings.Replace(quoted, "好的，已经收到了", "新的验证码是 246801", 1))
		if codes := CodesToHide("Re: 登录验证码", "", cleaned, "246801"); !slices.Equal(codes, []string{"135790"}) {
			t.Errorf("%s: codes beside the new one = %q", name, codes)
		}
	}
	for _, tc := range []struct {
		name, subject, text, offered string
		want                         []string
	}{
		{"angle brackets", "Re: 登录", "好的\n\n在 2026-12-01 10:00，A <a@example.com> 写道：\n> 您的验证码为：\n> 135790\n", "", []string{"135790"}},
		{"no angle brackets", "Re: login", "Thanks.\n\nOn Tue, Dec 1, 2026 at 10:00 AM Example <a@example.com> wrote:\n\nYour verification code is\n135790", "", []string{"135790"}},
		{"the same one twice", "Re: login", "Your verification code is 135790\n\n> Your verification code is 135790", "135790", nil},
		{"nothing quoted", "login", "Your verification code is 135790", "135790", nil},
		{"no code in the quote", "Re: order", "Friday is fine.\n\n> Does Friday 2026-12-04 work for order 482913?", "", nil},
		// Each letter in the quote has its own, and the newest may still be good.
		{"two letters", "Re: Re: code", "One moment please.\n\nOn Tue, Dec 16, 2026 at 9:00 AM Kim <k@example.com> wrote:\n> The new verification code we have just sent to you is\n> 482913\n>\n" +
			"> On Mon, Dec 15, 2026 at 9:00 AM Me <me@example.com> wrote:\n>> Verification code:\n>> 135790\n", "", []string{"482913", "135790"}},
		{"of unlike length", "Re: login", "Thanks.\n\n> Your code:\n> 4829\n>\n> Your code:\n> 135790", "", []string{"135790", "4829"}},
		{"a list of them", "Re: login", "Thanks.\n\n> Your backup codes. Each backup code works once:\n> 4417 9023\n> 5528 1134", "", []string{"44179023", "55281134", "4417", "9023", "5528", "1134"}},
		{"with few words", "Re: login", "Thanks.\n\n> Here is the code:\n> 482913\n>\n>> The code is\n>> 135790", "", []string{"482913", "135790"}},
		// Not every number beside a word that has other uses, and none of a date.
		{"an order", "Re: order", "Friday is fine.\n\n> Product code: 4411\n> Quantity: 1200\n> Price each: 3280", "", []string{"4411"}},
		{"dates", "Re: login", "Thanks.\n\n> Date: Tue, 16 Dec 2026 09:00:00 +0800\n> Subject: Your passcode\n>\n> It was sent on Dec 16, 2026, 09:00 GMT-0500.\n> © 2026 Example", "", nil},
		{"a date over two lines", "Re: login", "Thanks.\n\n> On Tue, Dec 16,\n> 2026 at 9:00 AM Kim wrote:\n>> Your verification code has expired.", "", nil},
		{"a date in korean", "Re: login", "Thanks.\n\n> 2026년 12월 16일 (수) 오전 9:00, Kim님이 작성:\n>> 인증번호를 보냈습니다. 2026. 12. 16.", "", nil},
		{"one like a year", "Re: login", "Thanks.\n\n> Your passcode:\n> 2048", "", []string{"2048"}},
	} {
		if codes := CodesToHide(tc.subject, tc.text, "", tc.offered); !slices.Equal(codes, tc.want) {
			t.Errorf("%s: codes = %q, want %q", tc.name, codes, tc.want)
		}
	}
	head := func(day string) string {
		return `<div class="gmail_attr">On ` + day + `, 2026 at 9:00 AM Kim &lt;k@example.com&gt; wrote:<br></div><blockquote class="gmail_quote">`
	}
	cleaned := sanitizeHTML(`<div>One moment please.</div><div class="gmail_quote">` + head("Tue, Dec 16") + `<p>The new verification code we have just sent to you is</p><p>482913</p>` +
		`<div class="gmail_quote">` + head("Mon, Dec 15") + `<p>Verification code:</p><p>135790</p></blockquote></div></blockquote></div>`)
	if codes := CodesToHide("Re: Re: code", "", cleaned, ""); !slices.Equal(codes, []string{"482913", "135790"}) {
		t.Errorf("two letters in HTML: codes = %q", codes)
	}
	long := strings.Repeat("Nothing to see in this line of the answer.\n", 2*maxOTPScanBytes/40)
	if codes := CodesToHide("Re: login", long+"\n> Your verification code is\n> 482913", "", ""); !slices.Equal(codes, []string{"482913"}) {
		t.Errorf("below a long answer: codes = %q", codes)
	}
	var many strings.Builder
	for i := range 100 {
		fmt.Fprintf(&many, "> Your code: %d\n", 482913+i)
	}
	if codes := CodesToHide("Re: login", "Thanks.\n\n"+many.String(), "", ""); len(codes) != maxCodesToHide || codes[0] != "482913" {
		t.Errorf("of a hundred: codes = %q", codes)
	}
}

// Codes that DetectOTP is not sure of, and leaves alone: they are hidden and not offered.
func TestACodeAloneBelowItsWordsIsFoundForHiding(t *testing.T) {
	for _, tc := range []struct {
		name, subject, text, html string
		want                      []string
	}{
		{"one digit", "Your Steam account: Access from new device", "Login Code\n\nX7KQT\n\nIf this was not you", "", []string{"X7KQT"}},
		{"no digit", "Your Steam account: Access from new device", "Here is the Steam Guard code you need to login to account sam:\r\n\r\nBXKQT\r\n", "", []string{"BXKQT"}},
		{"in chinese", "您的 Steam 帐户：来自新设备的访问", "您登录帐户 sam 所需的 Steam 令牌代码：\nNF3QT", "", []string{"NF3QT"}},
		{"in a page", "Your Steam account", "Login CodeX7KQTIf this was not you", "<table><tr><td>Login Code</td></tr><tr><td> <b>X7KQT</b> </td></tr></table><p>If this was not you</p>", []string{"X7KQT"}},
		{"digits below other words", "Your GitHub launch code", "Continue signing up for GitHub by entering the code below:\n\n48213957\n\nOpen GitHub: https://github.com/account_verifications", "", []string{"48213957"}},
		{"in groups and bold", "Your launch code", "Continue by entering the code below:\n\n*482 139*", "", []string{"482139"}},
		{"quoted", "Re: Steam", "Is this you?\n\n> Login Code\n>\n> BXKQT\n", "", []string{"BXKQT"}},
		{"a word", "Your order", "PRODUCT CODE\nPRICE\nTOTAL", "", nil},
		{"a year", "Our code of conduct", "Changes to the code of conduct\n2026", "", nil},
		{"a price", "Your order", "Product code\n$12,345", "", nil},
		{"below something else", "Your order", "Use the code below at the door.\nOrder number\n48213957", "", nil},
		{"not alone", "Hello", "We spoke of the code.\nX7KQT is what I use", "", nil},
	} {
		if codes := CodesToHide(tc.subject, tc.text, tc.html, ""); !slices.Equal(codes, tc.want) {
			t.Errorf("%s: codes = %q, want %q", tc.name, codes, tc.want)
		}
		if code, _ := DetectOTP(tc.subject, tc.text, tc.html); code != "" {
			t.Errorf("%s: offered %q", tc.name, code)
		}
	}
	if codes := CodesToHide("Your code", "Your verification code:\n482913", "", "482913"); codes != nil {
		t.Errorf("beside the one offered: %q", codes)
	}
}

func stripTags(cleaned string) string {
	var output strings.Builder
	for {
		words, rest, found := strings.Cut(cleaned, "<")
		output.WriteString(words)
		if !found {
			return output.String()
		}
		_, cleaned, _ = strings.Cut(rest, ">")
	}
}

func TestDigitsInAddressesAreNoCodes(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"a link and a shorter code", "验证码：4821，或打开 https://example.com/verify/482913 登录", "4821"},
		{"only a help link", "Your verification code was sent. Help: https://support.example.com/answer/185833?hl=en", ""},
		{"a link without a scheme", "验证码已发送，帮助见 www.example.com/answer/185833", ""},
		{"a mail address", "10000@qq.com 的验证码：4821", "4821"},
		{"chinese right after the link", "请打开https://example.com/v/482913，验证码为4821。", "4821"},
		{"link in brackets", "Go to <https://example.com/v/482913>482914 is your verification code", "482914"},
	} {
		if code, _ := DetectOTP("", tc.text, ""); code != tc.want {
			t.Errorf("%s: code = %q, want %q", tc.name, code, tc.want)
		}
		if scanned := OTPScanText("", tc.text, ""); strings.Contains(scanned, "185833") || strings.Contains(scanned, "482913") {
			t.Errorf("%s: scan text %q", tc.name, scanned)
		}
	}
	link := `<p>验证码：4821</p><a href="https://example.com/v/482913">https://example.com/v/482913</a>`
	if code, _ := DetectOTP("", "", link); code != "4821" {
		t.Errorf("a link in HTML: code = %q", code)
	}
}

func TestFullWidthCodesAreReadAsTheyAreTyped(t *testing.T) {
	if code, _ := DetectOTP("", "您的驗證碼為：１２３４５６", ""); code != "123456" {
		t.Errorf("digits: %q", code)
	}
	if code, _ := DetectOTP("", "確認コード　Ａ３Ｆ９Ｋ２", ""); code != "A3F9K2" {
		t.Errorf("letters: %q", code)
	}
	if scanned := OTPScanText("驗證碼", "", "<p>１２３４５６</p>"); !strings.Contains(scanned, "123456") {
		t.Errorf("scan text %q", scanned)
	}
}

func TestQuotesAreLinear(t *testing.T) {
	const size = 1 << 20
	for name, input := range map[string]string{
		"open quotes":        strings.Repeat(`<blockquote type=cite>`, size/22),
		"quotes with words":  strings.Repeat(`<blockquote type=cite>a`, size/23),
		"open tags":          "gmail_quote" + strings.Repeat(`<blockquote `, size/12),
		"long prefix":        `<div class="` + strings.Repeat("x_", size/2) + `gmail_quote">a</div>`,
		"closed quotes":      strings.Repeat(`<div class=gmail_quote>-----</div>`, size/34),
		"answered quotes":    strings.Repeat(`<div class=gmail_quote>a<blockquote class=gmail_quote>b</blockquote>c</div>`, size/76),
		"open blocks":        strings.Repeat(`<div class=gmail_quote>a<blockquote class=gmail_quote></blockquote>`, size/68),
		"one full of quotes": `<div class=gmail_quote>` + strings.Repeat(`<blockquote class=gmail_quote>b</blockquote>`, size/44),
		"never a quote":      `<div class=gmail_quote>` + strings.Repeat(`<b>b</b>`, size/8) + strings.Repeat(`<blockquote class=gmail_quote>b</blockquote>`, 1000),
	} {
		within(t, name, func() { ownText(sanitizeHTML(input)) })
	}
	for name, text := range map[string]string{
		"attributions": strings.Repeat("On 1, a@b wrote:\n>\n", size/19), "one line": strings.Repeat("a@", size/2), "brackets": strings.Repeat("[", size),
		"dots": strings.Repeat("a.", size/2) + "@",
	} {
		within(t, name, func() { DetectOTP(text, text, ""); OTPScanText(text, text, text); CodesToHide("", text, text, "") })
	}
}
