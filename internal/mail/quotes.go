package mail

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/net/html"
)

// quoteAttribute marks the history a reply quotes, in the cleaned HTML of every body. Mail programs mark it with a class,
// an id or a type of their own, which the cleaner drops with every other one; repairHTML reads those and writes this in
// their place, on the outermost element only:
//
//   - quoteWithin on a <div> or <blockquote> that holds the history and nothing else;
//   - quoteOnward on Outlook's header, which stands before the history: all that follows it in the body is quoted.
//
// Gmail and Proton put one <div> round the whole quote, and what somebody answers between two quoted paragraphs stands in it
// too. There the line that says who wrote when is marked, and each <blockquote>, but not the <div> (quoteBlock).
//
// Mail that is passed on is not marked, because what was forwarded is what the mail is about. Outlook writes a forward
// and a reply alike, so who reads quoteOnward also asks isForwardSubject.
//
// It is a hint for reading and not a statement about who wrote what: a sender can bring it about by writing gmail_quote.
// The attribute itself cannot be written by one (repairHTML takes it out of what arrives), its value is one of the two
// words, and nothing in the page acts on it. What it marks is left where it is and stays readable.
const (
	quoteAttribute = "data-nexusmail-quote"
	quoteWithin    = "reply"
	quoteOnward    = "tail"
	// quoteAround is what quoteKind says of a <div> that a quoteBlock is made for. It is never written.
	quoteAround = "around"
)

var quoteValue = regexp.MustCompile(`^(?:` + quoteWithin + `|` + quoteOnward + `)$`)

// worthQuoteSurvey is whether a body may hold an element that quoteKind knows.
var worthQuoteSurvey = regexp.MustCompile(`(?i)gmail_quote|yahoo_quoted|protonmail_quote|isreplycontent|moz-cite-prefix|divrplyfwdmsg|appendonsend|<blockquote[^>]*cite`)

// quoteKind is how an element marks quoted history in the program that wrote it, or "": Gmail, Yahoo, Proton, NetEase,
// Thunderbird's line above the quote, Outlook, and the <blockquote type="cite"> of Apple Mail and many others. A plain
// <blockquote> is a pull quote. Outlook puts "x_" before the names in what it quotes itself.
func quoteKind(token html.Token) string {
	if token.Data != "div" && token.Data != "blockquote" {
		return ""
	}
	for _, attribute := range token.Attr {
		switch attribute.Key {
		case "type":
			if token.Data == "blockquote" && strings.EqualFold(strings.TrimSpace(attribute.Val), "cite") {
				return quoteWithin
			}
		case "class":
			for _, class := range strings.Fields(attribute.Val) {
				switch withoutOutlookPrefix(class) {
				case "gmail_quote", "gmail_quote_container", "protonmail_quote":
					if token.Data == "div" {
						return quoteAround
					}
					return quoteWithin
				case "yahoo_quoted", "isreplycontent", "moz-cite-prefix":
					return quoteWithin
				}
			}
		case "id":
			switch id := withoutOutlookPrefix(strings.TrimSpace(attribute.Val)); {
			case id == "divrplyfwdmsg", id == "appendonsend":
				return quoteOnward
			case id == "isreplycontent", strings.HasPrefix(id, "yahoo_quoted"):
				return quoteWithin
			}
		}
	}
	return ""
}

// quoteBlock is a <div> that Gmail or Proton put round a quote: the line that says who wrote when, the quote in one
// <blockquote> or, where somebody answered inside it, in several, and the answers between those.
//
// Whether it is written like that shows only at its first <blockquote>, long after its own tag was written. What is to be
// marked is therefore noted with its place in the output, and repairPass.marked puts it in at the end. One that is written
// otherwise holds the history and nothing else, as far as can be told, and is marked itself.
type quoteBlock struct {
	// tagEnd is the end of its start tag, before the bracket, and start what follows the tag.
	tagEnd, start int
	// lineEnd is where its first <blockquote> begins, when words stand before that; otherwise zero.
	lineEnd int
	// settled is set at the first <blockquote>, and apart with it where only the line about who wrote when stands before it.
	settled, apart bool
}

// maxQuoteHeadBytes is how much markup the line above a quote may take. The longest known are a few hundred bytes.
const maxQuoteHeadBytes = 4 << 10

