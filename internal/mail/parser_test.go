package mail

import (
	"net/mail"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestParseCharsetMultipartAndSanitizeHTML(t *testing.T) {
	raw := strings.Join([]string{
		"From: =?UTF-8?B?5rWL6K+V?= <sender@example.com>",
		"To: receiver@example.com",
		"Subject: =?GB2312?B?1eLKx9bQ?=",
		"Message-ID: <fixture@example.com>",
		"MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="nexus"`,
		"",
		"--nexus",
		`Content-Type: text/plain; charset="utf-8"`,
		"",
		"你好，NexusMail",
		"--nexus",
		`Content-Type: text/html; charset="utf-8"`,
		"",
		`<p onclick="alert(1)">正文<script>alert(1)</script><img src="https://tracker.example/pixel"><img src="cid:logo"></p>`,
		"--nexus--",
		"",
	}, "\r\n")
	parsed, err := Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Subject != "这是中" {
		t.Fatalf("subject = %q", parsed.Subject)
	}
	if parsed.Text != "你好，NexusMail" || parsed.Snippet != parsed.Text {
		t.Fatalf("unexpected text/snippet: %#v", parsed)
	}
	if strings.Contains(parsed.HTML, "script") || strings.Contains(parsed.HTML, "onclick") {
		t.Fatalf("unsafe HTML survived: %s", parsed.HTML)
	}
	if strings.Contains(parsed.HTML, `<img src="https://tracker.example`) || !strings.Contains(parsed.HTML, "data-nexusmail-remote-src") {
		t.Fatalf("remote image was not blocked: %s", parsed.HTML)
	}
	if !strings.Contains(parsed.HTML, "cid:logo") {
		t.Fatalf("CID image was removed: %s", parsed.HTML)
	}
}

func TestComposeDoesNotExposeBCCHeader(t *testing.T) {
	message, err := Compose(Outgoing{
		MessageID: "<out@example.com>",
		From:      mail.Address{Address: "sender@example.com"},
		To:        []mail.Address{{Address: "to@example.com"}},
		BCC:       []mail.Address{{Address: "hidden@example.com"}},
		Subject:   "主题",
		BodyText:  "正文",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(message)), "bcc:") || strings.Contains(string(message), "hidden@example.com") {
		t.Fatal("BCC leaked into MIME headers")
	}
}

// TestSanitizeHTMLNarrowsDataURIs covers the scheme allowlist. Inline images arrive
// as data URIs so the scheme cannot simply be dropped, but allowing it outright also
// allowed data:text/html on a link — script execution the rest of the policy does
// not cover.
func TestSanitizeHTMLNarrowsDataURIs(t *testing.T) {
	const pngPixel = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAAAAAA6fptVAAAACklEQVQI12NgAAAAAgAB4iG8MwAAAABJRU5ErkJggg=="

	inline := sanitizeHTML(`<p><img src="` + pngPixel + `"></p>`)
	if !strings.Contains(inline, "data:image/png;base64,") {
		t.Fatalf("inline image was stripped: %s", inline)
	}

	for _, payload := range []string{
		`<a href="data:text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==">click</a>`,
		`<a href="data:text/html,<script>alert(1)</script>">click</a>`,
		`<img src="data:text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==">`,
		`<img src="data:image/svg+xml;base64,PHN2ZyB4bWxucz0iaHR0cDovL3d3dy53My5vcmcvMjAwMC9zdmciPjxzY3JpcHQ+YWxlcnQoMSk8L3NjcmlwdD48L3N2Zz4=">`,
		`<a href="javascript:alert(1)">click</a>`,
	} {
		got := sanitizeHTML(payload)
		if strings.Contains(got, "data:text/html") || strings.Contains(got, "svg+xml") || strings.Contains(got, "javascript:") {
			t.Errorf("sanitizeHTML(%q) kept an unsafe URL: %s", payload, got)
		}
	}
}

// TestSanitizeHTMLAcceptsDataURICasing pins the halves of a data URI that RFC 2397
// and RFC 2045 define as case-insensitive: the media type and the base64 token. A
// sender that capitalises either is writing a valid inline image, and matching it
// case-sensitively drops the image from the message body.
func TestSanitizeHTMLAcceptsDataURICasing(t *testing.T) {
	const payload = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAAAAAA6fptVAAAACklEQVQI12NgAAAAAgAB4iG8MwAAAABJRU5ErkJggg=="

	for _, prefix := range []string{
		"data:IMAGE/PNG;BASE64,",
		"data:Image/Png;Base64,",
		"data:image/JPEG;base64,",
	} {
		got := sanitizeHTML(`<p><img src="` + prefix + payload + `"></p>`)
		if !strings.Contains(got, prefix) {
			t.Errorf("inline image with prefix %q was stripped: %s", prefix, got)
		}
	}

	// Casing must not become a way past the allowlist: the reason svg+xml is refused
	// is that SVG carries script, and that is true in any capitalisation.
	for _, unsafe := range []string{
		`<img src="data:IMAGE/SVG+XML;BASE64,PHN2Zz48L3N2Zz4=">`,
		`<a href="data:TEXT/HTML;BASE64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==">click</a>`,
	} {
		got := sanitizeHTML(unsafe)
		if strings.Contains(strings.ToLower(got), "svg+xml") || strings.Contains(strings.ToLower(got), "text/html") {
			t.Errorf("sanitizeHTML(%q) kept an unsafe URL: %s", unsafe, got)
		}
	}
}

// TestSanitizeHTMLKeepsCIDReferences protects the other half: a stripped cid: URL
// turns every embedded image in normal mail into a broken one.
func TestSanitizeHTMLKeepsCIDReferences(t *testing.T) {
	got := sanitizeHTML(`<p><img src="cid:logo@example.com"></p>`)
	if !strings.Contains(got, "cid:logo@example.com") {
		t.Fatalf("cid reference was stripped: %s", got)
	}
	// A background that is a part of the message is no request either, and stays where it is.
	for _, background := range []string{`style="background: #fff url(cid:bg@example.com) no-repeat"`, `background="cid:bg@example.com"`} {
		if got := sanitizeHTML(`<table ` + background + `><tr><td>x</td></tr></table>`); !strings.Contains(got, "url(") || !strings.Contains(got, "cid:bg@example.com") {
			t.Errorf("cid background %s was stripped: %s", background, got)
		}
	}
}

// TestSanitizeHTMLDefersRemoteImages records the privacy behaviour: the URL is kept
// for an explicit opt-in, but the initial render must not fetch it, because that
// fetch reports the reader's address and open time to the sender.
func TestSanitizeHTMLDefersRemoteImages(t *testing.T) {
	got := sanitizeHTML(`<p><img src="https://tracker.example/open.gif?id=42"></p>`)
	// The check is on the src attribute specifically: the URL stays in the output under
	// the deferred attribute name, so searching for the host alone proves nothing.
	if strings.Contains(got, `<img src=`) {
		t.Fatalf("remote image is still loaded on render: %s", got)
	}
	if !strings.Contains(got, "data-nexusmail-remote-src") {
		t.Fatalf("remote URL was discarded instead of deferred: %s", got)
	}
}

// TestSanitizeHTMLDefersRemoteImagesInBrowserSpellings pins the check to the
// browser's URL parser rather than to the common spelling. Under the WHATWG URL
// standard a backslash is a slash in an http(s) URL, and "http:host/x" resolves to
// http://host/x against a base of any other scheme — so these fetched a tracker on
// render while the prefix check saw a relative path. The relative paths at the end
// must stay live: bluemonday has already escaped their backslashes, and a browser
// does not read %5C as a slash.
func TestSanitizeHTMLDefersRemoteImagesInBrowserSpellings(t *testing.T) {
	for _, src := range []string{
		`http:tracker.example/open.gif?u=1`,
		`HTTPS:tracker.example/open.gif`,
		`https:\\tracker.example/open.gif`,
		`https:/\tracker.example/open.gif`,
		`http:\/tracker.example/open.gif`,
		` //tracker.example/open.gif`,
	} {
		got := sanitizeHTML(`<p><img src="` + src + `"></p>`)
		if strings.Contains(got, `<img src=`) || !strings.Contains(got, "data-nexusmail-remote-src") {
			t.Errorf("src %q is loaded on render instead of deferred: %s", src, got)
		}
		style := sanitizeHTML(`<div style="background-image:url('` + src + `')">x</div>`)
		if strings.Contains(style, "url(") || !strings.Contains(style, "data-nexusmail-remote-style-bg") {
			t.Errorf("background %q is loaded on render instead of deferred: %s", src, style)
		}
	}
	for _, src := range []string{`/\tracker.example/x.gif`, `\\tracker.example/x.gif`, `images/logo.png`} {
		got := sanitizeHTML(`<p><img src="` + src + `"></p>`)
		if !strings.Contains(got, `<img src=`) {
			t.Errorf("relative src %q was deferred as remote: %s", src, got)
		}
	}
}

// TestSanitizeHTMLKeepsTableLayout covers the presentation half of the policy. Mail
// is laid out with nested tables plus inline style, and stripping both left every
// such message as unstyled rows with no padding, spacing or colour — which read on
// screen as a garbled table rather than as a plain one.
func TestSanitizeHTMLKeepsTableLayout(t *testing.T) {
	got := sanitizeHTML(`<table width="600" border="1" cellpadding="8" cellspacing="0" bgcolor="#f5f5f5" style="border-collapse:collapse;width:600px">` +
		`<tr><th style="padding:8px;text-align:left;background-color:#eee">项目</th></tr>` +
		`<tr><td align="center" bgcolor="#ffffff" style="padding:20px;font-size:14px;color:#333">阿里云服务器续费</td></tr></table>`)
	for _, want := range []string{
		`width="600"`, `border="1"`, `cellpadding="8"`, `cellspacing="0"`, `bgcolor="#f5f5f5"`,
		"border-collapse: collapse", "width: 600px", "padding: 8px", "text-align: left",
		"background-color: #eee", `align="center"`, `bgcolor="#ffffff"`, "font-size: 14px", "color: #333",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("table layout lost %q: %s", want, got)
		}
	}
}

