package mail

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Raw bytes of the legacy charsets, made with CPython's codecs like the charset corpus.
const (
	gbkSubject  = "\xb9\xd8\xd3\xda\xc4\xea\xd6\xd5\xbd\xe1\xcb\xe3\xb5\xc4\xcd\xa8\xd6\xaa" // 关于年终结算的通知
	gbkName     = "\xd5\xc5\xc8\xfd"                                                         // 张三
	gbkFile     = "\xb1\xa8\xb1\xed.xls"                                                     // 报表.xls
	gbkSentence = "\xc4\xfa\xb5\xc4\xd1\xe9\xd6\xa4\xc2\xeb\xca\xc7482913\xa3\xac\xc7\xeb\xce\xf0\xb8\xe6\xcb\xdf\xcb\xfb\xc8\xcb\xa1\xa3"
	sentence    = "您的验证码是482913，请勿告诉他人。"
)

func TestReadableTextWorksOutTheCharset(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"ascii", "Re: invoice", "Re: invoice"},
		{"utf-8", "关于年终结算的通知", "关于年终结算的通知"},
		{"gbk", gbkSubject, "关于年终结算的通知"},
		{"gbk after a word", "iPhone\xca\xd6\xbb\xfa", "iPhone手机"},
		{"gbk among many letters", "Re: Re: NexusMail iOS beta \xb2\xe2\xca\xd4", "Re: Re: NexusMail iOS beta 测试"},
		{"traditional in gbk", "\xf2\x9e\xd7C\xb4a123456", "驗證碼123456"},
		{"gbk cut in the middle of a character", gbkSubject[:len(gbkSubject)-1], "关于年终结算的通\uFFFD"},
		// Cut at a number of bytes by the sender: the rest stays what it is instead of turning into other characters.
		{"utf-8 cut short", "您的订单已经发货"[:23], "您的订单已经发\uFFFD"},
		{"short utf-8 cut short", "您好"[:5], "您\uFFFD"},
		{"utf-8 with one bad byte", "Prénom\xff : Zoé", "Prénom\uFFFD : Zoé"},
		{"latin", "Gr\xf6\xdfe: Rechnung f\xfcr M\xe4rz", "Größe: Rechnung für März"},
		{"latin with two accents in a row", "Votre compte cr\xe9\xe9", "Votre compte créé"},
		{"latin capitals", "Soci\xe9t\xe9 G\xe9n\xe9rale", "Société Générale"},
		{"noise", "\xff\xfe\x80", "\uFFFD"},
	} {
		got := readableText(tc.input)
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		if !utf8.ValidString(got) {
			t.Errorf("%s: the result is not UTF-8", tc.name)
		}
	}
}

func TestHeaderFieldsInRawGBKAreReadable(t *testing.T) {
	head := "From: " + gbkName + " <boss@example.cn>\r\nTo: \"" + gbkName + "\" <me@example.cn>, <you@example.cn>\r\nSubject: " + gbkSubject + "\r\n"
	header := ParseHeader([]byte(head))
	if header.Subject != "关于年终结算的通知" {
		t.Errorf("list subject = %q", header.Subject)
	}
	if len(header.From) != 1 || header.From[0].Name != "张三" || header.From[0].Address != "boss@example.cn" {
		t.Errorf("list sender = %v", header.From)
	}
	if len(header.To) != 2 || header.To[0].Name != "张三" {
		t.Errorf("list recipients = %v", header.To)
	}
	parsed, err := Parse(strings.NewReader(head + "\r\nbody"))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Subject != "关于年终结算的通知" || len(parsed.From) != 1 || parsed.From[0].Name != "张三" || len(parsed.To) != 2 {
		t.Errorf("reader: subject %q from %v to %v", parsed.Subject, parsed.From, parsed.To)
	}
	// An encoded word that says UTF-8 and holds GBK.
	if got := decodeHeader("=?utf-8?Q?=B9=D8=D3=DA=C4=EA=D6=D5?="); got != "关于年终" {
		t.Errorf("mislabelled encoded word = %q", got)
	}
}

func TestBodiesInRawGBKAreReadable(t *testing.T) {
	for _, contentType := range []string{"", "Content-Type: text/plain\r\n", "Content-Type: text/plain; charset=us-ascii\r\n", "Content-Type: text/plain; charset=utf-8\r\n"} {
		parsed, err := Parse(strings.NewReader("Subject: x\r\n" + contentType + "\r\n" + gbkSentence))
		if err != nil || parsed.Text != sentence {
			t.Errorf("%q: %q %v", contentType, parsed.Text, err)
		}
	}
	page := func(head, body string) string {
		return "Subject: x\r\nContent-Type: text/html\r\n\r\n<html><head>" + head + "</head><body><table><tr><td>" + body + "</td></tr></table></body></html>"
	}
	big5 := "\xb3\xf8\xbb\xf9\xb3\xe6"
	for _, tc := range []struct{ name, message, want string }{
		{"no charset", page("", gbkSentence), sentence},
		{"named in a meta", page(`<meta http-equiv="Content-Type" content="text/html; charset=gb2312">`, gbkSentence), sentence},
		{"named wrongly in a meta", page(`<meta charset="utf-8">`, gbkSentence), sentence},
		{"big5 in a meta", page(`<meta charset=big5>`, big5), "報價單"},
	} {
		parsed, err := Parse(strings.NewReader(tc.message))
		if err != nil || !strings.Contains(parsed.HTML, tc.want) || !strings.Contains(parsed.Text, tc.want) {
			t.Errorf("%s: html %q text %q %v", tc.name, parsed.HTML, parsed.Text, err)
		}
		if code, _ := DetectOTP("", "", parsed.HTML); strings.Contains(tc.want, "482913") && code != "482913" {
			t.Errorf("%s: code = %q", tc.name, code)
		}
	}
}

func TestReadableTextIsLinear(t *testing.T) {
	for name, input := range map[string]string{
		"gbk": strings.Repeat(gbkSentence, 60_000), "bad bytes": strings.Repeat("\xff", 2<<20), "leads": strings.Repeat("\xf0", 2<<20),
		"open meta": "\xff" + strings.Repeat("<meta ", 300_000), "half escapes": strings.Repeat("%\xb1", 1<<20),
	} {
		within(t, name, func() { readableHTML(input) })
	}
}

func within(t *testing.T, name string, work func()) {
	t.Helper()
	start := time.Now()
	work()
	if elapsed := time.Since(start); elapsed >= tooSlow {
		t.Errorf("%s took %v, want < %v", name, elapsed, tooSlow)
	}
}
