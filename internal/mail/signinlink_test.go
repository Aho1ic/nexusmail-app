package mail

import (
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
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectSignInLink(tc.subject, tc.text, tc.html); got != tc.want {
				t.Fatalf("DetectSignInLink = %q, want %q", got, tc.want)
			}
		})
	}
}