// TestSanitizeHTMLStyleCannotLeakOrEscape is the other side of allowing style. The
// attribute must not become a second route to a live remote fetch, nor a way for a
// message to leave its own flow. Remote background URLs are deferred into
// data-nexusmail-remote-style-bg (same privacy model as img remote-src) rather
// than left in the live style.
func TestSanitizeHTMLStyleCannotLeakOrEscape(t *testing.T) {
	for _, payload := range []string{
		`<div style="background-image:url(https://tracker.example/x.gif)">a</div>`,
		`<div style="background:#fff url(https://tracker.example/x.gif) no-repeat">a</div>`,
		// bluemonday expands CSS unicode escapes before the handler runs, so the
		// escaped spelling of url( has to be rejected by the same check.
		`<div style="background:url\28 https://tracker.example/x.gif\29">a</div>`,
		`<div style="list-style-image:url(https://tracker.example/x.gif)">a</div>`,
		`<div style="border-image-source:url(https://tracker.example/x.gif)">a</div>`,
		`<div style="behavior:url(#default#time2)">a</div>`,
		`<div style="position:fixed;top:0;left:0;z-index:99999">overlay</div>`,
		`<div style="transform:scale(40)">huge</div>`,
		`<div style="width:expression(alert(1))">a</div>`,
		`<td bgcolor="javascript:alert(1)">a</td>`,
		`<td bgcolor="url(https://tracker.example/x.gif)">a</td>`,
		// The same function spelt with an escape, and left open for the browser to close: both used to stay live.
		`<div style="background:\75rl('https://tracker.example/x.gif')">a</div>`,
		`<div style="background-image:\000075 rl(&quot;https://tracker.example/x.gif&quot;)">a</div>`,
		`<div style="background:u\rl('https://tracker.example/x.gif')">a</div>`,
		`<div style="background:url('\68ttps://tracker.example/x.gif')">a</div>`,
		`<div style="background:url(\68 ttps://tracker.example/x.gif)">a</div>`,
		`<div style="background:url('https://tracker.example/x.gif'">a</div>`,
		`<div style="background:url('https://tracker.example/x.gif">a</div>`,
		`<div style="background:url(https://tracker.example/x.gif">a</div>`,
		`<div style="background:url/**/('https://tracker.example/x.gif')">a</div>`,
		// Other functions that fetch, alone and beside a picture that may stay.
		`<div style="background-image:image-set('https://tracker.example/x.gif' 1x)">a</div>`,
		`<div style="background-image:-webkit-image-set(url(https://tracker.example/x.gif) 1x)">a</div>`,
		`<div style="background-image:url(cid:a), image-set('https://tracker.example/x.gif' 1x)">a</div>`,
		`<div style="background:cross-fade(url(https://tracker.example/x.gif),red)">a</div>`,
		`<div style="background:src('https://tracker.example/x.gif')">a</div>`,
		`<div style="background:element(#a)">a</div>`,
		`<div style="background:linear-gradient(red,url(https://tracker.example/x.gif))">a</div>`,
		// A picture that is taken out, for nobody could show it, leaves the rest to be judged by itself.
		`<div style="background:url() image-set('https://tracker.example/x.gif' 1x)">a</div>`,
		`<div style="background:url(a.png), url(https://tracker.example/x.gif)">a</div>`,
		`<div style="background:url(url(https://tracker.example/x.gif))">a</div>`,
		`<header style="position:fixed;background:url(https://tracker.example/x.gif)">a</header>`,
		`<div style="color:var(--x,url(https://tracker.example/x.gif))">a</div>`,
		`<div style="--x:url(https://tracker.example/x.gif);border:1px solid var(--x)">a</div>`,
		`<div style="--x:fixed;position:var(--x);z-index:9">a</div>`,
		// What the repair before the cleaner writes is held to the same rules.
		`<table background="https://tracker.example/x.gif"><tr><td>a</td></tr></table>`,
		`<table background="https://tracker.example/x.gif');position:fixed;x:url('"><tr><td>a</td></tr></table>`,
		`<table background="javascript:alert(1)"><tr><td>a</td></tr></table>`,
		`<body bgcolor="#000;position:fixed" text="red;behavior:x">a</body>`,
		`<body style="background:#000 url(https://tracker.example/x.gif);position:fixed">a</body>`,
		`<font color="url(https://tracker.example/x.gif)">a</font>`,
		`<font color="red" style="position:fixed">a</font>`,
		`<v:rect href="javascript:alert(1)" fillcolor="url(https://tracker.example/x.gif)" style="position:fixed">a</v:rect>`,
	} {
		// The deferred attribute is only an address: nothing in it is read as CSS.
		got := parkedBackground.ReplaceAllString(sanitizeHTML(payload), "")
		// A live style must never keep url(: remote backgrounds are deferred, and
		// every other url()-bearing property is still rejected.
		if strings.Contains(got, "url(") {
			t.Errorf("sanitizeHTML(%q) kept a live url(: %s", payload, got)
		}
		for _, forbidden := range []string{"position", "z-index", "transform", "expression", "javascript:", "behavior"} {
			if strings.Contains(got, forbidden) {
				t.Errorf("sanitizeHTML(%q) kept %q: %s", payload, forbidden, got)
			}
		}
		if strings.Contains(got, "tracker.example") {
			t.Errorf("sanitizeHTML(%q) leaked a live tracker URL: %s", payload, got)
		}
	}
}

