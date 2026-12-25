package mail

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func kindsOf(signals []PhishingSignal) string {
	kinds := make([]string, 0, len(signals))
	for _, signal := range signals {
		kinds = append(kinds, signal.Kind+"/"+signal.Level)
	}
	return strings.Join(kinds, ",")
}

func findSignal(signals []PhishingSignal, kind string) *PhishingSignal {
	for index := range signals {
		if signals[index].Kind == kind {
			return &signals[index]
		}
	}
	return nil
}

func TestDetectPhishingFindsEachSign(t *testing.T) {
	cases := []struct {
		name, fromName, from, html string
		kind, level, brand         string
		shown, actual              string
	}{
		{name: "zero width space in the display name", fromName: "Pay\u200bPal Service", from: "notice@mailer.example.net",
			kind: PhishingHiddenCharacters, level: PhishingLevelDanger},
		{name: "right-to-left override in the address", fromName: "Billing", from: "billing\u202e@example.com",
			kind: PhishingHiddenCharacters, level: PhishingLevelDanger},
		{name: "Cyrillic letters spelling apple", fromName: "Support", from: "id@аррӏе.com",
			kind: PhishingLookalikeLetters, level: PhishingLevelDanger, shown: "аррӏе.com"},
		{name: "one Cyrillic a inside a Latin name", fromName: "Service", from: "service@pаypal.com",
			kind: PhishingLookalikeLetters, level: PhishingLevelDanger},
		{name: "digit one for the letter l", fromName: "Service", from: "service@paypa1.com",
			kind: PhishingNearBrandDomain, level: PhishingLevelDanger, brand: "PayPal", actual: "paypa1.com"},
		{name: "rn for m", fromName: "Account", from: "no-reply@rnicrosoft.com",
			kind: PhishingNearBrandDomain, level: PhishingLevelDanger, brand: "Microsoft"},
		{name: "a doubled letter", fromName: "Account", from: "no-reply@paypall.com",
			kind: PhishingNearBrandDomain, level: PhishingLevelDanger, brand: "PayPal"},
		{name: "a letter left out", fromName: "Account", from: "no-reply@micosoft.com",
			kind: PhishingNearBrandDomain, level: PhishingLevelDanger, brand: "Microsoft"},
		{name: "brand plus a lure word", fromName: "Notice", from: "notice@paypal-verify.top",
			kind: PhishingNearBrandDomain, level: PhishingLevelDanger, brand: "PayPal", actual: "paypal-verify.top"},
		{name: "ordinary-word brand as a hyphenated part", fromName: "Notice", from: "notice@apple-id-support.com",
			kind: PhishingNearBrandDomain, level: PhishingLevelDanger, brand: "Apple"},
		{name: "lure word in front", fromName: "Notice", from: "notice@secure-alipay.cn",
			kind: PhishingNearBrandDomain, level: PhishingLevelDanger, brand: "支付宝"},
		{name: "a brand's name on a free mailbox", fromName: "PayPal Support", from: "paypal.help.desk@gmail.com",
			kind: PhishingBrandDisplayName, level: PhishingLevelDanger, brand: "PayPal", shown: "PayPal Support", actual: "gmail.com"},
		{name: "a Chinese bank's name with service words", fromName: "中国工商银行客服中心", from: "kefu@icbc-notice.cn",
			kind: PhishingBrandDisplayName, level: PhishingLevelDanger, brand: "中国工商银行"},
		{name: "an ordinary-word brand with a service word", fromName: "Apple Support", from: "support@help-desk.io",
			kind: PhishingBrandDisplayName, level: PhishingLevelDanger, brand: "Apple"},
		{name: "a brand's name around a quoted address", fromName: "PayPal (service@paypal.com)", from: "x@evil.top",
			kind: PhishingBrandDisplayName, level: PhishingLevelDanger, brand: "PayPal"},
		{name: "a brand's address as the display name", fromName: "service@paypal.com", from: "x@evil.top",
			kind: PhishingDisplayNameAddr, level: PhishingLevelDanger, shown: "service@paypal.com", actual: "x@evil.top"},
		{name: "another address as the display name", fromName: "alice@example.org", from: "help@helpdesk.io",
			kind: PhishingDisplayNameAddr, level: PhishingLevelCaution},
		{name: "link text names a brand's site, the link goes elsewhere", fromName: "Shop", from: "news@shop.cn",
			html: `<p>Sign in at <a href="https://login-pp.xyz/a">www.paypal.com</a></p>`,
			kind: PhishingLinkTextMismatch, level: PhishingLevelDanger, shown: "paypal.com", actual: "login-pp.xyz"},
		{name: "link text names another site", fromName: "Shop", from: "news@shop.cn",
			html: `<a href="https://other.net/x">https://www.example.com/offer</a>`,
			kind: PhishingLinkTextMismatch, level: PhishingLevelCaution, shown: "example.com", actual: "other.net"},
		{name: "Safe Links wrapping somewhere else", fromName: "IT", from: "it@corp.example",
			html: `<a href="https://nam12.safelinks.protection.outlook.com/?url=https%3A%2F%2Flogin-pp.xyz%2F&amp;data=1">www.paypal.com</a>`,
			kind: PhishingLinkTextMismatch, level: PhishingLevelDanger, actual: "login-pp.xyz"},
		{name: "a link to a public IP address", fromName: "Bank", from: "notice@bank.example.com",
			html: `<a href="http://8.8.8.8/login">Sign in</a>`,
			kind: PhishingIPLink, level: PhishingLevelCaution, actual: "8.8.8.8"},
		{name: "brand text under the sender's own tracker still counts", fromName: "Notice", from: "x@evil.top",
			html: `<a href="https://click.evil.top/r">www.paypal.com</a>`,
			kind: PhishingLinkTextMismatch, level: PhishingLevelDanger},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			signals := DetectPhishing(tc.fromName, tc.from, tc.html)
			signal := findSignal(signals, tc.kind)
			if signal == nil {
				t.Fatalf("no %s signal in %s", tc.kind, kindsOf(signals))
			}
			if signal.Level != tc.level {
				t.Fatalf("level = %s, want %s", signal.Level, tc.level)
			}
			if tc.brand != "" && signal.Brand != tc.brand {
				t.Fatalf("brand = %q, want %q", signal.Brand, tc.brand)
			}
			if tc.shown != "" && signal.Shown != tc.shown {
				t.Fatalf("shown = %q, want %q", signal.Shown, tc.shown)
			}
			if tc.actual != "" && signal.Actual != tc.actual {
				t.Fatalf("actual = %q, want %q", signal.Actual, tc.actual)
			}
		})
	}
}

