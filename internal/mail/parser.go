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
}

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
	entity, err := message.Read(capped)
	// An unrecognised charset is advisory: go-message still returns a usable entity
	// whose bodies read as raw bytes. Treating it as fatal threw away the whole
	// message — headers, attachments and all — over a label we could not decode, so
	// mail tagged with any charset outside x/text's index simply vanished.
	//
	// No nil check on entity: Read returns nil only when reading the header itself
	// failed, which is exactly this branch; otherwise it forwards message.New, which
	// always returns an entity. So a nil here is unreachable rather than unchecked.
	if err != nil && !message.IsUnknownCharset(err) {
		return Parsed{}, &ParseError{Stage: "header", err: fmt.Errorf("create MIME reader: %w", err)}
	}
	result := Parsed{
		Subject:    decodeHeader(entity.Header.Get("Subject")),
		MessageID:  strings.TrimSpace(entity.Header.Get("Message-Id")),
		InReplyTo:  strings.TrimSpace(entity.Header.Get("In-Reply-To")),
		References: strings.Fields(entity.Header.Get("References")),
	}
	result.From, _ = parseAddressList(entity.Header.Get("From"))
	result.ReplyTo, _ = parseAddressList(entity.Header.Get("Reply-To"))
	result.To, _ = parseAddressList(entity.Header.Get("To"))
	result.CC, _ = parseAddressList(entity.Header.Get("Cc"))
	result.BCC, _ = parseAddressList(entity.Header.Get("Bcc"))

	// The descent is explicit rather than go-message's mail.Reader because that
	// reader has no depth limit and no way to impose one: it pushes every nested
	// multipart onto its stack unconditionally.
	readers := []message.MultipartReader{}
	if root := entity.MultipartReader(); root != nil {
		readers = append(readers, root)
	} else {
		result.adoptTextPart(entity, capped, limits)
	}
	for len(readers) > 0 {
		part, err := readers[len(readers)-1].NextPart()
		if errors.Is(err, io.EOF) {
			readers = readers[:len(readers)-1]
			continue
		}
		// Same advisory error, same reasoning as at Read, but here the blast radius
		// was every part after the bad one: go-message hands back a readable part
		// alongside the error and keeps iterating, so aborting cost the reader a
		// legible HTML alternative because one part carried a charset label we do not
		// know. A nil part is likewise unreachable — NextPart dereferences it before
		// returning, so it pairs nil only with EOF or a hard error, and both are
		// handled here.
		if err != nil && !message.IsUnknownCharset(err) {
			// A message cut off at the ceiling is reported by the multipart reader as a
			// structural error, which it is — but the truncation is ours, so what was
			// already parsed is returned instead of discarded.
			if capped.capped {
				break
			}
			return result, &ParseError{Stage: "part", err: fmt.Errorf("read MIME part: %w", err)}
		}
		if inner := part.MultipartReader(); inner != nil {
			if len(readers) >= maxParsedMIMEDepth {
				// Not descending leaves this part's body unread; the enclosing reader
				// drains it while scanning for its own next boundary, so the walk stays
				// correct and the deeper layers cost one pass instead of one per level.
				continue
			}
			readers = append(readers, inner)
			continue
		}
		result.adoptTextPart(part, capped, limits)
	}
	if result.Text == "" && result.HTML != "" {
		result.Text = strings.TrimSpace(bluemonday.StrictPolicy().Sanitize(result.HTML))
	}
	result.Snippet = snippet(result.Text, 240)
	return result, nil
}