var parkedBackground = regexp.MustCompile(` data-nexusmail-remote-style-bg="[^"]*"`)

// TestSanitizeHTMLOneBadDeclarationLosesOnlyItself: the CSS parser behind the policy gives up on a whole style for one
// flaw, and a button's white label then stood on a white page. Browsers skip the one declaration.
func TestSanitizeHTMLOneBadDeclarationLosesOnlyItself(t *testing.T) {
	for name, style := range map[string]string{
		"a semicolon and a line end": "\n  background-color:#C74634;\n  color:#ffffff;\n",
		"two semicolons":             "background-color:#C74634;;color:#ffffff",
		"spaced semicolons":          "background-color:#C74634; ; color:#ffffff; ;",
		"a leading semicolon":        ";background-color:#C74634;color:#ffffff",
		"a missing colon":            "background-color:#C74634;border-radius 4px;color:#ffffff",
		"a missing value":            "background-color:#C74634;border:;color:#ffffff",
		"a comment":                  "/* red; */background-color:#C74634;/* white */color:#ffffff",
		"an unclosed comment":        "background-color:#C74634;color:#ffffff;/* the rest",
		"an unclosed quote":          `background-color:#C74634;color:#ffffff;font-family:'Arial`,
		"a quote cut by a line end":  "font-family:'Arial;\nbackground-color:#C74634;color:#ffffff;background-color:#C74634",
		"an escaped font name":       `font-family:'\5FAE\8F6F\96C5\9ED1',Arial;background-color:#C74634;color:#ffffff`,
		"a tab in a font name":       "font-family:'Open\tSans',Arial;background-color:#C74634;color:#ffffff",
		"an old hack":                `width:100px\9;*zoom:1;background-color:#C74634;color:#ffffff`,
		"an open parenthesis":        "color:#ffffff;background-color:rgb(199,70,52",
		"a brace":                    "background-color:#C74634;}color:#000;color:#ffffff",
		"a filter with colons":       "filter:progid:DXImageTransform.Microsoft.gradient(startColorstr='#111111',endColorstr='#222222');background-color:#C74634;color:#ffffff",
		"a spaced !important":        "background-color:#C74634 ! important;color:#ffffff! important",
		"capitals":                   "BACKGROUND-COLOR:#C74634;Color:#ffffff",
		"a semicolon in parentheses": "border-color:rgb(1;color:#000);background-color:#C74634;color:#ffffff",
		"a second colon":             "border:1px:color:#000;background-color:#C74634;color:#ffffff",
	} {
		got := sanitizeHTML(`<td style="` + style + `">x</td>`)
		if !strings.Contains(got, "color: #ffffff") || !strings.Contains(got, "background-color: #C74634") && !strings.Contains(got, "background-color: rgb(199,70,52)") {
			t.Errorf("%s cost the style its colours: %s", name, got)
		}
	}
	// What a later declaration says still wins, and an important one wins over that.
	if got := sanitizeHTML(`<p style="color:red!important;color:blue;color:green">x</p>`); got != `<p style="color: blue; color: green; color: red">x</p>` {
		t.Errorf("the cascade changed: %s", got)
	}
}

