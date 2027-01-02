package mail

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestDetectSignInLink(t *testing.T) {
	const link = "https://app.example.com/auth/magic?token=abc123&amp;next=%2F"
	const want = "https://app.example.com/auth/magic?token=abc123&next=%2F"
	cases := []struct {
		name, subject, text, html, want string
	}{
		{
			name:    "button text says sign in",
			subject: "Sign in to Example",
			html:    `<p>Hi</p><a href="` + link + `" style="x"><span>Sign in</span></a>`,
			want:    want,
		},
		{
			name:    "a generic button in a sign-in mail, and the same link repeated as text",
			subject: "Your login link",
			html:    `<a href="` + link + `">Continue →</a><p>Or paste: <a href="` + link + `">` + link + `</a></p>`,
			want:    want,
		},
		{
			name:    "Chinese verification",
			subject: "请验证您的邮箱地址",
			html:    `<a href="https://id.example.cn/verify?t=1">立即验证</a><a href="https://id.example.cn/help">帮助中心</a>`,
			want:    "https://id.example.cn/verify?t=1",
		},
		{
			name:    "a subject that is not about signing in offers nothing",
			subject: "Weekly digest",
			html:    `<a href="https://news.example.com/login">Log in</a>`,
		},
		{
			name:    "two different sign-in links are ambiguous",
			subject: "Confirm your email",
			html:    `<a href="https://a.example.com/confirm/1">Confirm email</a><a href="https://a.example.com/login">Log in</a>`,
		},
		{
			name:    "unsubscribe and settings links never count",
			subject: "Verify your account",
			html:    `<a href="https://a.example.com/u/unsubscribe">Click here</a><a href="https://a.example.com/preferences">Confirm</a>`,
		},
		{
			name:    "plain http, javascript and credentials are refused",
			subject: "Sign in",
			html:    `<a href="http://a.example.com/x">Sign in</a><a href="javascript:alert(1)">Sign in</a><a href="https://u:p@a.example.com/">Sign in</a>`,
		},
		{
			name:    "plain text body: the URL under a line that says what it is",
			subject: "Log in to Example",
			text:    "Hello,\nClick the link below to log in:\nhttps://app.example.com/l/xyz.\nThanks",
			want:    "https://app.example.com/l/xyz",
		},
		{
			name:    "plain text URL with nothing around it",
			subject: "Log in to Example",
			text:    "Our blog: https://blog.example.com/post\nSee you",
		},
		{
			name:    "an anchor with long text is a paragraph, not a button",
			subject: "Verify",
			html:    `<a href="https://a.example.com/v">` + strings.Repeat("verify ", 40) + `</a>`,
		},
	}
	// What ends something is never put forward as a way in, whether the subject, the button or the address says so.
	for _, one := range []struct{ subject, button, path string }{
		{"Confirm your account deletion", "Confirm", "/c/1"},
		{"Confirm your request", "Confirm deletion", "/c/1"},
		{"Verify your request", "Continue", "/account/confirm-deletion/1"},
		{"Account notice: verify", "Deactivate account", "/c/1"},
		{"Please confirm: you want to unsubscribe", "Confirm", "/c/1"},
		{"Confirm the cancellation of your order", "Confirm", "/c/1"},
		{"Confirm closing your account", "Confirm", "/c/1"},
		{"请确认注销账号", "确认", "/c/1"},
		{"请验证本次操作", "确认删除", "/c/1"},
		{"请确认退订", "确认", "/c/1"},
		{"確認：刪除帳號", "確認", "/c/1"},
		{"アカウント削除の確認", "確認する", "/c/1"},
		{"계정 삭제 확인", "확인", "/c/1"},
		{"Bestätigen Sie die Löschung Ihres Kontos", "Bestätigen", "/c/1"},
		{"Confirmez la suppression de votre compte", "Confirmer", "/c/1"},
		{"Confirma la eliminación de tu cuenta", "Confirmar", "/c/1"},
		{"Confirma o encerramento da conta", "Confirmar", "/c/1"},
	} {
		html := `<a href="https://a.example.com` + one.path + `">` + one.button + `</a>`
		if got := DetectSignInLink(one.subject, "", html); got != "" {
			t.Errorf("%q with %q offered %q", one.subject, one.button, got)
		}
		// It works for whoever has it all the same.
		if got := LinksToHide(one.subject, "", html); !slices.Equal(got, []string{"https://a.example.com" + one.path}) {
			t.Errorf("%q with %q: %q are to be hidden", one.subject, one.button, got)
		}
	}
	// Beside one that is offered, and for what is no confirmation at all.
	both := `<a href="https://a.example.com/in/1">Confirm it is you</a> <a href="https://a.example.com/c/1">Confirm deletion</a>`
	if offered, hidden := DetectSignInLink("Confirm your request", "", both), LinksToHide("Confirm your request", "", both); offered != "https://a.example.com/in/1" || !slices.Equal(hidden, []string{"https://a.example.com/c/1"}) {
		t.Errorf("offered %q, to be hidden %q", offered, hidden)
	}
	for _, one := range [][2]string{{"Your order was cancelled", "View order"}, {"Confirm your account", "Confirm"}, {"Please confirm", "Unsubscribe"}} {
		if got := LinksToHide(one[0], "", `<a href="https://a.example.com/c/1">`+one[1]+`</a>`); got != nil {
			t.Errorf("%q with %q: %q are to be hidden", one[0], one[1], got)
		}
	}
	for _, one := range []struct{ subject, button string }{
		{"Activate your account", "Activate"}, {"Confirm your email address", "Confirm"}, {"激活您的账号", "立即激活"},
		{"Undeliverable? Confirm your address", "Confirm address"}, {"【Example】登录确认", "确认登录"},
	} {
		if got := DetectSignInLink(one.subject, "", `<a href="https://a.example.com/c/1">`+one.button+`</a>`); got != "https://a.example.com/c/1" {
			t.Errorf("%q with %q offered %q", one.subject, one.button, got)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectSignInLink(tc.subject, tc.text, tc.html); got != tc.want {
				t.Fatalf("DetectSignInLink = %q, want %q", got, tc.want)
			}
		})
	}
}

