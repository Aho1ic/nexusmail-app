package mail

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDetectOTP(t *testing.T) {
	cases := []struct {
		name    string
		subject string
		text    string
		html    string
		want    string
	}{
		{
			name:    "chinese subject only",
			subject: "【某服务】验证码 123456",
			want:    "123456",
		},
		{
			name: "chinese body with colon",
			text: "您好，您的验证码是：845201，请在 10 分钟内使用。",
			want: "845201",
		},
		{
			name:    "chinese microsoft security code",
			subject: "Re: 个人 Microsoft 帐户安全代码",
			text:    "请对个人 Microsoft 帐户使用以下安全代码。 安全代码: 128525",
			want:    "128525",
		},
		{
			name: "english body",
			text: "Your verification code is 902134. It expires in 5 minutes.",
			want: "902134",
		},
		{
			name: "code precedes keyword",
			text: "551204 is your one-time password. Do not share it.",
			want: "551204",
		},
		{
			// The parser's bluemonday fallback glues the cells into "12345610",
			// so DetectOTP must flatten the HTML itself.
			name: "table cells are not merged",
			text: "验证码12345610分钟内有效",
			html: "<table><tr><td>验证码</td><td>123456</td><td>10分钟</td></tr></table>",
			want: "123456",
		},
		{
			name: "html without plain text",
			html: "<div><p>动态密码</p><p><strong>778291</strong></p><p>请勿泄露</p></div>",
			want: "778291",
		},
		{
			name: "four digit code",
			text: "校验码：4821",
			want: "4821",
		},
		{
			name: "eight digit code",
			text: "Your security code: 41926087",
			want: "41926087",
		},
		{
			name: "uppercase alphanumeric code",
			text: "验证码 A3F9K2 有效期 15 分钟",
			want: "A3F9K2",
		},
		{
			name: "six digits beat a closer four digit run",
			text: "验证码 12 分钟内有效：238877",
			want: "238877",
		},
		{
			name:    "subject wins over body",
			subject: "验证码：135790",
			text:    "另一个验证码 246802 已失效",
			want:    "135790",
		},
		{
			name: "script contents are ignored",
			html: "<div>验证码</div><script>var otp = 999999;</script><div>314159</div>",
			want: "314159",
		},
		{
			name: "html entities are decoded",
			html: "<p>验证码&nbsp;&nbsp;620913</p>",
			want: "620913",
		},
		{
			name: "keyword is case insensitive",
			text: "YOUR VERIFICATION CODE IS 707070",
			want: "707070",
		},
		{
			name:    "microsoft password reset your code",
			subject: "Personal Microsoft account password reset",
			text:    "We received a request to reset the password for your Microsoft account.\r\n\r\nHere is your code: 862329\r\n\r\nIf you didn't request a password reset, you can ignore this message.",
			want:    "862329",
		},
		{
			name: "microsoft html splits your code across blocks",
			html: `<p>Here is your</p><table><tr><td>code:</td></tr><tr><td><strong>862329</strong></td></tr></table>`,
			want: "862329",
		},
		{
			name: "reset code phrase",
			text: "Use this reset code to continue: 441920",
			want: "441920",
		},
		{
			name: "sign-in code with hyphenated keyword",
			text: "Your sign-in code is 550918. It expires in 10 minutes.",
			want: "550918",
		},
		{
			name: "enter this code",
			text: "Enter this code to verify your identity 773310",
			want: "773310",
		},
		{
			name: "chinese 你的代码",
			text: "你的代码是 690214，请在 10 分钟内使用。",
			want: "690214",
		},
		{
			name: "chinese dongtaima",
			text: "您的动态码为 492015，切勿告知他人。",
			want: "492015",
		},
		{
			name: "chinese jihuoma",
			text: "账户激活码：338192",
			want: "338192",
		},
		{
			name: "code is keyword",
			text: "Your security code is 884129",
			want: "884129",
		},
		{
			name: "code: keyword with colon",
			text: "Here is the code: 519203",
			want: "519203",
		},
		{
			name: "uppercase PIN",
			text: "Your temporary PIN is 918234.",
			want: "918234",
		},
		{
			name: "segmented space code 3+3",
			text: "您的验证码是 123 456，请在5分钟内输入。",
			want: "123456",
		},
		{
			name: "segmented hyphen code 3+3",
			text: "Your verification code is 789-012.",
			want: "789012",
		},
		{
			name: "segmented space code 4+4",
			text: "Your security code is 1234 5678.",
			want: "12345678",
		},
		{
			name: "segmented hyphen code 4+4",
			text: "Verification code: 8765-4321",
			want: "87654321",
		},
		{
			name: "segmented 2+2+2 space code",
			text: "动态密码：12 34 56",
			want: "123456",
		},
		// 2026-12-14: Slack mails a six-character code split by a hyphen, which
		// may be letters only; it was read as a sign-in link instead.
		{
			name:    "slack subject with a mixed dashed code",
			subject: "Slack confirmation code: Q7T-XK2",
			want:    "Q7TXK2",
		},
		{
			name: "slack body with a letters-only dashed code",
			html: "<p>Your confirmation code is below — enter it in your open browser window and we'll help you get signed in.</p><p>FQK-WBR</p><p>If you didn't request this email, there's nothing to worry about.</p>",
			want: "FQKWBR",
		},
		{
			name:    "chinese slack subject",
			subject: "Slack 确认码：4KP-7ZD",
			want:    "4KP7ZD",
		},
		{
			name: "a six-digit code beats a dashed code near the same keyword",
			text: "Your verification code is 482913. Reference ABC-DEF.",
			want: "482913",
		},
		// 2026-12-01 R04: the subject check behind lock-screen previews runs on
		// this detector, so every language the app extracts in must be here.
		{
			name:    "japanese subject with a letter-and-digit code",
			subject: "【サービス】認証コード K7Q2P9",
			want:    "K7Q2P9",
		},
		{
			name:    "korean subject",
			subject: "[서비스] 인증번호 [482913]",
			want:    "482913",
		},
		{
			name:    "korean phrase with a space",
			subject: "로그인 코드: 3J8K2M",
			want:    "3J8K2M",
		},
		{
			name:    "traditional chinese subject",
			subject: "您的登入碼為 551204",
			want:    "551204",
		},
		{
			name:    "german subject",
			subject: "Ihr Bestätigungscode lautet 730016",
			want:    "730016",
		},
		{
			name:    "french subject",
			subject: "Votre code de vérification : 902134",
			want:    "902134",
		},
		{
			name:    "spanish subject",
			subject: "Tu código de verificación es 845201",
			want:    "845201",
		},
		{
			name:    "portuguese subject",
			subject: "Seu código de verificação: 128525",
			want:    "128525",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			code, ok := DetectOTP(testCase.subject, testCase.text, testCase.html)
			if !ok || code != testCase.want {
				t.Fatalf("DetectOTP() = %q, %v; want %q, true", code, ok, testCase.want)
			}
		})
	}
}

