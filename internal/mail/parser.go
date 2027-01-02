package mail

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	message "github.com/emersion/go-message"
	messagecharset "github.com/emersion/go-message/charset"
	"github.com/microcosm-cc/bluemonday"
	"github.com/microcosm-cc/bluemonday/css"
	"golang.org/x/net/html"
)

// maxParsedPartBytes bounds one part's decoded body. A part past it is skipped
// rather than truncated: half a body reads as a whole one to the user, and the
// full bytes stay fetchable as the raw message blob.
const maxParsedPartBytes = 4 << 20

// maxParsedMessageBytes bounds the whole message, which the per-part ceiling
// cannot: a nesting bomb is built from thousands of parts that are each a few
// bytes. It exists because the cost is not linear in the message size. Every
// nested multipart layer re-scans its child's bytes looking for its own boundary,
// so a part at depth d costs d passes over its own length; measured on the real
// parser, 1.2 MB at depth 16000 took 29 s and 4.5 MB at depth 60000 took 523 s,
// quadrupling for every doubling of depth. Parse runs while fetchBody holds the
// account's IMAP command connection and never checks ctx, so that time is time
// the account cannot sync, send or archive — and the background body prefetcher
// reaches every message in a synced mailbox without the user opening anything.
//
// 48 MiB is Gmail's 25 MB attachment ceiling after base64 (25 × 4/3 ≈ 34 MB)
// plus headers, a text alternative, and a little slack. A leading attachment
// still has to be drained to find the next boundary even though we never adopt
// its body, so the budget has to cover that drain; 32 MiB sat under the encoded
// 25 MB and could cut a legitimate Gmail message before its text part. Hitting
// the ceiling is not a parse error: headers and every part already adopted are
// returned, so a still-larger message (QQ/163 allow 50 MB) keeps its subject
// and any text that arrived first rather than vanishing from the mailbox.
// Together with the depth ceiling this bounds the walk to roughly 48 MB × 16
// passes, around a second, for any input.
const maxParsedMessageBytes = 48 << 20

// maxParsedMIMEDepth bounds multipart nesting. Real mail bottoms out at four
// layers (mixed > related > alternative > leaf) and a forward adds none, because
// message/rfc822 is not a multipart media type and go-message hands it back as an
// opaque leaf. 16 is therefore several times the deepest legitimate shape while
// still turning the bomb above into a linear walk. Parts below the ceiling are
// dropped, not treated as an error: the headers and every part above it are still
// worth showing.
const maxParsedMIMEDepth = 16

// Limits carries the byte ceilings one parse runs under.
//
// They are passed in rather than read from the constants above because the ceilings are part of what a
// *mailbox* was promised (§9.1, DEC-32): the paid tier receives larger messages than the free tier, and
// the mailbox's own row records which. Reading a global here is what made the paid tier's "more bytes"
// unimplemented — the plan promised 8 MiB while the parser capped every recipient at 2 MiB.
//
// MessageBytes bounds the whole message and PartBytes bounds one decoded part. A zero field falls back
// to the process default, never to unlimited: an unwritten ceiling must not become a way to bypass the
// bound, which is the same rule the stored columns follow.
type Limits struct {
	MessageBytes int64
	PartBytes    int64
}

// WithDefaults fills unset fields from the process defaults.
func (l Limits) WithDefaults() Limits {
	if l.MessageBytes <= 0 {
		l.MessageBytes = maxParsedMessageBytes
	}
	if l.PartBytes <= 0 {
		l.PartBytes = maxParsedPartBytes
	}
	return l
}

// ParseWithLimits parses a message under an explicit set of ceilings.
//
// The message ceiling also bounds the per-part ceiling, because a part cannot be larger than the
// message containing it: allowing a part larger than the message would mean buffering bytes the message
// ceiling exists to refuse.
func ParseWithLimits(reader io.Reader, limits Limits) (Parsed, error) {
	limits = limits.WithDefaults()
	if limits.PartBytes > limits.MessageBytes {
		limits.PartBytes = limits.MessageBytes
	}
	return parse(reader, limits)
}