// Such mail has a way back beside the way on. Two links that differ are a reason to offer neither, and none to hide neither.
func TestEveryLinkThatEndsSomethingIsHidden(t *testing.T) {
	const confirm, cancel, counted = "https://example.com/account/confirm-deletion/8f3kQ2Lm9x", "https://example.com/r/7Hq2Zp4LkX", "https://click.example.com/8Kd2"
	const inText = "Confirm deletion: " + confirm + "\n\nChanged your mind? Cancel the request: " + cancel + "\n"
	button := func(link, words string) string { return `<p><a href="` + link + `">` + words + `</a></p>` }
	for _, tc := range []struct {
		name, subject, text, html string
		want                      []string
	}{
		{"one", "Confirm your account deletion", "Confirm deletion: " + confirm, "", []string{confirm}},
		{"html", "Confirm your account deletion", "", button(confirm, "Confirm deletion") + button(cancel, "Cancel this request") + button(confirm, "Confirm"), []string{confirm, cancel}},
		{"plain text", "Confirm your account deletion", inText, "", []string{confirm, cancel}},
		{"chinese", "请确认注销账号", "", button(confirm, "确认注销") + button(cancel, "撤销申请"), []string{confirm, cancel}},
		{"chinese plain text", "请确认注销账号", "确认注销：" + confirm + "\n\n撤销申请：" + cancel, "", []string{confirm, cancel}},
		// The text is what goes out where there is one, and its addresses may be others than the page's, which counts its clicks.
		{"both parts", "Confirm your account deletion", inText, button(counted, "Confirm deletion"), []string{counted, confirm, cancel}},
	} {
		if got := LinksToHide(tc.subject, tc.text, tc.html); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q are to be hidden, want %q", tc.name, got, tc.want)
		}
		if got := DetectSignInLink(tc.subject, tc.text, tc.html); got != "" {
			t.Errorf("%s: offered %q", tc.name, got)
		}
	}
	var many strings.Builder
	for i := range 100 {
		many.WriteString(button(fmt.Sprintf("https://example.com/c/%d", i), "Confirm deletion"))
	}
	if got := LinksToHide("Confirm your account deletion", "", many.String()); len(got) != maxLinksToHide {
		t.Errorf("%d links are to be hidden", len(got))
	}
}

// A sign-in link that is not offered signs in all the same: one of two, and the text's own where the button counts its clicks.
func TestASignInLinkThatIsNotOfferedIsHidden(t *testing.T) {
	const direct, counted, other = "https://example.com/login/8f3kQ2Lm9xTz", "https://click.example.com/8Kd2", "https://example.com/v/7Hq2Zp4LkX"
	button := func(link, words string) string { return `<p><a href="` + link + `">` + words + `</a></p>` }
	for _, tc := range []struct {
		name, subject, text, html, offered string
		want                               []string
	}{
		{"the text has another address", "Sign in to Example", "Sign in: " + direct, button(counted, "Sign in"), counted, []string{direct}},
		{"two in the page", "Sign in to Example", "", button(direct, "Sign in") + button(other, "Verify your account"), "", []string{direct, other}},
		{"two in the text", "请登录 Example", "登录：" + direct + "\n\n验证邮箱：" + other, "", "", []string{direct, other}},
		{"beside one that ends something", "Confirm your request", "", button(direct, "Sign in") + button(other, "Confirm") + button(counted, "Confirm deletion"), "", []string{counted, direct, other}},
		{"the same in both parts", "Sign in to Example", "Sign in: " + direct, button(direct, "Sign in"), direct, nil},
		{"help and settings", "Sign in to Example", "Get help: https://example.com/help", button(direct, "Sign in") + button("https://example.com/preferences", "Confirm"), direct, nil},
	} {
		if got := DetectSignInLink(tc.subject, tc.text, tc.html); got != tc.offered {
			t.Errorf("%s: offered %q, want %q", tc.name, got, tc.offered)
		}
		if got := LinksToHide(tc.subject, tc.text, tc.html); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q are to be hidden, want %q", tc.name, got, tc.want)
		}
	}
	var many strings.Builder
	for i := range 100 {
		many.WriteString(button(fmt.Sprintf("https://example.com/in/%d", i), "Sign in"))
	}
	if got := LinksToHide("Sign in to Example", "", many.String()); len(got) != maxLinksToHide {
		t.Errorf("%d links are to be hidden", len(got))
	}
}

