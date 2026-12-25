package mail

import (
	"strings"
	"testing"
	"time"
)

// TestSanitizeHTMLButtonsThatAreNoLinks: a form is never sent from the reader, so a button in one is a link where
// pressing it opens an address, and only its words where it would send something.
func TestSanitizeHTMLButtonsThatAreNoLinks(t *testing.T) {
	const look = `background:#C74634;color:#fff;padding:12px 24px`
	for _, tc := range []struct{ name, input, want string }{
		{
			"button in a GET form, a field after it",
			`<form action="https://signup.example.test/verify?old=1#top"><input type="hidden" name="t" value="a b&amp;c"><button style="` + look + `">Verify</button><input type="hidden" name="u" value="2"></form>`,
			`<a href="https://signup.example.test/verify?t=a+b%26c&amp;u=2" style="display: inline-block; color: #000; text-decoration: none; background: #C74634; color: #fff; padding: 12px 24px" rel="nofollow noreferrer">Verify</a>`,
		},
		{
			"submit input in a GET form, with its own answer",
			`<form method="GET" action="https://signup.example.test/rsvp"><input type="hidden" name="id" value="7"><input type="submit" name="answer" value="Yes"></form>`,
			`<a href="https://signup.example.test/rsvp?id=7&amp;answer=Yes" style="display: inline-block" rel="nofollow noreferrer">Yes</a>`,
		},
		{
			"submit input in a POST form",
			`<form method="post" action="https://signup.example.test/verify"><input type="hidden" name="t" value="1"><input type="submit" value="Verify" style="` + look + `"></form>`,
			`<span>Verify</span>`,
		},
		{
			"button in a POST form",
			`<form method="post" action="https://signup.example.test/verify"><button style="` + look + `">Verify</button></form>`,
			`Verify`,
		},
		{
			"button in a link",
			`<a href="https://signup.example.test/verify"><button style="` + look + `">Verify</button></a>`,
			`<a href="https://signup.example.test/verify" rel="nofollow noreferrer"><span style="display: inline-block; color: #000; text-decoration: none; background: #C74634; color: #fff; padding: 12px 24px">Verify</span></a>`,
		},
		{
			"input in a link",
			`<a href="https://signup.example.test/verify"><input type="button" value="Verify &lt;b&gt;" style="` + look + `"></a>`,
			`<a href="https://signup.example.test/verify" rel="nofollow noreferrer"><span style="display: inline-block; color: #000; text-decoration: none; background: #C74634; color: #fff; padding: 12px 24px">Verify &lt;b&gt;</span></a>`,
		},
		{
			"button round a link",
			`<button style="` + look + `"><a href="https://signup.example.test/verify" style="color:#fff">Verify</a></button>`,
			`<span style="display: inline-block; color: #000; text-decoration: none; background: #C74634; color: #fff; padding: 12px 24px"><a href="https://signup.example.test/verify" style="color: #fff" rel="nofollow noreferrer">Verify</a></span>`,
		},
		{
			"Outlook's button without its comment",
			`<v:roundrect href="https://signup.example.test/verify" style="height:40px;width:200px" fillcolor="#C74634 [3204]"><w:anchorlock/><center style="color:#ffffff">Verify</center></v:roundrect>`,
			`<a href="https://signup.example.test/verify" style="display: inline-block; padding: 10px 24px; text-decoration: none; background-color: #C74634" rel="nofollow noreferrer"><center style="color: #ffffff">Verify</center></a>`,
		},
		{
			"a cell ends the button nobody closed",
			`<form action="https://signup.example.test/"><table><tr><td><button>Go</td><td>Other</td></tr></table></form>`,
			`<table><tr><td><a href="https://signup.example.test/" style="display: inline-block" rel="nofollow noreferrer">Go</a></td><td>Other</td></tr></table>`,
		},
		{
			"the next cell ends it too",
			`<form action="https://signup.example.test/"><table><tr><td><button>Go<td>Other</table></form>`,
			`<table><tr><td><a href="https://signup.example.test/" style="display: inline-block" rel="nofollow noreferrer">Go</a><td>Other</table>`,
		},
		{
			"button in a link that goes on after its paragraph",
			`<p><a href="https://signup.example.test/verify"><div><button style="color:#111">Verify</button></div></a>`,
			`<p><a href="https://signup.example.test/verify" rel="nofollow noreferrer"><div><span style="display: inline-block; color: #111">Verify</span></div></a>`,
		},
		{
			"the words of a button that is gone, painted for its colour",
			`<form method="post" action="https://signup.example.test/verify"><button style="` + look + `"><b style="color:#fff">Verify</b> <font color="#ffffff">now</font></button></form><b style="color:#111">or call</b>`,
			`<b>Verify</b> <font>now</font><b style="color: #111">or call</b>`,
		},
		{
			"a form that leads nowhere on its own",
			`<form action="/verify"><button>Verify</button></form><form action="javascript:alert(1)"><input type="submit" value="Go"></form>`,
			`Verify<span>Go</span>`,
		},
		{
			"a button with an address of its own",
			`<form action="https://signup.example.test/yes"><button formaction="https://signup.example.test/no" name="a" value="1">No</button></form>`,
			`<a href="https://signup.example.test/no?a=1" style="display: inline-block" rel="nofollow noreferrer">No</a>`,
		},
		{
			"buttons that send in a way of their own, or another form",
			`<form action="https://signup.example.test/"><button formmethod="post">Send</button><input type="submit" form="b" value="Other"><button formaction="javascript:alert(1)">Run</button></form>`,
			`Send<span>Other</span>Run`,
		},
		{
			"a form in a form, which a browser passes over",
			`<form action="https://signup.example.test/a"><form action="https://signup.example.test/b"><input type="hidden" name="t" value="1"><button>Go</button></form><form action="https://signup.example.test/c"><button>On</button></form>`,
			`<a href="https://signup.example.test/a?t=1" style="display: inline-block" rel="nofollow noreferrer">Go</a><a href="https://signup.example.test/c" style="display: inline-block" rel="nofollow noreferrer">On</a>`,
		},
		{
			"fields to fill in",
			`<form action="https://signup.example.test/"><input name="q" value="secret"><input type="checkbox" name="c"><button type="reset">Clear</button></form>`,
			`Clear`,
		},
	} {
		got := sanitizeHTML(tc.input)
		if got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
		for _, tag := range []string{"<form", "<input", "<button", "<v:"} {
			if strings.Contains(got, tag) {
				t.Errorf("%s: %s survived: %s", tc.name, tag, got)
			}
		}
	}
}