type Parsed struct {
	// DecodedBytes is the size of the decoded content this message occupies: the
	// concatenated text and HTML bodies plus every attachment, i.e. what actually has to be
	// stored rather than what arrived on the wire. §9.1 bounds a message's "解码内容总量" for
	// exactly this reason — a base64 or quoted-printable part can be several times its
	// decoded size, so the encoded length is not a safe measure of what a mailbox will hold.
	//
	// It is a measurement, not a policy: enforcement compares it against the delivery's
	// allowance, and recording it is what lets an operator see real occupancy instead of
	// inferring it from a fixed reservation.
	DecodedBytes int64
	Subject      string
	From         []*mail.Address
	ReplyTo      []*mail.Address
	To           []*mail.Address
	CC           []*mail.Address
	BCC          []*mail.Address
	MessageID    string
	InReplyTo    string
	References   []string
	Text         string
	HTML         string
	Snippet      string
	// Calendar is the first iCalendar object the message carries: an invitation's text/calendar alternative or its
	// .ics attachment, whichever comes first. Empty when there is none or it is over maxCalendarBytes. The reader
	// offers it as an event to add to the calendar; it never stands in for the body.
	Calendar string
	// RawText is the first text/plain part with its line ends normalized and nothing trimmed. Drafts are read back
	// from it, since their formatting record counts every character; readers use Text.
	RawText string
	// Marked are the reservations, parcels and orders an HTML part names in its own markup (markedUp), which the cleaner takes out.
	Marked []map[string]any
}

// maxCalendarBytes bounds the one calendar part read. Invitations are a few kilobytes; a recurring series with
// many exceptions and time zone blocks stays well under this.
const maxCalendarBytes = 256 << 10

func Parse(reader io.Reader) (Parsed, error) {
	return parse(reader, Limits{})
}

// parse runs the walk under an explicit ceiling set. A zero field means the process default.
// ParseError is a message that could not be parsed. Its Error text comes from the MIME libraries, which quote the
// offending line, and that line can be the one carrying a one-time code or the subject: it must not be logged or
// returned. Stage ("header" or "part") is the part that is safe to record.
type ParseError struct {
	Stage string
	err   error
}

func (e *ParseError) Error() string { return e.err.Error() }
func (e *ParseError) Unwrap() error { return e.err }

// ParseStage is the stage of a parse failure, safe to log: "header", "part", or "unknown".
func ParseStage(err error) string {
	var parseErr *ParseError
	if errors.As(err, &parseErr) {
		return parseErr.Stage
	}
	return "unknown"
}

