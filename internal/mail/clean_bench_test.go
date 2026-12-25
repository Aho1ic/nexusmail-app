package mail

import (
	"fmt"
	"strings"
	"testing"
)

// largeNewsletter is a synthetic newsletter of nested tables: the inline styles senders' tools write, a <style> block
// with resets, classes and media queries, linked pictures and buttons. 60 cards are about 100 KB, where Gmail starts
// to clip a message.
func largeNewsletter(cards int) string {
	var body strings.Builder
	body.WriteString(`<!doctype html><html><head><style type="text/css">
		body, table, td, a { -webkit-text-size-adjust: 100%; -ms-text-size-adjust: 100%; }
		img { border: 0; line-height: 100%; outline: none; text-decoration: none; }
		.card { border-radius: 8px; background-color: #ffffff; }
		.card .title { font-size: 18px; font-weight: bold; color: #1a1a1a; }
		.button a:link, .button a:visited { color: #ffffff; text-decoration: none; }
		a:hover { text-decoration: underline; }
		@media only screen and (max-width: 600px) { .card { width: 100% !important; } .title { font-size: 22px !important; } }
		</style></head><body style="margin:0;padding:0;background-color:#f4f4f4">
		<div style="display:none;max-height:0;overflow:hidden">This week's picks</div>
		<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" bgcolor="#f4f4f4"><tr><td align="center">`)
	for card := 0; card < cards; card++ {
		fmt.Fprintf(&body, `
		<table class="card" role="presentation" width="600" cellpadding="0" cellspacing="0" border="0" style="width:600px;max-width:600px;margin:0 auto 16px auto;border:1px solid #e5e5e5;">
		<tr><td style="padding:0;font-size:0;line-height:0;"><a href="https://news.example.test/c/%[1]d?utm_source=mail&amp;utm_medium=email&amp;id=%[1]d" target="_blank"><img src="https://img.example.test/cards/%[1]d.jpg" alt="Picture %[1]d" width="600" height="300" style="display:block;width:100%%;max-width:600px;height:auto;border:0;"></a></td></tr>
		<tr><td class="title" style="padding:24px 24px 8px 24px;font-family:Helvetica,Arial,sans-serif;font-size:18px;line-height:24px;font-weight:bold;color:#1a1a1a;text-align:left;">Story number %[1]d of the week</td></tr>
		<tr><td style="padding:0 24px 16px 24px;font-family:Helvetica,Arial,sans-serif;font-size:14px;line-height:22px;color:#555555;text-align:left;">A paragraph of <b>ordinary</b> text with <a href="https://news.example.test/more/%[1]d" style="color:#0a66c2;text-decoration:underline;">a link</a> in it, long enough to look like a summary of the story it stands under, and then some.</td></tr>
		<tr><td class="button" align="left" style="padding:0 24px 24px 24px;"><table role="presentation" cellpadding="0" cellspacing="0" border="0"><tr><td bgcolor="#0a66c2" style="border-radius:4px;background-color:#0a66c2;background-image:linear-gradient(180deg,#1b7ad6 0%%,#0a66c2 100%%);"><a href="https://news.example.test/read/%[1]d" target="_blank" style="display:inline-block;padding:12px 24px;font-family:Helvetica,Arial,sans-serif;font-size:14px;font-weight:bold;color:#ffffff;text-decoration:none;border-radius:4px;">Read the story</a></td></tr></table></td></tr>
		</table>`, card)
	}
	body.WriteString(`</td></tr></table></body></html>`)
	return body.String()
}

// BenchmarkSanitizeNewsletter is what cleaning costs when a message is opened or prefetched.
func BenchmarkSanitizeNewsletter(b *testing.B) {
	for _, cards := range []int{60, 600} {
		input := largeNewsletter(cards)
		b.Run(fmt.Sprintf("%dKB", len(input)>>10), func(b *testing.B) {
			b.SetBytes(int64(len(input)))
			b.ReportAllocs()
			for range b.N {
				_ = sanitizeHTML(input)
			}
		})
	}
}