// Ordinary mail must stay quiet: a warning on it teaches people to ignore warnings.
func TestDetectPhishingLeavesOrdinaryMailAlone(t *testing.T) {
	cases := []struct {
		name, fromName, from, html string
	}{
		{name: "PayPal itself", fromName: "PayPal", from: "service@paypal.com"},
		{name: "PayPal from a mail subdomain", fromName: "PayPal 安全中心", from: "service@mail.paypal.com"},
		{name: "Microsoft account team", fromName: "Microsoft account team", from: "account-security-noreply@accountprotection.microsoft.com"},
		{name: "Microsoft Chinese", fromName: "Microsoft 账户团队", from: "account-security-noreply@accountprotection.microsoft.com"},
		{name: "Apple", fromName: "Apple", from: "no_reply@email.apple.com"},
		{name: "Amazon Japan", fromName: "Amazon.co.jp", from: "shipment-tracking@amazon.co.jp"},
		{name: "Amazon UK under the country rule", fromName: "Amazon", from: "order@marketplace.amazon.co.uk"},
		{name: "Alipay", fromName: "支付宝", from: "service@mail.alipay.com"},
		{name: "a QQ Mail notice", fromName: "QQ邮箱团队", from: "10000@qq.com"},
		{name: "12306", fromName: "中国铁路12306", from: "12306@rails.com.cn"},
		{name: "China Merchants Bank card", fromName: "招商银行信用卡", from: "ccsvc@message.cmbchina.com"},
		{name: "a company whose name holds a brand word", fromName: "Apple Rubber Co", from: "sales@applerubber.com"},
		{name: "a person called Chase", fromName: "Chase", from: "user@gmail.com"},
		{name: "ups inside a word", fromName: "Startups Weekly", from: "hello@ups-news.com"},
		{name: "a newsletter about Microsoft Teams", fromName: "Microsoft Teams Weekly", from: "digest@example.com"},
		{name: "Hide My Email keeps the sender's name", fromName: "PayPal", from: "service_at_paypal_com_abc@privaterelay.appleid.com"},
		{name: "a Google Group relays a name", fromName: "PayPal via Payments Group", from: "payments@googlegroups.com"},
		{name: "a German umlaut domain", fromName: "Herr Müller", from: "info@müller.de"},
		{name: "a punycode umlaut domain", fromName: "Herr Müller", from: "info@xn--mller-kva.de"},
		{name: "a Japanese domain", fromName: "お知らせ", from: "info@日本語.jp"},
		{name: "a Russian domain", fromName: "Пример", from: "info@пример.рф"},
		{name: "PayPay is not a misspelt PayPal", fromName: "PayPay", from: "info@paypay.ne.jp"},
		{name: "GitHub's own app domain", fromName: "GitHub", from: "noreply@githubapp.com"},
		{name: "an emoji with joiners in the name", fromName: "Family 👨\u200d👩\u200d👧", from: "us@example.com"},
		{name: "the display name is the address itself", fromName: "alice@example.org", from: "alice@example.org"},
		{name: "a newsletter link through SendGrid", fromName: "Shop", from: "news@shop.example.com",
			html: `<a href="https://u123.ct.sendgrid.net/ls/click?x=1">www.partner-store.com</a>`},
		{name: "a link through the sender's own tracker", fromName: "Shop", from: "news@shop.example.com",
			html: `<a href="https://click.example.com/r?x=1">www.partner-store.com</a>`},
		{name: "link text that is the sender's own site", fromName: "Shop", from: "news@shop.example.com",
			html: `<a href="https://tracker.unknown.io/r">example.com</a>`},
		{name: "Safe Links to the site the text names", fromName: "IT", from: "it@corp.example",
			html: `<a href="https://nam12.safelinks.protection.outlook.com/?url=https%3A%2F%2Fwww.paypal.com%2F&amp;data=1">www.paypal.com</a>`},
		{name: "a brand's own short link", fromName: "Tech News", from: "news@blog.io",
			html: `<a href="https://youtu.be/abc">youtube.com/watch?v=abc</a> <a href="https://x.com/a">twitter.com/a</a>`},
		{name: "a file name is not a web address", fromName: "Dev", from: "dev@example.com",
			html: `<a href="https://github.com/a/b/blob/main/setup.py">setup.py</a>`},
		{name: "a sentence is not a web address", fromName: "Dev", from: "dev@example.com",
			html: `<a href="https://other.net/x">Visit www.example.org today</a>`},
		{name: "a private IP address", fromName: "Router", from: "router@home.example.com",
			html: `<a href="http://192.168.1.1/">Open settings</a>`},
		{name: "the same site under www", fromName: "Bank", from: "notice@icbc.com.cn",
			html: `<a href="https://mybank.icbc.com.cn/login">www.icbc.com.cn</a>`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if signals := DetectPhishing(tc.fromName, tc.from, tc.html); len(signals) > 0 {
				t.Fatalf("unexpected signals: %s %+v", kindsOf(signals), signals)
			}
		})
	}
}