// TestSanitizeHTMLKeepsButtonColours walks the everyday ways to write a button that ended as a white label on a white
// page, or a blue one on the button's own colour. Each keeps both of its colours.
func TestSanitizeHTMLKeepsButtonColours(t *testing.T) {
	const link = `<a href="https://signup.example.test/verify" style="color:#ffffff;padding:12px 24px">Verify</a>`
	button := func(background string) string {
		return `<a href="https://signup.example.test/verify" style="` + background + `;color:#ffffff;padding:12px 24px">Verify</a>`
	}
	for _, tc := range []struct{ name, input, background string }{
		{"cell style over lines", "<td style=\"\n  background-color:#C74634;\n  border-radius:4px;\n\">" + link + "</td>", "background-color: #C74634"},
		{"cell style with ;;", `<td style="border-radius:4px;;background-color:#C74634">` + link + `</td>`, "background-color: #C74634"},
		{"link style over lines", "<a href=\"https://x.example.test/\" style=\"\n  background-color:#C74634;\n\"><span style=\"color:#ffffff\">Verify</span></a>", "background-color: #C74634"},
		{"gradient", button("background:linear-gradient(180deg,#e0604c 0%,#C74634 100%)"), "background: linear-gradient(180deg,#e0604c 0%,#C74634 100%)"},
		{"gradient picture", button("background-image:linear-gradient(to bottom, #1c7bd0, rgb(5, 114, 206))"), "background-image: linear-gradient(to bottom, #1c7bd0, rgb(5, 114, 206))"},
		{"prefixed gradient", button("background:-webkit-linear-gradient(top,#e0604c,#C74634)"), "background: -webkit-linear-gradient(top,#e0604c,#C74634)"},
		{"bgcolor without #", `<td bgcolor="C74634">` + link + `</td>`, `bgcolor="C74634"`},
		{"bgcolor with ;", `<td bgcolor="#C74634;">` + link + `</td>`, `bgcolor="#C74634;"`},
		{"colour without #", button("background-color:C74634"), "background-color: #C74634"},
		{"rgb with inner spaces", button("background-color:rgb( 199, 70, 52 )"), "background-color: rgb(199, 70, 52 )"},
		{"rgb without commas", button("background-color:rgb(199 70 52 / 95%)"), "background-color: rgb(199 70 52 / 95%)"},
		{"rgba with .95", button("background-color:rgba(199,70,52,.95)"), "background-color: rgba(199,70,52,.95)"},
		{"oklch", button("background-color:oklch(0.55 0.17 30)"), "background-color: oklch(0.55 0.17 30)"},
		{"variable with a fallback", button("background-color:var(--brand,#C74634)"), "background-color: #C74634"},
		{"variable of its own", button("--tw-bg-opacity:1;background-color:rgb(199 70 52 / var(--tw-bg-opacity))"), "background-color: rgb(199 70 52 / 1)"},
		{"unset variable after a colour", button("background-color:#C74634;background-color:var(--brand)"), "background-color: #C74634"},
		{"dark body", `<body style="margin:0;background-color:#312D2A">` + link + `</body>`, "background-color: #312D2A"},
		{"dark body by attribute", `<body bgcolor="312D2A" text="#ffffff">` + link + `</body>`, "background-color: #312D2A"},
		{"empty picture beside a colour", `<td style="background:#C74634 url('') no-repeat center">` + link + `</td>`, "background: #C74634 no-repeat center"},
		{"picture on the sender's disk beside a colour", `<td style="background:url(images/b.png) repeat-x #C74634">` + link + `</td>`, "background: repeat-x #C74634"},
		{"picture on the sender's disk on a coloured cell", `<td bgcolor="#C74634" style="background:url(images/b.png) no-repeat;height:44px">` + link + `</td>`, `<td bgcolor="#C74634" style="height: 44px">`},
		{"SVG over a gradient", `<td style="background-image:url(data:image/svg+xml;base64,PHN2Zy8+), linear-gradient(#e0604c,#C74634)">` + link + `</td>`, "background-image: linear-gradient(#e0604c,#C74634)"},
		{"footer", `<footer style="background:#111827"><nav>` + link + `</nav></footer>`, `<footer style="background: #111827">`},
		{"picture on a coloured cell", `<td bgcolor="C74634" style="background:url(https://img.example.test/b.png) no-repeat">` + link + `</td>`, "background: no-repeat; background-color: #C74634"},
		{"picture alone", `<td style="background:url(https://img.example.test/b.png) no-repeat;height:44px">` + link + `</td>`, `data-nexusmail-remote-style-bg="https://img.example.test/b.png"`},
		{"picture with brackets in its name", `<td style="background-image:url( 'https://img.example.test/b (1).png' )">` + link + `</td>`, `data-nexusmail-remote-style-bg="https://img.example.test/b%20%281%29.png"`},
		{"picture as attribute", `<td background="https://img.example.test/b.png" height="44">` + link + `</td>`, `data-nexusmail-remote-style-bg="https://img.example.test/b.png"`},
		{"link style over lines in a cell of size 0", "<td bgcolor=\"#C74634\" style=\"font-size:0;line-height:0\"><a href=\"https://x.example.test/\" style=\"\n font-size:16px;color:#ffffff;\n\">Verify</a></td>", "font-size: 16px"},
	} {
		got := sanitizeHTML(tc.input)
		if !strings.Contains(got, tc.background) {
			t.Errorf("%s: the background was lost, want %q in %s", tc.name, tc.background, got)
		}
		if !strings.Contains(got, "color: #ffffff") {
			t.Errorf("%s: the label's colour was lost: %s", tc.name, got)
		}
	}
	// <font> gives the label its colour, and an outer one that says nothing does not make an inner one run on.
	got := sanitizeHTML(`<td bgcolor="#C74634"><font face="Arial"><a href="https://x.example.test/"><font color="#ffffff" size="2">Verify</font></a> or call</font></td>`)
	if !strings.Contains(got, `<font color="#ffffff" size="2">Verify</font></a> or call</font>`) {
		t.Errorf("the <font> colour was lost or runs on: %s", got)
	}
}