// What goes out is the text, however it is laid out. A page that merely stands in such a mail stays: an AI tool cannot name or
// open what it does not see.
func TestALinkInTheTextIsHiddenHoweverItIsLaidOut(t *testing.T) {
	const direct, other, lower = "https://example.com/login/8f3kQ2Lm9xTz", "https://example.com/v/7Hq2Zp4LkX", "https://example.com/l/xkqjhzpw"
	const reset = "https://app.example.com/reset-password/V1StGXR8_Z5jdHi6B-myT"
	const counted = `<p><a href="https://click.example.com/8Kd2">Sign in</a></p>`
	for _, tc := range []struct {
		name, subject, text, html string
		want                      []string
	}{
		{"below an empty line, beside a page", "Sign in to Example", "Hi,\n\nUse the link below to sign in to Example:\n\n" + direct + "\n\nIt works once.", counted, []string{direct}},
		{"below an empty line", "Sign in to Example", "Use the link below to sign in to Example:\r\n \r\n" + lower + "\r\n", "", []string{lower}},
		{"two of them", "Sign in to Example", "Sign in:\n\n" + lower + "\n\nVerify your address:\n\n" + other, "", []string{lower, other}},
		{"above its words", "Sign in to Example", lower + "\n\nThis link is good for ten minutes and lets you\nsign in to Example.", "", []string{lower}},
		{"in a long sentence", "请登录 Example", strings.Repeat("为了保护您的账号安全，", 8) + "请在十分钟内点击链接登录：" + lower, "", []string{lower}},
		{"beside help", "Sign in to Example", "Sign in: " + lower + " (need help? write to us)", "", []string{lower}},
		{"a sentence over two lines", "Sign in to Example", "Use this link within ten minutes to sign in to your\naccount:\n\n" + lower, "", []string{lower}},
		{"a token and no words", "Sign in to Example", "Here you go:\n\n" + other, "", []string{other}},
		{"one that ends something", "Confirm your request", "Close your account here:\n\n" + lower, "", []string{lower}},
		{"as the text has it", "Sign in to Example", "Paste this:\n\n" + other + "?a=1&amp;b=2.", "", []string{other + "?a=1&amp;b=2"}},
		{"the words before the tokens", "Sign in to Example", strings.Repeat(other+"1\n"+other+"2\n"+other+"3\n"+other+"4\n", 2) + "Hello\n\nSign in:\n\n" + lower, "", []string{lower, other + "1", other + "2", other + "3", other + "4"}},
		{"an order", "Order confirmation", "Thank you for your order.\n\nTrack your package:\nhttps://example.com/track/12345678\n\nQuestions? https://example.com/help", "", nil},
		{"an issue", "[o/r] Login page is broken (#12)", "The login page is broken.\n\n-- \nReply to this email directly or view it on GitHub:\nhttps://github.com/o/r/issues/12#issuecomment-2563411112\nYou are receiving this because you commented.", "", nil},
		// A subject that says something else, or that a password is to be set, which is no reason to offer the link.
		{"a new password", "Reset your password", "Hi,\n\nChoose a new one here:\n" + reset + "\n\nIt works for an hour.", "", []string{reset}},
		{"a new password, said by the subject alone", "Reset your password", "Choose a new one here:\n" + other, "", []string{other}},
		{"a new password in chinese", "【示例网】重置密码", "请在 30 分钟内打开下面的链接：\n" + reset, "", []string{reset}},
		{"a new password in a page on one line", "Your Example account", "Forgot your password? Set a new one here:" + other + " It works for an hour.", "", []string{other}},
		{"a new account", "Welcome to Example", "Please confirm your email address:\n\n" + other + "\n\nThe Example team", "", []string{other}},
		{"a new account in chinese", "欢迎加入示例网", "点击下面的链接激活账号：\n" + other, "", []string{other}},
		{"another subject and a token", "Weekly digest", "Sign in:\n\n" + direct, "", []string{direct}},
		{"another subject and a page", "Weekly digest", "Sign in:\n\nhttps://example.com/login", "", nil},
		{"another subject and other words", "Weekly digest", "Read on:\n\n" + other + "\n\nUnsubscribe: https://example.com/u/8f3kQ2Lm", "", nil},
		{"the foot of a newsletter", "Weekly digest", "You confirmed this address in March.\nUnsubscribe: https://example.com/unsubscribe/8f3kQ2Lm", "", nil},
	} {
		if got := LinksToHide(tc.subject, tc.text, tc.html); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q are to be hidden, want %q", tc.name, got, tc.want)
		}
		if got := DetectSignInLink(tc.subject, tc.text, tc.html); got != "" && !signInSubject.MatchString(tc.subject) {
			t.Errorf("%s: offered %q", tc.name, got)
		}
	}
}