// quoteMark decides what the start tag of an element quoteKind knows is marked with, or "", and notes on the element what
// that says of all that stands in it. holds is what surveyQuotes made of it.
func (p *repairPass) quoteMark(element *openElement, token html.Token, kind string, holds bool) string {
	block := element.block
	switch {
	case element.quoted || block != nil && block.settled && !block.apart:
		return ""
	case block != nil && token.Data == "blockquote":
		// holds is not asked: a forwarded letter that a reply quotes is history like any other.
		if !block.settled {
			p.settle(block)
		}
		if !block.apart {
			return ""
		}
		kind = quoteWithin
	case !holds || block != nil && (!block.settled || kind == quoteOnward):
		return ""
	case kind == quoteAround:
		element.block, element.opensBlock = &quoteBlock{}, true
		p.blocks = append(p.blocks, element.block)
		return ""
	}
	element.quoted = true
	return kind
}

// settle looks at what stands in a block before its first <blockquote>, which is about to be written. More than one line is
// a letter that begins there, and the <blockquote> is the older one it quotes.
func (p *repairPass) settle(block *quoteBlock) {
	block.settled = true
	parent, above := p.open[len(p.open)-1], p.output.String()[block.start:]
	if !parent.opensBlock || parent.block != block || len(above) > maxQuoteHeadBytes {
		return
	}
	lines := shownLines(above, 3)
	if len(lines) > 1 && startsQuotedTail(lines[0]) && !isAttribution(strings.ToLower(strings.TrimSpace(lines[0]))) {
		// Proton writes "-------- Original Message --------" over it.
		lines = lines[1:]
	}
	block.apart = len(lines) <= 1
	if block.apart && len(lines) == 1 {
		block.lineEnd = p.output.Len()
	}
}

// marked is the output with the marks of the blocks in it.
func (p *repairPass) marked() string {
	output := p.output.String()
	if len(p.blocks) == 0 {
		return output
	}
	const mark = " " + quoteAttribute + `="` + quoteWithin + `"`
	var result strings.Builder
	result.Grow(len(output) + len(p.blocks)*2*len(mark))
	written := 0
	insert := func(at int, text string) {
		result.WriteString(output[written:at])
		result.WriteString(text)
		written = at
	}
	// None of them stands in another before that one is settled, so their places come in order.
	for _, block := range p.blocks {
		switch {
		case !block.apart:
			insert(block.tagEnd, mark)
		case block.lineEnd > 0:
			insert(block.start, "<div"+mark+">")
			insert(block.lineEnd, "</div>")
		}
	}
	result.WriteString(output[written:])
	return result.String()
}

// shownLines is the text of a piece of a page line by line, as many as limit of them.
func shownLines(page string, limit int) []string {
	var lines []string
	ended, unseen := true, false
	tokenizer := html.NewTokenizer(strings.NewReader(page))
	for {
		kind := tokenizer.Next()
		switch kind {
		case html.ErrorToken:
			return lines
		case html.TextToken:
			words := string(tokenizer.Text())
			if unseen || strings.TrimSpace(words) == "" {
				continue
			}
			if ended {
				if len(lines) == limit {
					return lines
				}
				lines, ended = append(lines, ""), false
			}
			lines[len(lines)-1] += words
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := tokenizer.TagName()
			tag := string(name)
			unseen = kind == html.StartTagToken && (tag == "style" || tag == "script" || tag == "title")
			// A <span> ends a line only for the codes, which must not run together.
			ended = ended || htmlBlockTags[tag] && tag != "span"
		}
	}
}

func withoutOutlookPrefix(name string) string {
	name = strings.ToLower(name)
	for strings.HasPrefix(name, "x_") {
		name = name[len("x_"):]
	}
	return name
}