func parse(reader io.Reader, limits Limits) (Parsed, error) {
	limits = limits.WithDefaults()
	if limits.PartBytes > limits.MessageBytes {
		limits.PartBytes = limits.MessageBytes
	}
	capped := &cappedReader{reader: reader, remaining: limits.MessageBytes + 1}
	entity, err := readEntity(capped)
	// An unrecognised charset or transfer encoding is advisory: go-message still returns a usable entity
	// whose bodies read as raw bytes. Treating it as fatal threw away the whole
	// message — headers, attachments and all — over a label we could not decode, so
	// mail tagged with any charset outside x/text's index simply vanished.
	//
	// No nil check on entity: Read returns nil only when reading the header itself
	// failed, which is exactly this branch; otherwise it forwards message.New, which
	// always returns an entity. So a nil here is unreachable rather than unchecked.
	if err != nil && !isAdvisory(err) {
		return Parsed{}, &ParseError{Stage: "header", err: fmt.Errorf("create MIME reader: %w", err)}
	}
	result := Parsed{
		Subject:    decodeHeader(entity.Header.Get("Subject")),
		MessageID:  strings.TrimSpace(entity.Header.Get("Message-Id")),
		InReplyTo:  strings.TrimSpace(entity.Header.Get("In-Reply-To")),
		References: strings.Fields(entity.Header.Get("References")),
	}
	// As the list reads them (ParseHeader): a sender written against the rules is the one not to lose. "service@paypal.com <x@evil.example>"
	// without quotes is one, and read strictly it left a letter with no sender, and so with no warning.
	result.From = lenientAddressList(entity.Header.Get("From"))
	result.ReplyTo = lenientAddressList(entity.Header.Get("Reply-To"))
	result.To, _ = parseAddressList(entity.Header.Get("To"))
	result.CC, _ = parseAddressList(entity.Header.Get("Cc"))
	result.BCC, _ = parseAddressList(entity.Header.Get("Bcc"))

	// The descent is explicit rather than go-message's mail.Reader because that
	// reader has no depth limit and no way to impose one: it pushes every nested
	// multipart onto its stack unconditionally.
	var body bodyContent
	var walkErr error
	leaves := 0
	levels := []*multipartLevel{}
	closeLevel := func() {
		closed := levels[len(levels)-1]
		levels = levels[:len(levels)-1]
		if len(levels) == 0 {
			body = closed.body
		} else {
			levels[len(levels)-1].add(closed.body, limits.PartBytes)
		}
	}
	if root := openMultipart(entity); root != nil {
		levels = append(levels, root)
	} else {
		body = result.readTextPart(entity, capped, limits, true)
	}
	adopted := 0
	for len(levels) > 0 {
		level := levels[len(levels)-1]
		part, err := level.reader.NextPart()
		if errors.Is(err, io.EOF) {
			closeLevel()
			continue
		}
		// Same advisory error, same reasoning as at Read, but here the blast radius
		// was every part after the bad one: go-message hands back a readable part
		// alongside the error and keeps iterating, so aborting cost the reader a
		// legible HTML alternative because one part carried a charset label we do not
		// know. A nil part is likewise unreachable — NextPart dereferences it before
		// returning, so it pairs nil only with EOF or a hard error, and both are
		// handled here.
		if err != nil && !isAdvisory(err) {
			// The multipart ends here for us: its closing boundary is missing, or a part
			// in it cannot be read. What stands around it goes on.
			//
			// A message cut off at the ceiling is reported by the multipart reader as a
			// structural error, which it is — but the truncation is ours, so what was
			// already parsed is returned instead of discarded.
			if walkErr == nil && !capped.capped {
				walkErr = &ParseError{Stage: "part", err: fmt.Errorf("read MIME part: %w", err)}
			}
			closeLevel()
			continue
		}
		if inner := openMultipart(part); inner != nil {
			if len(levels) >= maxParsedMIMEDepth {
				// Not descending leaves this part's body unread; the enclosing reader
				// drains it while scanning for its own next boundary, so the walk stays
				// correct and the deeper layers cost one pass instead of one per level.
				continue
			}
			levels = append(levels, inner)
			continue
		}
		leaves++
		adopt := adopted < maxBodyParts && level.takes(part)
		content := result.readTextPart(part, capped, limits, adopt)
		// HTML that comes to nothing was cleaned all the same.
		if kind, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type")); !content.empty() || adopt && kind == "text/html" {
			adopted++
		}
		level.add(content, limits.PartBytes)
	}
	result.Text, result.HTML = body.text, body.html
	// Mail without its closing boundary is common enough, and refused as a whole it could never be opened, however often
	// it was fetched again. Only one of which not a single part could be read is an error.
	if walkErr != nil && leaves == 0 {
		return result, walkErr
	}
	if result.Text == "" && result.HTML != "" {
		result.Text = strings.TrimSpace(bluemonday.StrictPolicy().Sanitize(result.HTML))
	}
	result.Snippet = snippet(result.Text, 240)
	return result, nil
}