// Each of its links once had a copy of the line it stands on: a mail of 50 KB on one line took a gigabyte.
func TestALineFullOfLinksIsReadWithoutACopyForEach(t *testing.T) {
	text := strings.Repeat("https://example.com/a ", 2_000)
	for name, text := range map[string]string{"on it": text, "below it": strings.Repeat("words ", 8_000) + "\n" + text} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		DetectSignInLink("Sign in to Example", text, "")
		LinksToHide("Sign in to Example", text, "")
		LinksToHide("Weekly digest", text, "")
		runtime.ReadMemStats(&after)
		if used := (after.TotalAlloc - before.TotalAlloc) >> 20; used > 100 {
			t.Errorf("%s: %d MB for %d KB of text", name, used, len(text)>>10)
		}
	}
}

func TestDetectPasswordLink(t *testing.T) {
	const link = "https://id.example.com/reset?t=Ab1"
	button := func(words string) string { return `<p>Hi</p><a href="` + link + `">` + words + `</a>` }
	for _, one := range []struct{ subject, text, html, want string }{
		{"Reset your password", "", button("Reset password"), link},
		{"Forgot your password?", "", button("Choose a new password"), link},
		{"Password reset request", "", button("Continue"), link},
		{"Set a new password for Example", "", button("Confirm"), link},
		{"重置密码", "", button("重置密码"), link},
		{"【示例】找回密码", "", button("立即设置"), ""}, // the button says nothing of it
		{"【示例】找回密码", "", button("设置新密码"), link},
		{"請重設您的密碼", "", button("重設密碼"), link},
		{"パスワードの再設定", "", button("パスワードを再設定する"), link},
		{"비밀번호 재설정", "", button("비밀번호 재설정"), link},
		{"Passwort zurücksetzen", "", button("Neues Passwort festlegen"), link},
		{"Réinitialisation de votre mot de passe", "", button("Réinitialiser le mot de passe"), link},
		{"Restablece tu contraseña", "", button("Restablecer contraseña"), link},
		{"Redefina sua senha", "", button("Redefinir senha"), link},
		{"Reset your password", "Use this link to reset your password:\n" + link, "", link},
		// It tells of a change, which nobody asked for.
		{"Your password was reset", "", button("Reset password"), ""},
		{"Your password has been changed", "", button("Reset password"), ""},
		{"您的密码已重置", "", button("重置密码"), ""},
		// It is about something else.
		{"Sign in to Example", "", button("Reset password"), ""},
		{"Your weekly digest", "", button("Reset password"), ""},
		{"Reset your router", "", button("Reset"), ""},
		{"Cancel your password reset", "", button("Reset password"), ""},
		// Two links, one that takes it back, and an address that is not safe.
		{"Reset your password", "", button("Reset password") + `<a href="https://id.example.com/other">New password</a>`, ""},
		{"Reset your password", "", button("Reset password") + `<a href="https://id.example.com/cancel">Cancel this request</a>`, link},
		{"Reset your password", "", button("Reset password") + `<a href="https://example.com/help">Help with your password</a>`, link},
		{"Reset your password", "", `<a href="http://id.example.com/reset">Reset password</a>`, ""},
	} {
		if got := DetectPasswordLink(one.subject, one.text, one.html); got != one.want {
			t.Errorf("%s: %q, want %q", one.subject, got, one.want)
		}
	}
	// It is offered to the person alone: out of what leaves the device it is taken all the same.
	text := "Use this link to reset your password:\n" + link
	if hidden := LinksToHide("Reset your password", text, ""); !slices.Contains(hidden, link) {
		t.Errorf("%v", hidden)
	}
	if DetectSignInLink("Reset your password", text, button("Reset password")) != "" {
		t.Error("it is no link to sign in with")
	}
}