// TestSanitizeHTMLLeavesTheRestAlone: the repair rewrites tags, never the text between them or a structure it does not
// know, however the mail was cut.
func TestSanitizeHTMLLeavesTheRestAlone(t *testing.T) {
	for input, want := range map[string]string{
		`a &lt; b <3 &nbsp;&copy; <b>c</b>`:                "a &lt; b &lt;3 \u00a0© <b>c</b>",
		`<table><tr><td></div>x</td></tr></table>`:         `<table><tr><td></div>x</td></tr></table>`,
		`<pre class="a">  two  spaces </pre>`:              `<pre class="a">  two  spaces </pre>`,
		`<p>x</p><a href="https://a.example.test`:          `<p>x</p>`,
		`<p style="color:red">x</p`:                        `<p style="color: red">x`,
		`<!--[if mso]><button>x</button><![endif]-->y`:     `y`,
		`<![if !mso]><p>y</p><![endif]>`:                   `<p>y</p>`,
		`<script>"<button>"</script><p>y</p>`:              `<p>y</p>`,
		`<a name="top"><p>x <a href="cid:a">y</a> z</p>`:   `<p>x <a href="cid:a" rel="nofollow noreferrer">y</a> z</p>`,
		`<div style="display:none;max-height:0">pre</div>`: `<div style="display: none; max-height: 0">pre</div>`,
	} {
		if got := sanitizeHTML(input); got != want {
			t.Errorf("sanitizeHTML(%s)\n got %s\nwant %s", input, got, want)
		}
	}
}