// readTextPart reads one leaf part and returns its text or HTML, or nothing when it is not body text. With adopt
// false the part is only measured.
func (result *Parsed) readTextPart(part *message.Entity, capped *cappedReader, limits Limits, adopt bool) bodyContent {
	contentType, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
	disposition, _, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	filename := declaredFilename(part.Header)
	// A calendar part is read even when it is an attachment: invitations often carry the event only as invite.ics.
	if isCalendarPart(contentType, filename) || isCalendarPart(contentType, headerParameter(part.Header.Get("Content-Type"), "name")) {
		result.adoptCalendar(part, capped)
		return bodyContent{}
	}
	// An attachment's body is never read here: it is fetched on demand by part path,
	// and slurping it would both hold megabytes in memory and let a text/plain
	// attachment stand in for the message body. What counts as one is inspectAttachment's rule.
	if disposition == "attachment" || filename != "" {
		return bodyContent{}
	}
	limited := io.LimitReader(part.Body, limits.PartBytes+1)
	body, readErr := io.ReadAll(limited)
	// Base64 that stops within a group of four has lost its last letters, not its text.
	if errors.Is(readErr, io.ErrUnexpectedEOF) {
		readErr = nil
	}
	// capped means the message ceiling cut this body short, so what was read is a
	// prefix of the real one rather than the whole part.
	if readErr != nil || int64(len(body)) > limits.PartBytes || capped.capped {
		return bodyContent{}
	}
	// Count the decoded body toward the message's occupancy. go-message has already decoded
	// the transfer encoding by this point, so len(body) is the decoded size §9.1 bounds.
	// Attachment bodies return above and are measured by the caller (the gateway's ingress adds
	// ListAttachments' sizes), so a part is never counted twice.
	result.DecodedBytes += int64(len(body))
	if !adopt {
		return bodyContent{}
	}
	// No charset conversion here on purpose. go-message decodes the body to UTF-8
	// while reading it, so the bytes above are already converted; running the
	// declared charset over them a second time reinterpreted UTF-8 as gb2312 and
	// turned every non-ASCII Chinese body into mojibake — the main path for QQ and
	// 163 mail. The one case it looked like it was handling, a charset go-message
	// cannot decode, it could not have fixed either: that decoder is the same one.
	// What is left as bytes that are not UTF-8 had no charset, or a wrong one, and readableText works out which.
	switch strings.ToLower(contentType) {
	case "text/plain", "":
		raw := normalizeLineEnds(readableText(string(body)))
		if result.RawText == "" {
			result.RawText = raw
		}
		return bodyContent{text: strings.TrimSpace(raw)}
	case "text/html":
		// A page with nothing on it must not stand in front of the plain text beside it.
		page := readableHTML(string(body))
		result.Marked = append(result.Marked, markedUp(page)...)
		if cleaned := sanitizeHTML(page); showsSomething(cleaned) {
			return bodyContent{html: cleaned}
		}
	}
	return bodyContent{}
}

// isCalendarPart reports an iCalendar part by its type, or by an .ics name on a generic type.
func isCalendarPart(contentType, name string) bool {
	switch strings.ToLower(contentType) {
	case "text/calendar", "application/ics", "text/x-vcalendar":
		return true
	case "application/octet-stream", "":
		return strings.HasSuffix(strings.ToLower(strings.TrimSpace(name)), ".ics")
	}
	return false
}

// adoptCalendar keeps the first VCALENDAR the message carries, whole or not at all. It does not count toward
// DecodedBytes: an attachment's size is the caller's to measure, and an inline alternative never counted before.
func (result *Parsed) adoptCalendar(part *message.Entity, capped *cappedReader) {
	if result.Calendar != "" {
		return
	}
	body, err := io.ReadAll(io.LimitReader(part.Body, maxCalendarBytes+1))
	if err != nil || len(body) > maxCalendarBytes || capped.capped {
		return
	}
	text := strings.TrimPrefix(string(body), "\ufeff")
	head := text
	if len(head) > 4096 {
		head = head[:4096]
	}
	if !strings.Contains(strings.ToUpper(head), "BEGIN:VCALENDAR") {
		return
	}
	result.Calendar = readableText(calendarFold.ReplaceAllString(text, ""))
}

// calendarFold is a break that folds a long line. Some calendars fold by bytes, in the middle of a character (RFC 5545
// §3.1), so the lines are joined before anything looks at the characters. Some write two carriage returns.
var calendarFold = regexp.MustCompile(`\r*\n[ \t]`)

