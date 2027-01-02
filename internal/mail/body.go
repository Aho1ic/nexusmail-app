package mail

import (
	"mime"
	"regexp"
	"strings"
	"unicode"

	message "github.com/emersion/go-message"
	"golang.org/x/net/html"
)

// maxBodyParts bounds how many parts one message's body is put together from. Each HTML part is sanitized on its own,
// and a message can hold hundreds of thousands of tiny ones; a letter with a line of text between its pictures stays far
// below this. Parts past it are left out.
const maxBodyParts = 256

// bodyContent is the body text of one part, or of a multipart with everything in it. The HTML is sanitized.
type bodyContent struct {
	text string
	html string
}

func (c bodyContent) empty() bool { return c.text == "" && c.html == "" }

// or fills what c does not have from another rendition of the same text.
func (c bodyContent) or(other bodyContent) bodyContent {
	if c.text == "" {
		c.text = other.text
	}
	if c.html == "" {
		c.html = other.html
	}
	return c
}

// then is c with next below it. Readers show the HTML when there is any, and codes, search and replies use the text, so
// once either side has one kind the other side is written in that kind too. When the two together would be over limit
// next is left out, as a single part over it is.
func (c bodyContent) then(next bodyContent, limit int64) bodyContent {
	var joined bodyContent
	if c.text != "" || next.text != "" {
		joined.text = strings.TrimSpace(c.asText() + "\n\n" + next.asText())
	}
	if c.html != "" || next.html != "" {
		joined.html = c.asHTML() + "\n<br>\n" + next.asHTML()
	}
	if int64(len(joined.text)) > limit || int64(len(joined.html)) > limit {
		return c
	}
	return joined
}

// blankRun is the space htmlToText leaves where block elements meet.
var blankRun = regexp.MustCompile(`\s*\n\s*`)

func (c bodyContent) asText() string {
	if c.text != "" {
		return c.text
	}
	return strings.TrimSpace(blankRun.ReplaceAllString(htmlToText(c.html), "\n"))
}

func (c bodyContent) asHTML() string {
	if c.html != "" {
		return c.html
	}
	return "<div>" + strings.ReplaceAll(html.EscapeString(c.text), "\n", "<br>") + "</div>"
}

// showsSomething reports whether cleaned HTML puts anything on the page: words, or a picture that is more than a
// counting pixel or a spacer. System and marketing mail comes with an HTML part of empty tags and line ends, or one
// whose words were in what the cleaner took out.
func showsSomething(cleaned string) bool {
	tokenizer := html.NewTokenizer(strings.NewReader(cleaned))
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			return false
		case html.TextToken:
			if strings.ContainsFunc(string(tokenizer.Text()), isPrinted) {
				return true
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			token := tokenizer.Token()
			if token.Data == "img" && !isSpacer(token) {
				return true
			}
			for _, attribute := range token.Attr {
				if attribute.Key == "data-nexusmail-remote-style-bg" || attribute.Key == "style" && strings.Contains(attribute.Val, "url(") {
					return true
				}
			}
		}
	}
}

// isPrinted reports a character that leaves a mark: no space of any width, and none of the invisible ones that newsletters
// fill their preview line with.
func isPrinted(r rune) bool {
	return !unicode.IsSpace(r) && !unicode.In(r, unicode.Cc, unicode.Cf) && r != '\u034F'
}

// isSpacer reports a picture said to be no wider or no higher than one point.
func isSpacer(token html.Token) bool {
	for _, side := range []string{"width", "height"} {
		switch strings.TrimSpace(attributeValue(token, side)) {
		case "0", "1":
			return true
		}
	}
	for _, one := range splitDeclarations(attributeValue(token, "style")) {
		if one.property == "width" || one.property == "height" {
			switch strings.TrimSpace(one.value) {
			case "0", "0px", "1px":
				return true
			}
		}
	}
	return false
}

// multipartLevel is a multipart whose parts are being read, with the body they gave so far.
type multipartLevel struct {
	reader  message.MultipartReader
	subtype string
	body    bodyContent
	// apart is set when something other than body text, such as a picture, came after the last body part.
	apart bool
}

// openMultipart is nil when the entity is not a multipart.
func openMultipart(entity *message.Entity) *multipartLevel {
	reader := multipartParts(entity)
	if reader == nil {
		return nil
	}
	mediaType, _, _ := entity.Header.ContentType()
	return &multipartLevel{reader: reader, subtype: strings.TrimPrefix(mediaType, "multipart/")}
}

// takes is whether a part can belong to the body. A part without a Content-Type is plain text, but one whose Content-Type
// cannot be read may be anything, so it is not put below a body that is there already. A later part with a Content-ID is
// a resource the HTML names when it is in a multipart/related, and an attachment when it is inline (inspectAttachment
// lists it).
func (m *multipartLevel) takes(part *message.Entity) bool {
	if m.body.empty() {
		return true
	}
	if declared := part.Header.Get("Content-Type"); declared != "" {
		if mediaType, _, _ := mime.ParseMediaType(declared); mediaType == "" {
			return false
		}
	}
	if strings.TrimSpace(part.Header.Get("Content-Id")) == "" {
		return true
	}
	disposition, _, _ := part.Header.ContentDisposition()
	return m.subtype != "related" && disposition != "inline"
}

// add puts the next part's body with the ones before it. Parts of a multipart are read one after the other: Apple Mail
// writes the text around a picture that way, and mailing lists their footer. The exceptions keep one part of each kind:
// an alternative, whose parts are renditions of one text; a report or a digest, whose later parts are other messages;
// and HTML directly after plain text, which is an alternative some programs label multipart/mixed.
func (m *multipartLevel) add(next bodyContent, limit int64) {
	if next.empty() {
		m.apart = true
		return
	}
	renditions := !m.apart && m.body.html == "" && next.text == ""
	switch {
	case m.body.empty(), renditions, m.subtype == "alternative", m.subtype == "report", m.subtype == "digest":
		m.body = m.body.or(next)
	default:
		m.body = m.body.then(next, limit)
	}
	m.apart = false
}