// adoptTextPart takes one leaf part's body as the message text or HTML if that slot
// is still empty.
func (result *Parsed) adoptTextPart(part *message.Entity, capped *cappedReader, limits Limits) {
	contentType, params, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
	disposition, dispositionParams, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	// An attachment's body is never read here: it is fetched on demand by part path,
	// and slurping it would both hold megabytes in memory and let a text/plain
	// attachment stand in for the message body.
	if disposition == "attachment" || dispositionParams["filename"] != "" || params["name"] != "" {
		return
	}
	limited := io.LimitReader(part.Body, limits.PartBytes+1)
	body, readErr := io.ReadAll(limited)
	// capped means the message ceiling cut this body short, so what was read is a
	// prefix of the real one rather than the whole part.
	if readErr != nil || int64(len(body)) > limits.PartBytes || capped.capped {
		return
	}
	// Count the decoded body toward the message's occupancy. go-message has already decoded
	// the transfer encoding by this point, so len(body) is the decoded size §9.1 bounds.
	// Attachment bodies return above and are measured by the caller (the gateway's ingress adds
	// ListAttachments' sizes), so a part is never counted twice.
	result.DecodedBytes += int64(len(body))
	// No charset conversion here on purpose. go-message decodes the body to UTF-8
	// while reading it, so the bytes above are already converted; running the
	// declared charset over them a second time reinterpreted UTF-8 as gb2312 and
	// turned every non-ASCII Chinese body into mojibake — the main path for QQ and
	// 163 mail. The one case it looked like it was handling, a charset go-message
	// cannot decode, it could not have fixed either: that decoder is the same one.
	switch strings.ToLower(contentType) {
	case "text/plain", "":
		if result.Text == "" {
			result.Text = normalizeText(string(body))
		}
	case "text/html":
		if result.HTML == "" {
			result.HTML = sanitizeHTML(string(body))
		}
	}
}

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
func sanitizeHTML(input string) string {
	policy := bluemonday.UGCPolicy()
	policy.AllowAttrs("class").OnElements("pre", "code")
	policy.AllowURLSchemes("cid")
	allowPresentationalLayout(policy)
	// Inline attachments arrive as data URIs, so the scheme cannot simply be dropped,
	// but allowing it outright also allows data:text/html on a link — script execution
	// the rest of the policy does not cover. bluemonday's own AllowDataURIImages is
	// not used because its allowlist includes svg+xml, and SVG carries script.
	policy.RequireParseableURLs(true)
	policy.AllowURLSchemeWithCustomPolicy("data", allowInlineRasterImage)
	policy.RequireNoFollowOnLinks(true)
	policy.RequireNoReferrerOnLinks(true)
	return blockRemoteImages(policy.Sanitize(input))
}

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

// presentationalTableAttrs restores the pre-CSS table attributes. Mail written for
// broad client support carries the layout twice — once as style, once as these
// attributes — so keeping only one half still renders wrong in the other clients'
// dialect. Values stay bound to bluemonday's own numeric/enum matchers.
func allowPresentationalLayout(policy *bluemonday.Policy) {
	policy.AllowAttrs("cellpadding", "cellspacing", "border").Matching(bluemonday.Integer).OnElements("table")
	policy.AllowAttrs("align").Matching(bluemonday.CellAlign).OnElements("table")
	policy.AllowAttrs("bgcolor").Matching(cssColorValue).OnElements("table", "thead", "tbody", "tfoot", "tr", "td", "th")
	policy.AllowAttrs("width", "height").Matching(bluemonday.NumberOrPercent).OnElements("img", "table", "td", "th")
	for _, property := range layoutStyleProperties {
		property := property
		handler := css.GetDefaultHandler(property)
		policy.AllowStyles(property).MatchingHandler(func(value string) bool {
			// bluemonday lowercases the value and expands CSS unicode escapes before
			// the handler runs, so a literal check catches url\28 as well as url(.
			if !strings.Contains(value, "url(") {
				return handler(value)
			}
			if property != "background" && property != "background-image" {
				return false
			}
			return allowStyleURLValue(value)
		}).Globally()
	}
}

// remoteCSSURL matches url(...) in a style value. RE2 has no backreferences, so
// quotes are stripped from the capture in cssURLTarget rather than in the pattern.
var remoteCSSURL = regexp.MustCompile(`(?i)url\(\s*([^)]+?)\s*\)`)

func cssURLTarget(inner string) string {
	inner = strings.TrimSpace(inner)
	if len(inner) >= 2 {
		if (inner[0] == '\'' && inner[len(inner)-1] == '\'') || (inner[0] == '"' && inner[len(inner)-1] == '"') {
			return inner[1 : len(inner)-1]
		}
	}
	return inner
}