// TestSanitizeHTMLStaysFastOnHostileStyles: cleaning runs while the account's connection is held, and the library
// behind it tries every way to cut a shorthand into parts. Ten words after "background:" took it two minutes.
func TestSanitizeHTMLStaysFastOnHostileStyles(t *testing.T) {
	const size = 200 << 10
	fill := func(text string) string { return strings.Repeat(text, size/len(text)+1) }
	for name, input := range map[string]string{
		"font":                 `<p style="font:` + strings.Repeat("normal ", 40) + `!!">x</p>`,
		"background":           `<p style="background:` + strings.Repeat("initial ", 40) + `!!">x</p>`,
		"border":               `<p style="border:` + strings.Repeat("1px ", 40) + `!!">x</p>`,
		"text-decoration":      `<p style="text-decoration:` + strings.Repeat("none ", 60) + `!!">x</p>`,
		"margin":               `<p style="margin:` + fill("1px ") + `!!">x</p>`,
		"many such styles":     fill(`<p style="font:` + strings.Repeat("normal ", 40) + `!!">x</p>`),
		"a long value":         `<p style="color:` + fill("a ") + `">x</p>`,
		"escapes":              `<p style="font-family:'` + fill(`\41`) + `'">x</p>`,
		"open url":             `<p style="background:` + fill("url(") + `">x</p>`,
		"open parentheses":     `<p style="background:` + fill("(") + `">x</p>`,
		"semicolons":           `<p style="` + fill(";") + `">x</p>`,
		"comments":             `<p style="` + fill("/*") + `">x</p>`,
		"variables":            `<p style="--a:var(--b)var(--b)var(--b);--b:var(--c)var(--c)var(--c);--c:var(--d,)var(--d,)var(--d,);` + fill("color:var(--a);") + `">x</p>`,
		"nested variables":     `<p style="color:` + fill("var(--a,") + `">x</p>`,
		"unknown variables":    `<p style="` + strings.Repeat("--a:1;", 200_000) + strings.Repeat("color:var(--b,red);", 60_000) + `">x</p>`,
		"picture in variables": `<style>:root{--a:url(data:` + strings.Repeat("a", 2<<20) + `)}</style>` + strings.Repeat(`<b style="color:var(--a)">`, maxVariableUses),
		"stray end tags":       `<div><table><tr><td>` + fill("<b>") + fill("</div>"),
		"nested buttons":       `<form action="https://a.example.test/">` + fill("<button>") + `</form>`,
		"fields and buttons":   `<form action="https://a.example.test/">` + fill(`<input type="hidden" name="a" value="b">`) + fill(`<input type="submit" value="Go">`) + `</form>`,
		"links never closed":   fill(`<a href="https://a.example.test/">x`),
		"backgrounds in cells": fill(`<td background="https://a.example.test/x.png" bgcolor="red" style="background:url(b) no-repeat">x`),
	} {
		start := time.Now()
		got := sanitizeHTML(input)
		if elapsed := time.Since(start); elapsed >= tooSlow {
			t.Errorf("%s: %d bytes took %v, want < %v", name, len(input), elapsed, tooSlow)
		}
		if len(got) > 3*len(input)+maxFormLinkBytes*2 {
			t.Errorf("%s: %d bytes became %d", name, len(input), len(got))
		}
	}
}

// TestAllowStyleValueJudgesWhatABrowserReads: the check has to hold by itself, whatever the repair before it lets by.
// What it accepts is written between other declarations, so nothing may be left open in it.
func TestAllowStyleValueJudgesWhatABrowserReads(t *testing.T) {
	for _, tc := range []struct{ property, value string }{
		{"background", "url('https://tracker.example/x.gif'"}, {"background", "url(https://tracker.example/x.gif"},
		{"background", "image-set('https://tracker.example/x.gif' 1x)"}, {"background", "url(cid:a), image-set('https://tracker.example/x.gif' 1x)"},
		{"background", "//tracker.example/x.gif"}, {"background", "rgb(1,2,3"}, {"background", "red)"}, {"background", "(red)"}, {"background", "url()"},
		{"background", "url(data:image/svg+xml;base64,aaaa)"}, {"background", "url(javascript:alert(1))"}, {"background", "red /* x */"}, {"background", `red\9`},
		{"color", "url(https://tracker.example/x.gif)"}, {"color", "transparent"}, {"color", "expression(alert(1))"}, {"color", "var(--x)"}, {"color", ""},
		{"border", "1px solid url(cid:a)"}, {"opacity", "0 url(https://tracker.example/x.gif)"}, {"opacity", "0(1.0"}, {"width", "calc(100% - 1px)"},
		{"margin", "1px 1px 1px 1px 1px"}, {"width", "min(96px, max(24px, 40vw - 140px))"}, {"padding-left", "min(96px, url(https://tracker.example/x.gif))"}, {"padding-left", "min(96px, 6vw)"}, {"font", "12px url(a)"}, {"color", strings.Repeat("a", 2000)},
	} {
		if allowStyleValue(tc.property, tc.value, styleHandlers[tc.property]) {
			t.Errorf("%s: %s was accepted", tc.property, tc.value)
		}
	}
	for _, tc := range []struct{ property, value string }{
		{"background", "url('https://img.example/x.png') no-repeat center / cover #fff"}, {"background", "url(cid:a), linear-gradient(to right, rgb(0 0 0 / .5), #111 40%)"},
		{"background-image", "none"}, {"background", "transparent"}, {"color", "windowtext"}, {"color", "hsl(210deg 50% 40%)"}, {"border-top", "solid #e1e1e1 1.0pt"},
		{"text-decoration", "underline dotted #fff"}, {"font", "italic bold 14px/1.5 'helvetica neue', arial, sans-serif"}, {"font-family", "'pingfang sc', arial"},
		{"margin", "0 auto 1.5em -4px"}, {"padding-left", "min(96px, max(24px, 40vw - 140px))"}, {"padding", "3.0pt 0in 0in 0in"}, {"opacity", "0.5"},
	} {
		if !allowStyleValue(tc.property, tc.value, styleHandlers[tc.property]) {
			t.Errorf("%s: %s was refused", tc.property, tc.value)
		}
	}
}