// cappedReader stops the source at a byte ceiling and records that it did. It hands
// over one byte past the ceiling so capped is exact: a message of precisely the
// ceiling's length is not reported as truncated.
type cappedReader struct {
	reader    io.Reader
	remaining int64
	capped    bool
}

func (r *cappedReader) Read(target []byte) (int, error) {
	if r.remaining <= 0 {
		r.capped = true
		return 0, io.EOF
	}
	if int64(len(target)) > r.remaining {
		target = target[:r.remaining]
	}
	read, err := r.reader.Read(target)
	r.remaining -= int64(read)
	return read, err
}

// sanitizeHTML is not given a nesting ceiling of its own. golang.org/x/net/html
// tokenises rather than building a tree, and bluemonday walks the same stream, so
// cost is linear in the input: 100 000 nested <div>s (1.1 MB) took 39 ms. A
// quadratic walk would be TestSanitizeHTMLIsLinearInNestingDepth's job to catch.
//
// repairHTML comes first and is not part of the boundary: everything it writes goes through the policy.
func sanitizeHTML(input string) string {
	return blockRemoteImages(mailPolicy().Sanitize(repairHTML(input)))
}

// mailPolicy is built once: that compiles a good many expressions, and a finished policy may be used by many at a time.
var mailPolicy = sync.OnceValue(func() *bluemonday.Policy {
	policy := bluemonday.UGCPolicy()
	policy.AllowAttrs("class").OnElements("pre", "code")
	policy.AllowURLSchemes("cid")
	allowPresentationalLayout(policy)
	policy.AllowAttrs(quoteAttribute).Matching(quoteValue).OnElements("div", "blockquote")
	// Inline attachments arrive as data URIs, so the scheme cannot simply be dropped,
	// but allowing it outright also allows data:text/html on a link — script execution
	// the rest of the policy does not cover. bluemonday's own AllowDataURIImages is
	// not used because its allowlist includes svg+xml, and SVG carries script.
	policy.RequireParseableURLs(true)
	policy.AllowURLSchemeWithCustomPolicy("data", allowInlineRasterImage)
	policy.RequireNoFollowOnLinks(true)
	policy.RequireNoReferrerOnLinks(true)
	return policy
})

// layoutStyleProperties is the CSS allowlist for the style attribute. Mail is
// laid out almost entirely with nested tables plus inline style, so dropping the
// attribute outright collapsed every such message into unstyled rows with no
// padding, spacing or colour. Only typography, colour and box metrics are listed:
// position/z-index/transform would let a message escape its own flow. background /
// background-image may carry url() only so deferStyleBackgroundURLs can park the
// remote in data-nexusmail-remote-style-bg — newsletters such as Craft ship their
// content images that way, and dropping url() outright left permanent grey boxes.
// Every other property still rejects url() so a style cannot re-open a live fetch.
var layoutStyleProperties = []string{
	"color", "background", "background-color", "background-image", "font", "font-family", "font-size", "font-style",
	"font-weight", "font-variant", "letter-spacing", "line-height", "text-align",
	"text-decoration", "text-indent", "text-transform", "vertical-align",
	"white-space", "word-break", "word-spacing", "overflow-wrap", "word-wrap",
	"direction", "unicode-bidi",
	"margin", "margin-top", "margin-right", "margin-bottom", "margin-left",
	"padding", "padding-top", "padding-right", "padding-bottom", "padding-left",
	"width", "min-width", "max-width", "height", "min-height", "max-height",
	"border", "border-top", "border-right", "border-bottom", "border-left",
	"border-color", "border-style", "border-width", "border-radius",
	"border-top-color", "border-right-color", "border-bottom-color", "border-left-color",
	"border-top-style", "border-right-style", "border-bottom-style", "border-left-style",
	"border-top-width", "border-right-width", "border-bottom-width", "border-left-width",
	"border-collapse", "border-spacing", "caption-side", "empty-cells", "table-layout",
	"display", "float", "clear", "box-sizing", "opacity", "list-style-type",
	"list-style-position", "text-overflow",
}