// allowStyleURLValue admits a background / background-image value that carries
// url(). Remote http(s) URLs are accepted only so the later defer pass can park
// them; javascript/behavior/expression and non-image schemes stay rejected.
func allowStyleURLValue(value string) bool {
	lower := strings.ToLower(value)
	for _, bad := range []string{"javascript:", "behavior:", "expression(", "vbscript:", "data:text/html"} {
		if strings.Contains(lower, bad) {
			return false
		}
	}
	for _, match := range remoteCSSURL.FindAllStringSubmatch(value, -1) {
		if len(match) < 2 {
			continue
		}
		target := strings.TrimSpace(cssURLTarget(match[1]))
		targetLower := strings.ToLower(target)
		if isRemoteURL(target) || strings.HasPrefix(targetLower, "cid:") {
			continue
		}
		if strings.HasPrefix(targetLower, "data:image/") {
			opaque := strings.TrimPrefix(targetLower, "data:")
			if allowInlineRasterImage(&url.URL{Opaque: opaque}) {
				continue
			}
		}
		return false
	}
	return true
}

// cssColorValue bounds bgcolor to a colour. bluemonday has no exported matcher for
// it, and Paragraph — the closest one — would also admit arbitrary prose.
var cssColorValue = regexp.MustCompile(`(?i)^(#[0-9a-f]{3,8}|[a-z]+|rgba?\([0-9%,.\s]+\)|hsla?\([0-9%,.\s]+\))$`)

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
// time left permanent empty boxes with no opt-in path.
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
			hasStyle := false
			for _, attr := range token.Attr {
				if attr.Key == "style" {
					hasStyle = true
					break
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
						attr.Key = "data-nexusmail-remote-src"
					}
					if attr.Key == "style" {
						cleaned, remote := deferStyleBackgroundURLs(attr.Val)
						attr.Val = cleaned
						remoteStyle = remote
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
// style — they are local to the message and not a tracking fetch.
func deferStyleBackgroundURLs(style string) (string, string) {
	if style == "" || !strings.Contains(strings.ToLower(style), "url(") {
		return style, ""
	}
	var remotes []string
	cleaned := remoteCSSURL.ReplaceAllStringFunc(style, func(match string) string {
		sub := remoteCSSURL.FindStringSubmatch(match)
		if len(sub) < 2 {
			return ""
		}
		target := strings.TrimSpace(cssURLTarget(sub[1]))
		targetLower := strings.ToLower(target)
		if isRemoteURL(target) {
			remotes = append(remotes, target)
			return ""
		}
		if strings.HasPrefix(targetLower, "cid:") || strings.HasPrefix(targetLower, "data:image/") {
			return match
		}
		return ""
	})
	cleaned = regexp.MustCompile(`url\(\s*\)`).ReplaceAllString(cleaned, "")
	cleaned = regexp.MustCompile(`;\s*;+`).ReplaceAllString(cleaned, ";")
	cleaned = strings.TrimSpace(cleaned)
	cleaned = strings.Trim(cleaned, ";")
	cleaned = strings.TrimSpace(cleaned)
	return cleaned, strings.Join(remotes, "|||")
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

func decodeHeader(input string) string {
	decoder := &mime.WordDecoder{CharsetReader: messagecharset.Reader}
	decoded, err := decoder.DecodeHeader(input)
	if err != nil {
		return input
	}
	return decoded
}

func parseAddressList(input string) ([]*mail.Address, error) {
	if strings.TrimSpace(input) == "" {
		return nil, nil
	}
	parser := &mail.AddressParser{WordDecoder: &mime.WordDecoder{CharsetReader: messagecharset.Reader}}
	list, err := parser.ParseList(input)
	for _, address := range list {
		// Many Chinese senders put the encoded word inside quotes ("=?utf-8?B?...?=" <a@b>). RFC 2047 says that is
		// literal text and the parser keeps it, but every mail client shows the name it stands for.
		if strings.Contains(address.Name, "=?") {
			address.Name = decodeHeader(address.Name)
		}
	}
	return list, err
}

// DecodeHeaderText decodes the RFC 2047 encoded words in header text.
func DecodeHeaderText(input string) string { return decodeHeader(input) }

func normalizeText(input string) string {
	input = strings.ReplaceAll(input, "\r\n", "\n")
	input = strings.ReplaceAll(input, "\r", "\n")
	return strings.TrimSpace(input)
}

func snippet(input string, maxRunes int) string {
	input = strings.Join(strings.Fields(input), " ")
	if utf8.RuneCountInString(input) <= maxRunes {
		return input
	}
	runes := []rune(input)
	return string(runes[:maxRunes]) + "…"
}