func TestDetectPhishingOrdersDangerFirstAndCapsLinks(t *testing.T) {
	var body strings.Builder
	body.WriteString(`<a href="http://8.8.8.8/a">open</a>`)
	for _, host := range []string{"one.net", "two.net", "three.net", "four.net"} {
		body.WriteString(`<a href="https://` + host + `/x">www.example.org</a>`)
	}
	signals := DetectPhishing("PayPal", "x@evil.top", body.String())
	if len(signals) == 0 || signals[0].Level != PhishingLevelDanger {
		t.Fatalf("danger is not first: %s", kindsOf(signals))
	}
	links := 0
	for _, signal := range signals {
		if signal.Kind == PhishingLinkTextMismatch || signal.Kind == PhishingIPLink {
			links++
		}
	}
	if links > maxPhishingLinkSignals {
		t.Fatalf("%d link signals, want at most %d", links, maxPhishingLinkSignals)
	}
}

// The app decodes these keys (PhishingSignalDTO).
func TestPhishingSignalJSONKeys(t *testing.T) {
	data, err := json.Marshal(PhishingSignal{Kind: PhishingLinkTextMismatch, Level: PhishingLevelDanger, Brand: "PayPal",
		Shown: "paypal.com", Actual: "login-pp.xyz", Href: "https://login-pp.xyz/a"})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"kind"`, `"level"`, `"brand"`, `"shown"`, `"actual"`, `"href"`} {
		if !strings.Contains(string(data), key) {
			t.Fatalf("%s lacks %s", data, key)
		}
	}
}

// The last @ ends the mailbox name, and nothing in a link or an address takes longer than its size.
func TestPhishingAddressesAndTime(t *testing.T) {
	signals := DetectPhishing("PayPal", `"service@paypal.com"@evil.example.net`, "")
	if len(signals) == 0 {
		t.Error("a brand's address in quotes before another domain raised nothing")
	}
	var varied strings.Builder
	for i := range 100_000 {
		varied.WriteRune(rune(0x4e00 + i%20_000))
	}
	for name, body := range map[string]string{
		"long domain in a link's text": `<a href="https://a.example.test/">www.` + varied.String() + `.com</a>`,
		"text in many pieces":          `<a href="https://a.example.test/">` + strings.Repeat("word<b>x</b>", 20_000) + `</a>`,
	} {
		start := time.Now()
		DetectPhishing("Ann", "ann@example.test", body)
		if elapsed := time.Since(start); elapsed >= tooSlow {
			t.Errorf("%s took %v, want < %v", name, elapsed, tooSlow)
		}
	}
}