// styleHandlers is the library's own check of each allowed property's value, behind allowStyleValue.
var styleHandlers = func() map[string]func(string) bool {
	handlers := make(map[string]func(string) bool, len(layoutStyleProperties))
	for _, property := range layoutStyleProperties {
		handlers[property] = css.GetDefaultHandler(property)
	}
	return handlers
}()

// presentationalTableAttrs restores the pre-CSS table attributes. Mail written for
// broad client support carries the layout twice — once as style, once as these
// attributes — so keeping only one half still renders wrong in the other clients'
// dialect. Values stay bound to bluemonday's own numeric/enum matchers.
func allowPresentationalLayout(policy *bluemonday.Policy) {
	policy.AllowAttrs("cellpadding", "cellspacing", "border").Matching(bluemonday.Integer).OnElements("table")
	policy.AllowAttrs("align").Matching(bluemonday.CellAlign).OnElements("table")
	policy.AllowAttrs("bgcolor").Matching(cssColorValue).OnElements("table", "thead", "tbody", "tfoot", "tr", "td", "th")
	policy.AllowAttrs("width", "height").Matching(bluemonday.NumberOrPercent).OnElements("img", "table", "td", "th")
	// A white label is as often a <font> as a style. It is allowed bare as well: where the library drops the start tag
	// of one element, it also drops the first end tag of that name, and the colour of an inner <font> would run on.
	policy.AllowAttrs("color").Matching(cssColorValue).OnElements("font")
	policy.AllowAttrs("size").Matching(fontSize).OnElements("font")
	policy.AllowNoAttrs().OnElements("font")
	policy.AllowElements("center")
	// Blocks like any other. Dropped, they took the dark ground of a mail's header or footer with them.
	policy.AllowElements("header", "footer", "main", "nav", "address")
	// The library's own rule for alt refuses & ? : % and full-width punctuation, and a blocked picture is named by its
	// alt. Any character is safe there, the tokenizer escapes them.
	policy.AllowAttrs("alt").OnElements("img", "area")
	for property, library := range styleHandlers {
		policy.AllowStyles(property).MatchingHandler(func(value string) bool {
			return allowStyleValue(property, value, library)
		}).Globally()
	}
}

// remoteCSSURL matches url(...) in a style value. RE2 has no backreferences, so
// quotes are stripped from the capture in cssURLTarget rather than in the pattern.
var remoteCSSURL = regexp.MustCompile(`(?i)url\(\s*([^)]*?)\s*\)`)

func cssURLTarget(match string) string {
	inner := strings.TrimSpace(remoteCSSURL.FindStringSubmatch(match)[1])
	if len(inner) >= 2 {
		if (inner[0] == '\'' && inner[len(inner)-1] == '\'') || (inner[0] == '"' && inner[len(inner)-1] == '"') {
			return strings.TrimSpace(inner[1 : len(inner)-1])
		}
	}
	return inner
}

// allowStyleURL admits the address of one url() in a background. Remote http(s) URLs are accepted only so the later
// defer pass can park them; every other scheme but a picture carried by the message itself is refused.
func allowStyleURL(target string) bool {
	if isRemoteURL(target) || strings.HasPrefix(target, "cid:") {
		return true
	}
	opaque, isData := strings.CutPrefix(target, "data:")
	return isData && allowInlineRasterImage(&url.URL{Opaque: opaque})
}

// cssColorValue bounds bgcolor to a colour. bluemonday has no exported matcher for
// it, and Paragraph — the closest one — would also admit arbitrary prose. Browsers
// read the attribute without its # and with a semicolon after it, so both pass.
var cssColorValue = regexp.MustCompile(`(?i)^\s*(#?[0-9a-f]{3,8}|[a-z]+|rgba?\([0-9%,.\s]+\)|hsla?\([0-9%,.\s]+\))\s*;?\s*$`)

var fontSize = regexp.MustCompile(`^[+-]?[1-7]$`)