// TestSanitizeHTMLDarkBody: only a body white text reads on is worth a box of its own. A light one would put a frame
// round most newsletters, and transparent text shows nothing once its clipped background is gone.
func TestSanitizeHTMLDarkBody(t *testing.T) {
	got := sanitizeHTML(`<html><body style="margin:0;width:100%;background:#111827;color:#f9fafb"><p>x</p></body></html>`)
	if got != `<div style="background: #111827; color: #f9fafb; padding: 16px"><p>x</p></div>` {
		t.Errorf("dark body = %s", got)
	}
	for _, body := range []string{
		`<body bgcolor="#f4f4f4" text="#333333"><p>x</p></body>`,
		`<body style="background-color:rgba(0,0,0,.04)"><p>x</p></body>`,
		`<body style="background-color:rgb(250 250 250)"><p>x</p></body>`,
		`<body background="https://img.example.test/black.png"><p>x</p></body>`,
		`<body><p>x</p></body>`,
	} {
		if got := sanitizeHTML(body); got != "<p>x</p>" {
			t.Errorf("sanitizeHTML(%s) = %s, want the body left out", body, got)
		}
	}
	for _, clip := range []string{"background-clip:text", "-webkit-background-clip: text!important"} {
		if got := sanitizeHTML(`<p style="background:linear-gradient(red,blue);` + clip + `;color:transparent">x</p>`); got != "<p>x</p>" {
			t.Errorf("letters filled with a gradient = %s", got)
		}
	}
}

