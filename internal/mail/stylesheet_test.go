package mail

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// styled is what a <style> block and one element with it come out as.
func styled(sheet, body string) string { return sanitizeHTML("<style>" + sheet + "</style>" + body) }

// TestStyleSheetRulesReachTheirElements: senders give a button its colour in a class as often as in a style.
func TestStyleSheetRulesReachTheirElements(t *testing.T) {
	const link = `<a class="btn" href="https://a.example.test/">x</a>`
	rel := `rel="nofollow noreferrer">x</a>`
	for _, tc := range []struct{ name, sheet, body, want string }{
		{"a class", `.btn{background:#C74634;color:#fff}`, link, `<a href="https://a.example.test/" style="background: #C74634; color: #fff" ` + rel},
		{"a link not visited", `a.btn:link, a.btn:visited{color:#fff}`, link, `<a href="https://a.example.test/" style="color: #fff" ` + rel},
		{"Outlook's two link colours", `a:link, span.MsoHyperlink{color:#0563C1} a:visited, span.MsoHyperlinkFollowed{color:#954F72}`, link, `<a href="https://a.example.test/" style="color: #0563C1" ` + rel},
		{"a state over a class", `a:link{color:#00f} .btn{color:#fff}`, link, `<a href="https://a.example.test/" style="color: #fff; color: #00f" ` + rel},
		{"a class over a tag, whatever comes last", `.btn{color:#fff} a{color:#00f}`, link, `<a href="https://a.example.test/" style="color: #00f; color: #fff" ` + rel},
		{"an id over classes", `#go{color:#111} td.a.b{color:#222}`, `<td id="go" class="a b">x</td>`, `<td id="go" style="color: #222; color: #111">x</td>`},
		{"the later of equals", `.a{color:#111} .b{color:#222}`, `<td class="b a">x</td>`, `<td style="color: #111; color: #222">x</td>`},
		{"its own style over the sheet", `.a{color:#111}`, `<td class="a" style="color:#333">x</td>`, `<td style="color: #111; color: #333">x</td>`},
		{"an important rule over its own style", `.a{color:#111 !important}`, `<td class="a" style="color:#333">x</td>`, `<td style="color: #333; color: #111">x</td>`},
		{"inside something", `.card td b{color:#111}`, `<div class="card"><table><tr><td><i><b>x</b></i></td></tr></table></div>`, `<b style="color: #111">x</b>`},
		{"not outside it", `.card b{color:#111}`, `<div class="card"></div><b>x</b>`, `<b>x</b>`},
		{"directly inside", `.card > b{color:#111}`, `<div class="card"><b>x</b></div>`, `<b style="color: #111">x</b>`},
		{"not directly inside", `.card>b{color:#111}`, `<div class="card"><i><b>x</b></i></div>`, `<i><b>x</b></i>`},
		{"the nearest is not the right one", `.a > .b i{color:#111}`, `<div class="a"><div class="b"><p><span class="b"><i>x</i></span></p></div></div>`, `<i style="color: #111">x</i>`},
		{"a cell left open", `.head b{color:#fff}`, `<table><tr><td class="head"><b>x</b><td><b>y</b><tr><td><b>z</b></table>`, `<b style="color: #fff">x</b><td><b>y</b><tr><td><b>z</b></table>`},
		{"a paragraph left open", `.a b{color:#111}`, `<p class="a"><b>x</b><p><b>y</b><p class="a">x<div><b>z</b></div>`, `<b style="color: #111">x</b><p><b>y</b><p>x<div><b>z</b></div>`},
		{"an item left open", `.a b{color:#111}`, `<ul><li class="a"><p><b>x</b><ul><li><b>y</b></ul><li><b>z</b></ul>`, `<b style="color: #111">x</b><ul><li><b style="color: #111">y</b></ul><li><b>z</b></ul>`},
		{"after a hundred of them", `.card p{color:#111}`, `<div class="card">` + strings.Repeat("<p>x", 100) + `<p>last</div>`, `<p style="color: #111">last</div>`},
		{"after elements nobody closed", `.card > b{color:#111}`, strings.Repeat("<i>", 10_000) + `<div class="card"><b>x</b></div>`, `<b style="color: #111">x</b>`},
		{"every screen", `@media screen{.a{color:#111}} @media only screen, print{.a{color:#222}}`, `<b class="a">x</b>`, `<b style="color: #111; color: #222">x</b>`},
		{"comments and imports", "@charset \"utf-8\"; @import url('https://t.example/x.css'); <!-- .a{color:#111} /* .a{color:#222} */ -->", `<b class="a">x</b>`, `<b style="color: #111">x</b>`},
		{"variables of a class", `.a{--brand:#C74634} .a{background:var(--brand)}`, `<b class="a">x</b>`, `<b style="background: #C74634">x</b>`},
		{"the document's variables", `:root{--brand:#C74634} .a{background:var(--brand)}`, `<b class="a" style="color:var(--brand,red)">x</b>`, `<b style="background: #C74634; color: #C74634">x</b>`},
		{"a dark body", `body{background:#111;color:#fff;margin:0}`, `<body><p>x</p></body>`, `<div style="background: #111; color: #fff; padding: 16px"><p>x</p></div>`},
		{"a button in a link", `.go{background:#111;color:#fff}`, `<a href="https://a.example.test/"><button class="go">x</button></a>`, `<span style="display: inline-block; color: #000; text-decoration: none; background: #111; color: #fff">x</span>`},
	} {
		if got := styled(tc.sheet, tc.body); !strings.Contains(got, tc.want) {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
	// A block at the end of the mail counts as well, one for printing does not.
	if got := sanitizeHTML(`<b class="a">x</b><style media="print">.a{color:#111}</style><style type="text/css">.a{color:#222}</style>`); got != `<b style="color: #222">x</b>` {
		t.Errorf("late blocks = %s", got)
	}
}

// TestStyleSheetTakesNothingConditional: what holds only sometimes would hold always once it is written into the
// element, and a rule that hides one version of a passage is undone in a media query that is not read.
func TestStyleSheetTakesNothingConditional(t *testing.T) {
	for _, sheet := range []string{
		`@media (max-width:600px){.a{color:#111}}`,
		`@media only screen and (min-width:480px){.a{color:#111}}`,
		`@media (prefers-color-scheme:dark){.a{color:#111}}`,
		`@media print{.a{color:#111}}`,
		`@supports (display:grid){.a{color:#111}}`,
		`@font-face{font-family:a;src:url(https://tracker.example/a.woff)}`,
		`.a:hover{color:#111}`, `.a:visited{color:#111}`, `.a:first-child{color:#111}`, `.a::before{color:#111}`,
		`[data-ogsc] .a{color:#111}`, `b[class="a"]{color:#111}`, `:is(.x, b, .y){color:#111}`, `i:not(.x, b, .y){color:#111}`, `u + .a{color:#111}`, `i ~ .a{color:#111}`, `*{color:#111}`,
		`.a{display:none}`, `.a{display:NONE!important}`, `.a{font-size:0}`, `.a{line-height:0px}`, `.a{max-height:0}`, `.a{height:0;width:0}`,
		`.a{opacity:0.0}`, `.a{font:0/0 a}`, `.a{background:linear-gradient(red,blue);-webkit-background-clip:text;color:transparent}`, `.a{text-indent:-9999px}`, `.a{margin:0 0 0 -9999px}`, `.a{visibility:hidden}`,
		`.a{position:fixed;top:0;z-index:9}`, `.a{behavior:url(#default#time2)}`, `.a{width:expression(alert(1))}`,
		`.a{`, `.a}`, `{}`, `}{`, `.a{color`, `.a{color:`, `@`, `@media`, `@media screen`, `@media screen{`, `>.a{color:#111}`, `.a>{color:#111}`, `. {color:#111}`, `.a{"}`, "\\",
	} {
		if got := styled(sheet, `<b class="a">x</b>`); got != "<b>x</b>" {
			t.Errorf("<style>%s</style> = %s, want nothing taken over", sheet, got)
		}
	}
	// A picture in a rule waits for consent like any other, and nothing else in a rule can fetch.
	for _, sheet := range []string{
		`.a{background:url(https://tracker.example/x.gif)}`, `.a{background-image:url('https://tracker.example/x.gif')}`,
		`.a{background-image:image-set('https://tracker.example/x.gif' 1x)}`, `.a{background:\75rl('https://tracker.example/x.gif')}`,
		`.a{list-style:url(https://tracker.example/x.gif)}`, `:root{--x:url(https://tracker.example/x.gif)} .a{background:var(--x)}`,
	} {
		got := parkedBackground.ReplaceAllString(styled(sheet, `<b class="a">x</b>`), "")
		if got != "<b>x</b>" {
			t.Errorf("<style>%s</style> = %s", sheet, got)
		}
	}
}

// TestStyleSheetFitsAPhone: a sheet is written for a wide window and corrected in a media query. Its widths would make
// the reader shrink the whole message, and its heights let text run over what follows.
func TestStyleSheetFitsAPhone(t *testing.T) {
	for declared, want := range map[string]string{
		"width:600px":                   "max-width: 600px",
		"width:200px":                   "width: 200px",
		"width:100%;padding:20px":       "box-sizing: border-box; width: 100%; padding: 20px",
		"width:50%;float:left":          "",
		"min-width:600px":               "",
		"height:300px":                  "min-height: 300px",
		"min-height:44px":               "min-height: 44px",
		"min-height:100vh;color:#111":   "color: #111",
		"white-space:nowrap;color:#111": "color: #111",
		"max-height:200px":              "",
		"font-size:12px":                "font-size: 13px",
		"font-size:9pt;color:#111":      "font-size: 13px; color: #111",
		"font-size:11.0pt":              "font-size: 11.0pt",
		"font-size:1px":                 "font-size: 1px",
		"font:12px/1.5 tahoma":          "",
		"padding:12px 24px;margin:-8px": "padding: 12px 24px; margin: -8px",
	} {
		want := "<b" + map[bool]string{true: "", false: ` style="` + want + `"`}[want == ""] + ">x</b>"
		if got := styled(".a{"+declared+"}", `<b class="a">x</b>`); got != want {
			t.Errorf(".a{%s} = %s, want %s", declared, got, want)
		}
	}
	// The reader keeps a picture's proportions and holds a table inside the window. A sheet must not undo either.
	for _, tc := range []struct{ sheet, body, want string }{
		{"img{height:300px;border:0}", `<img src="cid:a" width="600">`, `<img src="cid:a" width="600" style="border: 0">`},
		{".a{width:600px;color:#111}", `<table class="a" width="600">x</table>`, `<table width="600" style="color: #111">x</table>`},
		{".a{max-width:600px}", `<table class="a" style="width:640px">x</table>`, `<table style="width: 640px">x</table>`},
		{".a{width:100%;max-width:600px}", `<table class="a" width="600">x</table>`, `<table width="600" style="box-sizing: border-box; width: 100%; max-width: 600px">x</table>`},
		{".a{max-width:600px}", `<table class="a" width="100%">x</table>`, `<table width="100%" style="max-width: 600px">x</table>`},
		{".a{max-width:300px}", `<table class="a" width="600">x</table>`, `<table width="600" style="max-width: 300px">x</table>`},
		{"html{font-size:62.5%} .a{font-size:1.6rem;color:#111}", `<b class="a">x</b>`, `<b style="color: #111">x</b>`},
		{".a{font-size:1.6rem;color:#111} :root{font-size:10px}", `<b class="a">x</b>`, `<b style="color: #111">x</b>`},
		{"html{font-size:100%} .a{font-size:1.2rem}", `<b class="a">x</b>`, `<b style="font-size: 1.2rem">x</b>`},
	} {
		if got := styled(tc.sheet, tc.body); got != tc.want {
			t.Errorf("<style>%s</style>%s\n got %s\nwant %s", tc.sheet, tc.body, got, tc.want)
		}
	}
	// In the element's own style the sender means it.
	if got := sanitizeHTML(`<b style="width:600px;white-space:nowrap;font-size:9pt">x</b>`); got != `<b style="width: 600px; white-space: nowrap; font-size: 9pt">x</b>` {
		t.Errorf("own style = %s", got)
	}
}

// TestStyleSheetLeavesRoomForTheWords: sides made for a wide window give way on a phone, unless they are a button's or
// the element's own.
func TestStyleSheetLeavesRoomForTheWords(t *testing.T) {
	narrow := func(property, pixels string) string {
		return property + ": min(" + pixels + "px, max(24px, 40vw - 140px))"
	}
	both := func(kind, pixels string) string {
		return narrow(kind+"-left", pixels) + "; " + narrow(kind+"-right", pixels)
	}
	for _, tc := range []struct{ sheet, body, want string }{
		{".a{padding:48px 96px}", `<td class="a">x</td>`, "padding: 48px 96px; " + both("padding", "96")},
		{".a{padding:40px}", `<div class="a">x</div>`, "padding: 40px; " + both("padding", "40")},
		{".a{padding:0 30pt 0 10px}", `<td class="a">x</td>`, "padding: 0 30pt 0 10px; " + narrow("padding-right", "40")},
		{".a{padding-left:60px;margin:0 80px}", `<div class="a">x</div>`, "padding-left: 60px; " + narrow("padding-left", "60") + "; margin: 0 80px; " + both("margin", "80")},
		// The one that counts is last, as it was.
		{"td{padding:0 96px} .a{padding:0 10px}", `<td class="a">x</td>`, "padding: 0 96px; " + both("padding", "96") + "; padding: 0 10px"},
		{".a{padding:0 96px}", `<td class="a" style="padding:0 70px">x</td>`, "padding: 0 96px; " + both("padding", "96") + "; padding: 0 70px"},
		{".a{padding:0 96px !important}", `<td class="a" style="padding:0 70px">x</td>`, "padding: 0 70px; padding: 0 96px; " + both("padding", "96")},
		// Room enough, or a length that follows the window by itself, or none.
		{".a{padding:48px 24px}", `<td class="a">x</td>`, "padding: 48px 24px"},
		{".a{margin:0 auto;padding:0 12%}", `<td class="a">x</td>`, "margin: 0 auto; padding: 0 12%"},
		// Buttons, however they are drawn, and lists.
		{".a{padding:14px 80px}", `<a class="a" href="cid:a">x</a>`, "padding: 14px 80px"},
		{".a{background:#C74634;padding:12px 40px}", `<td class="a">x</td>`, "background: #C74634; padding: 12px 40px"},
		{".a{padding:12px 40px}", `<td class="a" bgcolor="#C74634">x</td>`, "padding: 12px 40px"},
		{".a{border:1px solid #111;padding:12px 40px}", `<div class="a">x</div>`, "border: 1px solid #111; padding: 12px 40px"},
		{"ul{padding-left:40px}", `<ul>x</ul>`, "padding-left: 40px"},
		// Painted, but no button: too high, too wide, or as white as the page.
		{".a{background:#eee;padding:40px 48px}", `<td class="a">x</td>`, "background: #eee; padding: 40px 48px; " + both("padding", "48")},
		{".a{background:#eee;padding:20px 96px}", `<td class="a">x</td>`, "background: #eee; padding: 20px 96px; " + both("padding", "96")},
		{".a{background:#FFFFFF;padding:20px 40px}", `<td class="a">x</td>`, "background: #FFFFFF; padding: 20px 40px; " + both("padding", "40")},
	} {
		if got := styled(tc.sheet, tc.body); !strings.Contains(got, ` style="`+tc.want+`"`) {
			t.Errorf("<style>%s</style>%s\n got %s\nwant %s", tc.sheet, tc.body, got, tc.want)
		}
	}
	// A cell stands on its table's colour, but not on what is outside a table of its own colour.
	got := styled(".a{padding:12px 40px}", `<table bgcolor="#C74634"><tr><td class="a">x</td></tr></table>`)
	if strings.Contains(got, "min(") {
		t.Errorf("a button painted on its table = %s", got)
	}
	got = styled(".a{padding:12px 40px}", `<table bgcolor="#f4f4f4"><tr><td><table bgcolor="#ffffff"><tr><td class="a">x</td></tr></table></td></tr></table>`)
	if !strings.Contains(got, "min(") {
		t.Errorf("text in a white table on grey = %s", got)
	}
	// Not a way to add more than the sheet's share to a message.
	many := strings.Repeat("padding:0 99px;", 20_000)
	if got := styled(".a{"+many+"}", strings.Repeat(`<td class="a">x</td>`, 1_000)); len(got) > 3*maxSheetBytes {
		t.Errorf("%d bytes of sheet became %d", len(many), len(got))
	}
}

// TestStyleSheetStaysFastAndBounded: every rule may be held against every element, and each match copies the rule.
func TestStyleSheetStaysFastAndBounded(t *testing.T) {
	var many strings.Builder
	for i := range 300 {
		fmt.Fprintf(&many, ".c%d{color:#%06x}.b .c%d a{color:#fff}", i, i, i)
	}
	deep := strings.Repeat(`<div class="b">`, 20_000) + `<a class="c1" href="https://a.example.test/">hello</a>` + strings.Repeat("</div>", 20_000)
	same := strings.Repeat("div div div div div div div .a{color:red}", 5_000)
	for name, input := range map[string]string{
		"deep nest, many rules":       "<style>" + many.String() + "</style>" + deep,
		"the same class everywhere":   "<style>" + strings.Repeat(".a{color:red;background:blue}", 5_000) + "</style>" + strings.Repeat(`<b class="a">x</b>`, 20_000),
		"long selectors, deep nest":   "<style>" + same + "</style>" + strings.Repeat("<div>", 5_000) + strings.Repeat(`<b class="a">x</b>`, 5_000),
		"at-rules without an end":     "<style>" + strings.Repeat("@x{}", 200_000) + "</style>",
		"open blocks":                 "<style>" + strings.Repeat("@media screen{", 100_000) + "</style>",
		"one rule, endless selector":  "<style>" + strings.Repeat(".a,", 300_000) + "{color:red}</style><b class=a>x</b>",
		"variables of variables":      "<style>:root{" + strings.Repeat("--a:var(--a)var(--a);", 50_000) + "}.a{color:var(--a)}</style>" + strings.Repeat(`<b class="a">x</b>`, 20_000),
		"one endless rule":            "<style>.a{" + strings.Repeat("color:red;", 100_000) + "}</style>" + strings.Repeat(`<b class="a">x</b>`, 20_000),
		"one endless list of classes": "<style>" + strings.Repeat(".a", 200_000) + "{color:red}</style>" + strings.Repeat(`<b class="a">x</b>`, 20_000),
		"variables for every part":    "<style>" + strings.Repeat(":root,", 100_000) + ".a{" + strings.Repeat("--a:1;", 50_000) + "color:red}</style>" + strings.Repeat(`<b class="a">x</b>`, 20_000),
		"comments without an end":     "<style>" + strings.Repeat("/*<!--", 100_000) + "</style>",
		"many addresses in one value": strings.Repeat(`<b style="background:`+strings.Repeat("url('cid:a')", 20_000)+`">x</b>`, 4),
		"many blocks":                 strings.Repeat("<style>.a{color:red}</style>", 30_000) + `<b class="a">x</b>`,
	} {
		start := time.Now()
		got := sanitizeHTML(input)
		if elapsed := time.Since(start); elapsed >= tooSlow {
			t.Errorf("%s: %d bytes took %v, want < %v", name, len(input), elapsed, tooSlow)
		}
		if len(got) > 2*len(input)+2*maxSheetBytes {
			t.Errorf("%s: %d bytes became %d", name, len(input), len(got))
		}
	}
}