// inlineRasterImage matches the data URI payloads an embedded image legitimately
// uses. Raster only and base64 only: SVG is a document format that can carry script,
// and a non-base64 payload is a text body wearing an image label. The match is
// case-insensitive because RFC 2397 and RFC 2045 both define these halves that way,
// and a sender that capitalises either is still sending a valid inline image. It
// widens nothing: no capitalisation of svg+xml or text/html is in the alternation.
var inlineRasterImage = regexp.MustCompile(`(?i)^image/(gif|jpeg|png|webp);base64,`)

func allowInlineRasterImage(target *url.URL) bool {
	if target.RawQuery != "" || target.Fragment != "" {
		return false
	}
	prefix := inlineRasterImage.FindString(target.Opaque)
	if prefix == "" {
		return false
	}
	_, err := base64.StdEncoding.DecodeString(target.Opaque[len(prefix):])
	return err == nil
}

// blockRemoteImages keeps the sanitized URL available for an explicit UI opt-in
// without allowing the initial render to leak the user's IP or tracking token.
// It covers both <img src> and CSS background-image: the latter is how Craft and
// several other newsletters ship content art, and dropping those URLs at sanitize
// time left permanent empty boxes with no opt-in path. An address inside the
// reader's own network (leadsInside) is dropped: no opt-in is meant for that.
func blockRemoteImages(input string) string {
	tokenizer := html.NewTokenizer(strings.NewReader(input))
	var output strings.Builder
	for {
		tokenType := tokenizer.Next()
		if tokenType == html.ErrorToken {
			if errors.Is(tokenizer.Err(), io.EOF) {
				return output.String()
			}
			return input
		}
		token := tokenizer.Token()
		if tokenType == html.StartTagToken || tokenType == html.SelfClosingTagToken {
			isMedia := token.Data == "img" || token.Data == "source"
			hasStyle, colour := false, ""
			for _, attr := range token.Attr {
				switch attr.Key {
				case "style":
					hasStyle = true
				case "bgcolor":
					colour = attributeColour(attr.Val)
				}
			}
			if isMedia || hasStyle {
				remoteStyle := ""
				attrs := token.Attr[:0]
				for _, attr := range token.Attr {
					if isMedia && attr.Key == "srcset" {
						continue
					}
					if isMedia && attr.Key == "src" && isRemoteURL(attr.Val) {
						if leadsInside(attr.Val) {
							continue
						}
						attr.Key = "data-nexusmail-remote-src"
					}
					if attr.Key == "style" {
						cleaned, remote := deferStyleBackgroundURLs(attr.Val, colour)
						remoteStyle = remote
						if cleaned == "" {
							continue
						}
						attr.Val = cleaned
					}
					attrs = append(attrs, attr)
				}
				if remoteStyle != "" {
					attrs = append(attrs, html.Attribute{Key: "data-nexusmail-remote-style-bg", Val: remoteStyle})
				}
				token.Attr = attrs
			}
		}
		output.WriteString(token.String())
	}
}