// TestSanitizeHTMLKeepsWorkingLinks: the library refuses an address that browsers repair, and the button then looked
// right and did nothing.
func TestSanitizeHTMLKeepsWorkingLinks(t *testing.T) {
	for input, want := range map[string]string{
		"https://signup.example.test/verify?a=1&amp;\n  b=2": "https://signup.example.test/verify?a=1&amp;  b=2",
		"\n\thttps://signup.example.test/verify\n":           "https://signup.example.test/verify",
		"https://signup.example.test/ver\tify":               "https://signup.example.test/verify",
		"https://signup.example.test/verify?name=Jane Doe":   "https://signup.example.test/verify?name=Jane%20Doe",
		"https://signup.example.test/my file.pdf":            "https://signup.example.test/my%20file.pdf",
		"https://signup.example.test/100%/verify":            "https://signup.example.test/100%25/verify",
		"https://signup.example.test/a%20b?off=50%&amp;x=1":  "https://signup.example.test/a%20b?off=50%&amp;x=1",
		"//signup.example.test/verify":                       "https://signup.example.test/verify",
		"www.example.test/verify":                            "https://www.example.test/verify",
		"mailto: help@example.test?subject=Please verify me": "mailto:help@example.test?subject=Please%20verify%20me",
	} {
		want = strings.ReplaceAll(want, "  b=2", "%20%20b=2")
		if got := sanitizeHTML(`<a href="` + input + `">Verify</a>`); !strings.HasPrefix(got, `<a href="`+want+`" `) {
			t.Errorf("href %q = %s, want %s", input, got, want)
		}
	}
	for _, input := range []string{
		"java\nscript:alert(1)", " java\tscript:alert(1)", "javascript:alert(1)", "JaVa\r\nScRiPt:alert(1)",
		"data:text/html;base64,PHNjcmlwdD4=", "vbscript:x", "data:\ntext/html,x", "//ex ample.test/x",
	} {
		if got := sanitizeHTML(`<a href="` + input + `">x</a>`); strings.Contains(got, "href") {
			t.Errorf("href %q was kept: %s", input, got)
		}
	}
	// A picture's address is repaired the same way, and still waits for consent.
	got := sanitizeHTML(`<img src="https://img.example.test/my button.png" alt="Verify email &amp; continue: 100%?">`)
	if got != `<img data-nexusmail-remote-src="https://img.example.test/my%20button.png" alt="Verify email &amp; continue: 100%?">` {
		t.Errorf("picture = %s", got)
	}
	if got := sanitizeHTML(`<img src="cid:a" alt="&quot;><script>alert(1)</script>">`); got != `<img src="cid:a" alt="&#34;&gt;&lt;script&gt;alert(1)&lt;/script&gt;">` {
		t.Errorf("an alt text got out of its attribute: %s", got)
	}
}