// surveyQuotes decides for each element quoteKind knows, in the order of their start tags, whether it holds a reply's
// history. A forward looks the same to begin with, and says so in the first words inside or the last ones before.
func surveyQuotes(input string) []bool {
	if !worthQuoteSurvey.MatchString(input) {
		return nil
	}
	var quotes []bool
	// decided is how many of them have seen their first words.
	decided := 0
	before := ""
	unseen := false
	tokenizer := html.NewTokenizer(strings.NewReader(input))
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			return quotes
		case html.TextToken:
			words := tokenizer.Text()
			line := string(words[:min(len(words), maxQuoteLineBytes)])
			if unseen || strings.TrimSpace(line) == "" {
				continue
			}
			if decided < len(quotes) && (beginsForward(line) || namesForward(before)) {
				for i := decided; i < len(quotes); i++ {
					quotes[i] = false
				}
			}
			decided = len(quotes)
			before = line
		case html.StartTagToken, html.SelfClosingTagToken:
			token := tokenizer.Token()
			unseen = token.Data == "style" || token.Data == "script" || token.Data == "title"
			if quoteKind(token) != "" {
				quotes = append(quotes, true)
			}
		case html.EndTagToken:
			unseen = false
		}
	}
}

// maxQuoteLineBytes is the longest line taken for one a mail program wrote between two letters.
const maxQuoteLineBytes = 900

// forwardWords is what the line above a forwarded letter says, in the languages the app speaks.
var forwardWords = []string{
	"forwarded message", "forwarded mail", "forwarded email", "转发的邮件", "转发邮件", "轉寄", "轉發", "転送", "전달",
	"weitergeleitet", "transféré", "réexpédié", "reenviado", "encaminhada", "encaminhado", "inoltrato",
}

func namesForward(line string) bool {
	lower := strings.ToLower(line)
	return slices.ContainsFunc(forwardWords, func(words string) bool { return strings.Contains(lower, words) })
}

// beginsForward reports the first line of a forwarded letter. Gmail's rule is a run of dashes in every language, and its
// replies never begin with one.
func beginsForward(line string) bool {
	return namesForward(line) || strings.HasPrefix(strings.TrimSpace(line), "-----") && !startsQuotedTail(line)
}

var forwardSubject = regexp.MustCompile(`(?i)^\s*(?:(?:\[[^\]]*\]|【[^】]*】)\s*)*(?:fwd?|wg|tr|rv|enc|i|转发|转寄|轉寄|轉發|転送|전달)\s*[:：]`)

// isForwardSubject reports the subject of mail that was passed on. "Re: Fwd:" is an answer.
func isForwardSubject(subject string) bool { return forwardSubject.MatchString(subject) }

var (
	quoteRules = []string{
		"original message", "原始邮件", "原始郵件", "回复的原邮件", "元のメッセージ", "원본 메시지", "ursprüngliche nachricht", "message d'origine",
	}
	attributionEnds = []string{
		"wrote:", "写道：", "写道:", "寫道：", "寫道:", "schrieb:", "a écrit :", "a écrit:", "escribió:", "escreveu:",
		"のメッセージ:", "님이 작성:",
	}
)

// startsQuotedTail reports the line a reply's history begins with: a client's "Original Message" rule, or its
// "… wrote:". These are the rules of MailTranslationText in the app.
func startsQuotedTail(line string) bool {
	line = strings.TrimSpace(line)
	if line == "" || len(line) > maxQuoteLineBytes {
		return false
	}
	lower := strings.ToLower(line)
	if line[0] == '-' || line[0] == '_' {
		if slices.ContainsFunc(quoteRules, func(words string) bool { return strings.Contains(lower, words) }) {
			return true
		}
	}
	return isAttribution(lower)
}

// isAttribution reports "On …, A <a@example.com> wrote:". It names when or who: "As she wrote:" in the middle of a letter
// is not one.
func isAttribution(lower string) bool {
	return (strings.Contains(lower, "@") || strings.ContainsFunc(lower, unicode.IsNumber)) &&
		slices.ContainsFunc(attributionEnds, func(end string) bool { return strings.HasSuffix(lower, end) })
}

// splitQuotedLines is plain text and the history it quotes, apart: the lines behind a ">", and all that follows an
// "Original Message" rule or an attribution. Lines behind a ">" after the attribution are the whole quote, and what
// follows them is the answer of someone who writes below.
func splitQuotedLines(text string) (own, quoted string) {
	var written, history strings.Builder
	attributed := false
	for len(text) > 0 {
		line, rest, found := strings.Cut(text, "\n")
		trimmed := strings.TrimSpace(line)
		output := &history
		switch {
		case strings.HasPrefix(trimmed, ">"):
			attributed = false
		case trimmed != "" && attributed, startsQuotedTail(trimmed) && !isAttribution(strings.ToLower(trimmed)):
			history.WriteString(text)
			return written.String(), history.String()
		case startsQuotedTail(trimmed):
			attributed = true
		default:
			output = &written
		}
		output.WriteString(line)
		if found {
			output.WriteByte('\n')
		}
		text = rest
	}
	return written.String(), history.String()
}