func TestDetectOTPRejects(t *testing.T) {
	cases := []struct {
		name    string
		subject string
		text    string
		html    string
	}{
		{
			name:    "no keyword means no code",
			subject: "订单 583920 已发货",
			text:    "您的订单 583920 已经发货，快递单号 SF1234567890。",
		},
		{
			name: "promo code is not an otp",
			text: "使用优惠码 SAVE20 立减 20 元，活动截止 2026 年 8 月 20 日。",
		},
		{
			name: "coupon code keyword is not matched",
			text: "Use discount code 445566 at checkout for 10% off.",
			// "discount code" is not in the keyword list; a bare "code" must not fire.
			// "your code" must also stay a two-word phrase, so "your discount code" is not a hit.
		},
		{
			name: "promo your discount code is not an otp",
			text: "Here is your discount code: 445566. Enjoy 10% off.",
		},
		{
			name: "keyword inside a longer word does not fire",
			text: "Shipping notice 778899 for your parcel.",
		},
		{
			name: "year next to keyword is rejected",
			text: "验证码功能自 2019 年起启用",
		},
		{
			name: "date component is rejected",
			text: "验证码 2026-08-20 之后停止发送",
		},
		{
			name: "amount is rejected",
			text: "验证码服务费 ¥1200 已扣除",
		},
		{
			name: "digit run that is too long is rejected",
			text: "验证码发送至 13800138000",
		},
		{
			name: "lowercase mixed token is rejected",
			text: "验证码 step2 已完成",
		},
		{
			name: "keyword with no nearby digits",
			text: "验证码已过期，请重新获取新的凭据以继续登录当前账户，谢谢配合，如有疑问请联系客服 support",
		},
		{
			name: "empty input",
		},
		{
			name: "lowercase pin word is not an otp keyword",
			text: "Please pin this important update: 554433 customers joined.",
		},
		{
			name: "order number near keyword is not an otp",
			text: "验证码已失效。订单编号：20241003",
		},
		{
			name: "currency amount near keyword is not an otp",
			text: "验证码系统扣费 $5000 成功",
		},
		{
			name: "date near keyword is not an otp",
			text: "验证码有效截止日期 2026-10-03 请注意",
		},
		{
			name: "lower-case dashed pair is a phrase, not a code",
			text: "Your confirmation code is one-two away.",
		},
		{
			name: "longer hyphenated chain is a part number",
			text: "Confirmation code: ABC-DEF-GHI",
		},
		{
			name: "dashed halves of the wrong lengths",
			text: "Confirmation code: ABCD-EFG or AB-CDE",
		},
		{
			name: "dashed code without a keyword",
			text: "Model ABC-123 is back in stock.",
		},
		{
			name: "dashed pair glued to an underscore",
			text: "Confirmation code: _ABC-DEF",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if code, ok := DetectOTP(testCase.subject, testCase.text, testCase.html); ok {
				t.Fatalf("DetectOTP() = %q, true; want no detection", code)
			}
		})
	}
}