// TestSanitizeHTMLDefersCSSBackgroundImages is the Craft/newsletter path: content
// art ships as background-image:url(https://...), not <img src>. Dropping those
// URLs left permanent grey boxes and no opt-in marker for the UI.
func TestSanitizeHTMLDefersCSSBackgroundImages(t *testing.T) {
	payload := `<div style="background-color: rgb(247,247,247); background-image: url('https://resv2.craft.do/preview/img.png?asset_token=abc'); padding-bottom: 55%; width: 100%;">x</div>`
	got := sanitizeHTML(payload)
	if !strings.Contains(got, "data-nexusmail-remote-style-bg=") {
		t.Fatalf("CSS background was not deferred: %s", got)
	}
	if !strings.Contains(got, "resv2.craft.do") {
		t.Fatalf("deferred marker lost the image URL: %s", got)
	}
	if strings.Contains(got, "url(") {
		t.Fatalf("live style kept url(: %s", got)
	}
	if !strings.Contains(got, "background-color") {
		t.Fatalf("non-image background declarations were dropped: %s", got)
	}
}

// TestSanitizeHTMLIsLinearInNestingDepth records that the HTML side of Parse is not
// the same class of bomb as MIME nesting. golang.org/x/net/html tokenises rather
// than building a tree, and bluemonday walks the same stream, so 100 000 nested
// <div>s (1.1 MB) took 39 ms on the machine this was written on — linear in the
// input, not quadratic. A 20 000-deep nest therefore has to finish well under a
// second and still keep the innermost text; if a later change introduces a tree
// walk whose cost grows with depth, this is the test that notices.
func TestSanitizeHTMLIsLinearInNestingDepth(t *testing.T) {
	const depth = 20000
	input := strings.Repeat("<div>", depth) + "hello" + strings.Repeat("</div>", depth)
	start := time.Now()
	got := sanitizeHTML(input)
	if elapsed := time.Since(start); elapsed >= tooSlow {
		t.Fatalf("sanitizeHTML took %v on a %d-deep nest, want < %v", elapsed, depth, tooSlow)
	}
	if !strings.Contains(got, "hello") {
		t.Errorf("the innermost text was lost: %q", got[:min(80, len(got))])
	}
	// With rules to hold against it, each element is looked at together with all it stands in. A copy of those for every
	// <br> is what appending to a full slice makes, and at these depths it is full: 100 KB took more than two seconds.
	var rows strings.Builder
	rows.WriteString("<style>.a{color:red}</style>")
	for _, open := range []int{2944, 3968} {
		rows.WriteString(strings.Repeat("<b>", open) + strings.Repeat("<br>", 30_000) + strings.Repeat("</b>", open))
	}
	start = time.Now()
	sanitizeHTML(rows.String())
	if elapsed := time.Since(start); elapsed >= tooSlow {
		t.Errorf("%d bytes of line breaks deep inside took %v, want < %v", rows.Len(), elapsed, tooSlow)
	}
}
