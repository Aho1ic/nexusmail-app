package mail

import (
	"strings"
	"testing"
)

// multipartOf writes one multipart entity: its Content-Type line, then the parts, each a header block, a blank line and
// a body.
func multipartOf(subtype, boundary string, parts ...string) string {
	return `Content-Type: multipart/` + subtype + `; boundary="` + boundary + "\"\r\n\r\n--" + boundary + "\r\n" +
		strings.Join(parts, "\r\n--"+boundary+"\r\n") + "\r\n--" + boundary + "--\r\n"
}

func textPart(kind, body string) string {
	return "Content-Type: text/" + kind + "; charset=utf-8\r\n\r\n" + body
}

const (
	picturePart = "Content-Type: image/jpeg; name=\"photo.jpg\"\r\nContent-Disposition: inline; filename=\"photo.jpg\"\r\nContent-Transfer-Encoding: base64\r\n\r\n/9j/4AAQ"
	pdfPart     = "Content-Type: application/pdf; name=\"plan.pdf\"\r\nContent-Disposition: attachment; filename=\"plan.pdf\"\r\n\r\n%PDF-1.4"
)

func parseEntity(t *testing.T, entity string) Parsed {
	t.Helper()
	parsed, err := Parse(strings.NewReader("From: a@example.com\r\nSubject: s\r\nMIME-Version: 1.0\r\n" + entity))
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func wantOnce(t *testing.T, where, body string, words ...string) {
	t.Helper()
	last := -1
	for _, word := range words {
		if count := strings.Count(body, word); count != 1 {
			t.Errorf("%s has %q %d times, want once: %q", where, word, count, body)
		}
		if at := strings.Index(body, word); at < last {
			t.Errorf("%s has %q out of order: %q", where, word, body)
		} else {
			last = at
		}
	}
}

// Apple Mail writes the text above and below a picture as separate parts of a multipart/mixed.
func TestParseKeepsTheTextBelowAnAttachment(t *testing.T) {
	plain := parseEntity(t, multipartOf("mixed", "m", textPart("plain", "before"), picturePart, textPart("plain", "after")))
	if plain.Text != "before\n\nafter" || plain.HTML != "" {
		t.Errorf("plain: Text = %q, HTML = %q", plain.Text, plain.HTML)
	}

	rich := parseEntity(t, multipartOf("alternative", "a", textPart("plain", "before after"),
		multipartOf("mixed", "m", textPart("html", "<p>before</p>"), pdfPart, textPart("html", "<p>after</p>"))))
	wantOnce(t, "HTML", rich.HTML, "before", "after")
	if rich.Text != "before after" {
		t.Errorf("Text = %q, want the plain alternative alone", rich.Text)
	}
}

// The reader shows the HTML when there is one, so plain text beside it has to be in it as well, and the other way round.
func TestParseJoinsPlainAndHTMLParts(t *testing.T) {
	footer := parseEntity(t, multipartOf("mixed", "m",
		multipartOf("alternative", "a", textPart("plain", "hello"), textPart("html", "<p>hello</p>")),
		picturePart, textPart("plain", "list <footer>\r\nline two")))
	wantOnce(t, "HTML", footer.HTML, "hello", "list &lt;footer&gt;", "line two")
	if footer.Text != "hello\n\nlist <footer>\nline two" {
		t.Errorf("Text = %q", footer.Text)
	}

	plainFirst := parseEntity(t, multipartOf("mixed", "m", textPart("plain", "before"), picturePart, textPart("html", "<p>after</p>")))
	wantOnce(t, "HTML", plainFirst.HTML, "before", "after")
	wantOnce(t, "Text", plainFirst.Text, "before", "after")

	// Directly after the HTML, as mailing lists add it.
	htmlFirst := parseEntity(t, multipartOf("mixed", "m", textPart("html", "<p>a &amp; b</p>"), textPart("plain", "after")))
	wantOnce(t, "HTML", htmlFirst.HTML, "a &amp; b", "after")
	wantOnce(t, "Text", htmlFirst.Text, "a & b", "after")
}

func TestParseKeepsOneRenditionOfTheSameText(t *testing.T) {
	alternative := parseEntity(t, multipartOf("alternative", "a", textPart("plain", "hello"), textPart("html", "<p>hello</p>"), textPart("html", "<p>other</p>")))
	if alternative.Text != "hello" || alternative.HTML != "<p>hello</p>" {
		t.Errorf("alternative: Text = %q, HTML = %q", alternative.Text, alternative.HTML)
	}
	// Some programs label the two renditions multipart/mixed.
	mislabelled := parseEntity(t, multipartOf("mixed", "m", textPart("plain", "hello"), textPart("html", "<p>hello</p>"), pdfPart))
	if mislabelled.Text != "hello" || mislabelled.HTML != "<p>hello</p>" {
		t.Errorf("mislabelled: Text = %q, HTML = %q", mislabelled.Text, mislabelled.HTML)
	}
}

func TestParseLeavesPartsThatAreNotTheLetterOut(t *testing.T) {
	named := parseEntity(t, multipartOf("mixed", "m", textPart("plain", "before"),
		"Content-Type: text/plain; name=\"notes.txt\"\r\n\r\nfile text", textPart("plain", "after")))
	if named.Text != "before\n\nafter" {
		t.Errorf("a named text part: Text = %q", named.Text)
	}
	unreadable := parseEntity(t, multipartOf("mixed", "m", textPart("plain", "before"),
		"Content-Type: image/jpeg/\r\n\r\nJFIF", "Content-Type:\r\n\r\nafter"))
	if unreadable.Text != "before\n\nafter" {
		t.Errorf("a part of an unreadable type: Text = %q", unreadable.Text)
	}
	resource := parseEntity(t, multipartOf("related", "r", textPart("html", "<p>letter</p>"),
		"Content-Type: text/html; charset=utf-8\r\nContent-ID: <frame@x>\r\n\r\n<p>resource</p>"))
	if strings.Contains(resource.HTML, "resource") {
		t.Errorf("a resource of the HTML: HTML = %q", resource.HTML)
	}
	report := parseEntity(t, multipartOf("report", "r", textPart("plain", "not delivered"),
		"Content-Type: message/delivery-status\r\n\r\nAction: failed", textPart("plain", "original")))
	if report.Text != "not delivered" {
		t.Errorf("a report: Text = %q", report.Text)
	}
}

func TestParseKeepsTheJoinedBodyWithinThePartCeiling(t *testing.T) {
	message := "From: a@example.com\r\n" + multipartOf("mixed", "m", textPart("plain", strings.Repeat("a", 60)), picturePart,
		textPart("plain", strings.Repeat("b", 60)), picturePart, textPart("plain", "c"))
	parsed, err := ParseWithLimits(strings.NewReader(message), Limits{PartBytes: 100})
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat("a", 60) + "\n\nc"; parsed.Text != want {
		t.Errorf("Text = %q, want %q", parsed.Text, want)
	}
}

func TestParseStopsJoiningAfterManyParts(t *testing.T) {
	parts := make([]string, 4*maxBodyParts)
	for i := range parts {
		parts[i] = textPart("html", "<p>x</p>")
	}
	if got := strings.Count(parseEntity(t, multipartOf("mixed", "m", parts...)).HTML, "<p>x</p>"); got != maxBodyParts {
		t.Errorf("joined %d parts, want %d", got, maxBodyParts)
	}
}

// A transfer encoding nobody defined is read as it stands, in all three walks, so the attachment numbers still agree.
func TestAnUnknownTransferEncodingIsReadAsItStands(t *testing.T) {
	for _, label := range []string{"utf-8", "8-bit", "none"} {
		parsed := parseEntity(t, "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: "+label+"\r\n\r\n你好 readable")
		if parsed.Text != "你好 readable" {
			t.Errorf("%s: Text = %q", label, parsed.Text)
		}
	}

	message := "From: a@example.com\r\n" + multipartOf("mixed", "m",
		"Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: utf-8\r\n\r\nreadable",
		"Content-Type: text/csv; name=\"a.csv\"\r\nContent-Transfer-Encoding: none\r\n\r\n1,2",
		"Content-Type: image/gif\r\nContent-ID: <dot@x>\r\nContent-Transfer-Encoding: base64\r\n\r\nR0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7",
		pdfPart)
	parsed, err := Parse(strings.NewReader(message))
	if err != nil || parsed.Text != "readable" {
		t.Errorf("multipart: Text = %q, %v", parsed.Text, err)
	}
	listed, err := ListAttachments(strings.NewReader(message))
	if err != nil || len(listed) != 2 || listed[0].Filename != "a.csv" || listed[1].Filename != "plan.pdf" {
		t.Errorf("attachments = %+v, %v", listed, err)
	}
	if _, data, err := OpenAttachment(strings.NewReader(message), 1); err != nil || string(data) != "%PDF-1.4" {
		t.Errorf("the second attachment = %q, %v", data, err)
	}
	images, err := ReaderInlineImages(strings.NewReader(message))
	if err != nil || len(images) != 1 {
		t.Errorf("inline images = %d, %v", len(images), err)
	}
}

// An HTML part that shows nothing gives way to the plain text beside it, on every client at once: they all show the HTML
// when there is any.
func TestABlankHTMLPartGivesWayToTheText(t *testing.T) {
	for name, page := range map[string]string{
		"line ends":           "\r\n\r\n",
		"empty tags":          "<html><body><div><br></div><p>&nbsp;</p><table><tr><td> </td></tr></table></body></html>",
		"invisible letters":   "<div>&zwnj;&#847;\u200b\ufeff&shy;</div>",
		"a counting pixel":    `<img src="https://t.example.com/o.gif" width="1" height="1" alt="">`,
		"a styled pixel":      `<div><img src="https://t.example.com/o.gif" style="width:1px;height:1px"></div>`,
		"only a style":        "<style>p { color: red }</style><title>Notice</title>",
		"only what is hidden": "<!-- the whole letter -->",
	} {
		parsed := parseEntity(t, multipartOf("alternative", "b", textPart("plain", "the letter"), textPart("html", page)))
		if parsed.HTML != "" || parsed.Text != "the letter" {
			t.Errorf("%s: html %q, text %q", name, parsed.HTML, parsed.Text)
		}
	}
	for name, page := range map[string]string{
		"a word":               "<p>.</p>",
		"a picture":            `<img src="cid:poster" width="600">`,
		"a remote picture":     `<a href="https://shop.example.com"><img src="https://shop.example.com/poster.jpg"></a>`,
		"a background picture": `<table><tr><td style="background-image:url(https://shop.example.com/poster.jpg);height:300px"></td></tr></table>`,
	} {
		parsed := parseEntity(t, multipartOf("alternative", "b", textPart("plain", "the letter"), textPart("html", page)))
		if parsed.HTML == "" {
			t.Errorf("%s: the HTML was left out", name)
		}
	}
}