// deferStyleBackgroundURLs strips remote url() out of a style value and returns
// the URLs separately. Multiple layers are joined with ||| so the client can
// restore a stacked background. cid: and data:image raster URLs stay in the live
// style — they are local to the message and not a tracking fetch. Only the last
// background counts, as in a browser: a picture that a later declaration takes
// away must not come back on top of it when images are allowed.
//
// The style is read again rather than searched for url(: the cleaner judges a
// value with its escapes read and writes it as it came, so \75rl('https://…')
// and a url('https://… nobody closed would pass a search and load on render.
// splitDeclarations drops the one and closes the other.
//
// A background left without a value goes with its picture. What a shorthand says
// besides stays, and with it the element's own colour, which the shorthand resets:
// it is all the text has to stand on until the picture is loaded.
func deferStyleBackgroundURLs(style, colour string) (string, string) {
	if !strings.Contains(strings.ToLower(style), "url(") && !strings.Contains(style, `\`) {
		return style, ""
	}
	var kept, remotes []string
	for _, one := range splitDeclarations(style) {
		if one.property == "background" || one.property == "background-image" {
			remotes = nil
		}
		if !strings.Contains(strings.ToLower(one.value), "url(") {
			if one.property == "background-color" || one.property == "background" && cssColorValue.MatchString(one.value) {
				colour = one.value
			}
			kept = append(kept, one.property+": "+one.value)
			continue
		}
		parked := false
		rest := mapPictures(one.value, func(picture, address string) string {
			if isRemoteURL(address) {
				if parked = true; !leadsInside(address) {
					remotes = append(remotes, address)
				}
				return ""
			}
			if allowStyleURL(strings.ToLower(address)) {
				return picture
			}
			return ""
		})
		if rest == "" {
			continue
		}
		kept = append(kept, one.property+": "+rest)
		if parked && colour != "" && one.property == "background" && !namesPaint(rest) {
			kept = append(kept, "background-color: "+colour)
		}
	}
	return strings.Join(kept, "; "), strings.Join(remotes, "|||")
}

// isRemoteURL reports whether a browser would fetch value from the network. It has
// to agree with the browser's URL parser, not with the usual spelling: under the
// WHATWG URL standard tabs and newlines are dropped anywhere, a backslash is a slash
// in an http(s) URL, and "http:host/x" resolves to http://host/x against a base of
// any other scheme. A prefix check for "http://" therefore let "http:host/x" and
// "https:\\host/x" fetch on render. Any http(s) scheme counts, whatever follows the
// colon — the cost of deferring the rare same-origin spelling is one click — and so
// does anything that starts with two slashes in either direction.
func isRemoteURL(value string) bool {
	value = strings.TrimFunc(value, func(r rune) bool { return r <= ' ' || unicode.IsSpace(r) })
	value = strings.ToLower(urlNoise.Replace(value))
	return strings.HasPrefix(value, "http:") || strings.HasPrefix(value, "https:") || strings.HasPrefix(value, "//")
}

// urlNoise maps the characters the WHATWG parser ignores or reads as a slash.
var urlNoise = strings.NewReplacer("\t", "", "\n", "", "\r", "", `\`, "/")

// decodeHeader decodes the encoded words of a header value. Text that stands there as raw bytes is made readable
// (readableText), before the words are looked for and in them: some name another charset than they are in.
func decodeHeader(input string) string {
	input = readableText(input)
	decoder := &mime.WordDecoder{CharsetReader: messagecharset.Reader}
	decoded, err := decoder.DecodeHeader(input)
	if err != nil {
		return input
	}
	return readableText(decoded)
}

func parseAddressList(input string) ([]*mail.Address, error) {
	if strings.TrimSpace(input) == "" {
		return nil, nil
	}
	parser := &mail.AddressParser{WordDecoder: &mime.WordDecoder{CharsetReader: messagecharset.Reader}}
	// The parser refuses a name with bytes that are not UTF-8, and the message would have no sender.
	list, err := parser.ParseList(readableText(input))
	for _, address := range list {
		// Many Chinese senders put the encoded word inside quotes ("=?utf-8?B?...?=" <a@b>). RFC 2047 says that is
		// literal text and the parser keeps it, but every mail client shows the name it stands for.
		if strings.Contains(address.Name, "=?") || !utf8.ValidString(address.Name) {
			address.Name = decodeHeader(address.Name)
		}
	}
	return list, err
}

// DecodeHeaderText decodes the RFC 2047 encoded words in header text.
func DecodeHeaderText(input string) string { return decodeHeader(input) }

func normalizeLineEnds(input string) string {
	input = strings.ReplaceAll(input, "\r\n", "\n")
	return strings.ReplaceAll(input, "\r", "\n")
}

func snippet(input string, maxRunes int) string {
	input = strings.Join(strings.Fields(input), " ")
	if utf8.RuneCountInString(input) <= maxRunes {
		return input
	}
	runes := []rune(input)
	return string(runes[:maxRunes]) + "…"
}