// splitQuotes is htmlToText of cleaned HTML, what its writer wrote and the history it quotes apart.
func splitQuotes(cleaned string) (own, quoted string) {
	if !strings.Contains(cleaned, quoteAttribute) {
		return splitQuotedLines(htmlToText(cleaned))
	}
	own, marked := flattenHTML(cleaned, true)
	own, quoted = splitQuotedLines(own)
	return own, marked + "\n" + quoted
}

// ownText is htmlToText of cleaned HTML without the history a reply quotes.
func ownText(cleaned string) string {
	own, _ := splitQuotes(cleaned)
	return own
}

// textForCodes is what a one-time code is looked for in: the body's own words, from its HTML and from its text. A
// reply repeats the code it answers, which would pop up again as a new one. Everything is kept of mail that was passed
// on, and where nothing but the quote is there.
func textForCodes(subject, text, cleaned string) (fromHTML, fromText string) {
	allHTML := htmlToText(cleaned)
	if isForwardSubject(subject) {
		return allHTML, text
	}
	fromHTML = ownText(cleaned)
	fromText, _ = splitQuotedLines(text)
	if strings.TrimSpace(fromHTML) == "" && strings.TrimSpace(fromText) == "" {
		return allHTML, text
	}
	if len(fromHTML) < len(allHTML) && fromText == text {
		// The text of a message without a text part is its HTML without the tags, quotes and all, and tells nothing apart.
		fromText = ""
	}
	return fromHTML, fromText
}

// maxCodesToHide bounds CodesToHide: each letter in the history has a code or none.
const maxCodesToHide = 8

// CodesToHide are the codes a message holds beside offered, the one DetectOTP reports of it. A code in the history a reply
// quotes is not to be offered again, but it may still be good, so it must not leave the device with the text either. That
// takes all of them and not the likeliest: of two letters in the history the newer one's code is the one that still works.
// Nor may one that DetectOTP is not sure of (codesBelowTheirWords). They are for that alone: nothing may offer them to anyone.
func CodesToHide(subject, text, htmlBody, offered string) []string {
	_, quotedHTML := splitQuotes(htmlBody)
	_, quotedText := splitQuotedLines(text)
	quotes := strings.TrimSpace(quotedHTML) != "" || strings.TrimSpace(quotedText) != ""
	segments := codeSegments(subject, htmlToText(htmlBody), text)
	if quotes && (len(htmlBody) > maxOTPScanBytes || len(text) > maxOTPScanBytes) {
		// The history can begin where the scan of the whole has ended.
		segments = append(segments, codeSegments(quotedHTML, quotedText)...)
	}
	var codes []string
	for _, segment := range segments {
		found := codesBelowTheirWords(segment)
		if quotes { // DetectOTP has seen the rest
			found = append(codesInSegment(segment), found...)
		}
		for _, code := range found {
			if len(codes) < maxCodesToHide && code != offered && !slices.Contains(codes, code) {
				codes = append(codes, code)
			}
		}
	}
	return codes
}

var addressInText = regexp.MustCompile(`(?i)(?:https?://|\bwww\.)[!-;=?-~]+|[a-z0-9._%+-]+@[a-z0-9-]+(?:\.[a-z0-9-]+)+`)

// codeScan is text as the code extractors read it: web and mail addresses taken out, whose digits are no codes
// ("/answer/185833", 10000@qq.com), and full-width letters and digits, which some mail from Taiwan and Japan prints the
// code in, written the way a field takes them.
func codeScan(text string) string {
	text = truncateUTF8(strings.TrimSpace(text), 4*maxOTPScanBytes)
	return strings.Map(func(r rune) rune {
		if r >= '０' && r <= '９' || r >= 'Ａ' && r <= 'Ｚ' || r >= 'ａ' && r <= 'ｚ' {
			return r - '０' + '0'
		}
		return r
	}, addressInText.ReplaceAllString(text, " "))
}