func TestHTMLToTextSeparatesBlocks(t *testing.T) {
	got := htmlToText("<table><tr><td>123456</td><td>10分钟</td></tr></table>")
	for _, unwanted := range []string{"12345610"} {
		if contains(got, unwanted) {
			t.Fatalf("htmlToText() = %q, must not contain %q", got, unwanted)
		}
	}
	if !contains(got, "123456") || !contains(got, "10分钟") {
		t.Fatalf("htmlToText() = %q, want both cell values preserved", got)
	}
	// The cleaner keeps <center>, which ends a line like any block.
	if got := htmlToText(sanitizeHTML("<center>123456</center>10分钟")); contains(got, "12345610") {
		t.Fatalf("htmlToText() = %q, a centred code ran into the text after it", got)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0
}

func indexOf(haystack, needle string) int {
	for offset := 0; offset+len(needle) <= len(haystack); offset++ {
		if haystack[offset:offset+len(needle)] == needle {
			return offset
		}
	}
	return -1
}

func TestOTPScanTextFlattensHTMLAndFits(t *testing.T) {
	html := `<style>.c{color:#123456}</style><table><tr><td>验证码</td><td>482913</td><td>10 分钟</td></tr></table>`
	got := OTPScanText(" Your code ", "验证码48291310 分钟", html)
	if strings.Contains(got, "#123456") || strings.Contains(got, "48291310") {
		t.Fatalf("scan text kept markup or glued cells: %q", got)
	}
	if !strings.HasPrefix(got, "Your code\n") || !strings.Contains(got, "482913") {
		t.Fatalf("scan text = %q, want the subject then the flattened cells", got)
	}
	if got := OTPScanText("s", "plain 123456", ""); got != "s\nplain 123456" {
		t.Fatalf("text-only scan text = %q", got)
	}
	if got := OTPScanText("", strings.Repeat("验", 10000), ""); len(got) > maxOTPScanBytes || !utf8.ValidString(got) {
		t.Fatalf("scan text is %d bytes (valid=%v), want at most %d", len(got), utf8.ValidString(got), maxOTPScanBytes)
	}
}
