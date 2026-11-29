package mail

import (
	"strings"
	"testing"
)

// The charset corpus pins what inbound decoding produces for the legacy
// encodings real mail still arrives in. golang.org/x/text does the decoding
// (go-message/charset), so a version bump of x/text is checked against this
// table: it passed on v0.34.0 and must keep passing on whatever go.mod pins now
// (docs/adr/002-mailcore-bridge.md asks for exactly this comparison). The
// encoded bytes were produced with CPython's codecs, an implementation
// independent of x/text, so the table is not x/text grading its own output.
var charsetCorpus = []struct {
	charset string
	base64  string
	want    string
}{
		{"gb2312", "vPLM5dbQzsSjusTjusOjrMrAveejocrVvP7P5A==", "简体中文：你好，世界！收件箱"},
		{"gbk", "t7Hzd8Vjuobzd6O608q8/qG40enWpMLrobkxMjM0NTY=", "繁體與簡體：邮件「验证码」123456"},
		{"gb18030", "y8TX1r3ao7qVMoI2gTnuOYI1hzg=", "四字节：𠀀㐀䶵"},
		{"big5", "wWPF6aSkpOWhR7F6pm6hQblxpGy2bKXz", "繁體中文：您好，電子郵件"},
		{"shift_jis", "k/qWe4zqgsyDgYFbg4uBRoKxgvGCyYK/gs2BQbbAtsU=", "日本語のメール：こんにちは、ｶﾀｶﾅ"},
		{"euc-jp", "xvzL3LjsoaezzsenpbOhvKXJ", "日本語：確認コード"},
		{"iso-2022-jp", "GyRCN29MPiEnMnE1RCROJCpDTiRpJDsbKEI=", "件名：会議のお知らせ"},
		{"euc-kr", "x9Gxub7uILjewM86IL7Is+fHz7y8v+Q=", "한국어 메일: 안녕하세요"},
		{"koi8-r", "8tXT08vPxSDQydPYzc86INDSydfF1A==", "Русское письмо: привет"},
		{"windows-1252", "Q2Fm6SCTcXVvdGVklCCWIG5h73ZlIIA=", "Café “quoted” – naïve €"},
		{"iso-8859-1", "R3L832UgYXVzIEv2bG4=", "Grüße aus Köln"},
		{"windows-1251", "yu7kIO/u5PLi5fDm5OXt6P8=", "Код подтверждения"},
}

func TestCharsetCorpusDecodesBodies(t *testing.T) {
	for _, tc := range charsetCorpus {
		t.Run(tc.charset, func(t *testing.T) {
			message := raw(
				"From: sender@example.com",
				"To: me@example.com",
				"Subject: corpus",
				"MIME-Version: 1.0",
				`Content-Type: text/plain; charset="`+tc.charset+`"`,
				"Content-Transfer-Encoding: base64",
				"",
				tc.base64,
			)
			parsed, err := Parse(strings.NewReader(message))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(parsed.Text); got != tc.want {
				t.Errorf("%s body decoded to %q, want %q", tc.charset, got, tc.want)
			}
		})
	}
}

func TestCharsetCorpusDecodesEncodedWordSubjects(t *testing.T) {
	for _, tc := range charsetCorpus {
		t.Run(tc.charset, func(t *testing.T) {
			message := raw(
				"From: sender@example.com",
				"To: me@example.com",
				"Subject: =?"+tc.charset+"?B?"+tc.base64+"?=",
				"Content-Type: text/plain; charset=utf-8",
				"",
				"body",
			)
			parsed, err := Parse(strings.NewReader(message))
			if err != nil {
				t.Fatal(err)
			}
			if parsed.Subject != tc.want {
				t.Errorf("%s subject decoded to %q, want %q", tc.charset, parsed.Subject, tc.want)
			}
		})
	}
}
