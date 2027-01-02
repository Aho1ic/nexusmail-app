package mail

import (
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/html"
)

// earlierAttribute is on the <details> that FoldEarlier puts round the history. Its value is how many letters are in it, or "" where
// that cannot be told. What the fold says is the reader's to write, so that no words come into the page that nobody sent: a search,
// a translation and an AI read what the page holds.
const earlierAttribute = "data-nexusmail-earlier"

// leastEarlierLines is how much history is worth a fold: "On … wrote:" and one line under it are no longer than the fold itself.
const leastEarlierLines = 3

// maxOwnWords is how much of the letter itself is looked through for words that point into the quote. Nobody answers at such length.
const maxOwnWords = 64 << 10

// FoldEarlier puts the history a reply quotes into one closed <details>, where nothing of the reply's own is inside.
// cleaned is the cleaner's output with its quoteAttribute marks. It is returned unchanged when in doubt: a letter that is not
// folded is long, one that is folded wrongly hides what somebody wrote.
//
// It is unchanged where somebody answered between two pieces of the quote, since the answers need their questions; where the
// letter would be empty without the quote; where its own words point into the quote; where something in the letter it answers is red or
// marked with a colour, as answers are that are typed into it; for mail that was passed on; where nothing says that the quote is a
// letter; and where the elements are written so that a browser may read them otherwise than this does.
//
// A quote whose element has an end leaves what comes after it in sight, a company's footer for one. Outlook's header and an
// "Original Message" rule only say where the history begins, so everything to the end of what they stand in goes with it. That header
// has to be one that can be read: beside one in a language nobody here knows, the words that point to it could not be read either.
//
// Like the marks it is a help for reading. A sender can bring a fold about, and what is in it is one tap away.
func FoldEarlier(cleaned, subject string) string {
	if isForwardSubject(subject) || !worthFolding.MatchString(cleaned) {
		return cleaned
	}
	page, ok := outline(cleaned)
	if !ok {
		return cleaned
	}
	earlier, ok := page.earlier()
	if !ok || !page.mayFold(earlier) {
		return cleaned
	}
	heads := page.headsIn(earlier)
	if earlier.endless && !heads.known[0] || heads.count == 0 && !replySubject.MatchString(subject) || page.isWrittenInto(earlier, heads) {
		return cleaned
	}
	letters := ""
	if heads.isCertain {
		letters = strconv.Itoa(heads.count)
	}
	return cleaned[:earlier.start] + `<details ` + earlierAttribute + `="` + letters + `"><summary></summary>` +
		cleaned[earlier.start:earlier.end] + `</details>` + cleaned[earlier.end:]
}

// worthFolding is whether a page may hold history: a mark, or the words of a quoteRule.
var worthFolding = regexp.MustCompile(quoteAttribute + `|(?i:original message|原始邮件|原始郵件|回复的原邮件|元のメッセージ|원본 메시지|ursprüngliche nachricht|message d[^ ]{1,6}origine)`)

// replySubject is that of an answer. It says that a quote is a letter where no line in it does: a passage of a contract may stand in the
// same <blockquote>.
var replySubject = regexp.MustCompile(`(?i)^\s*(?:(?:\[[^\]]*\]|【[^】]*】)\s*)*(?:re|r|ré|res|aw|antw|sv|vs|odp|rif|ynt|回复|回覆|答复|答覆|回信|返信|답장|회신)\s*(?:\[\d+\]|\(\d+\))?\s*[:：]`)

// pagePart is an element of a cleaned page, or a run of text in one, with its place. The parts are in the order in which they begin.
type pagePart struct {
	name   string
	mark   string
	parent int
	// before is the part ahead of it in the same parent, and last the last one in it so far; -1 for none.
	before, last int
	// start and end are where it stands with its tags, inner where its end tag begins.
	start, inner, end int
	// shownAt and shownBy are how much the page shows before it begins, and before it ends.
	shownAt, shownBy int
	// quotes is how many <blockquote>s it stands in, itself included.
	quotes int
	hidden bool
	// loud is whether it writes in red, or on a colour as of a marker (writesLoud).
	loud bool
	// crossed is set where it ended while something in it had not: a browser makes something else of that.
	crossed bool
}

// pageLine is one line of what the page shows: the text it begins with, and where its words are.
type pageLine struct{ part, from, to int }

type pageOutline struct {
	size  int
	parts []pagePart
	open  []int
	last  int
	lines []pageLine
	words []byte
	shown int
}

// top is the parent of what stands in no element.
const top = -1

// outline reads where the elements of a page begin and end. False when a browser may see that otherwise: a table nobody closed, or
// an end tag too far from its start.
func outline(cleaned string) (*pageOutline, bool) {
	page := &pageOutline{size: len(cleaned), last: -1}
	tokenizer := html.NewTokenizer(strings.NewReader(cleaned))
	offset, lineEnded := 0, true
	for {
		kind := tokenizer.Next()
		start := offset
		offset += len(tokenizer.Raw())
		switch kind {
		case html.ErrorToken:
			for at := len(page.open) - 1; at >= 0; at-- {
				if page.parts[page.open[at]].name == "table" {
					return nil, false
				}
				page.end(at, len(cleaned), len(cleaned))
			}
			return page, start == len(cleaned)
		case html.TextToken:
			part := page.add(pagePart{start: start, inner: offset, end: offset})
			words := tokenizer.Text()
			if part.hidden || !strings.ContainsFunc(string(words), isPrinted) {
				continue
			}
			if lineEnded {
				page.lines = append(page.lines, pageLine{part: len(page.parts) - 1, from: len(page.words), to: len(page.words)})
				lineEnded = false
			}
			page.words = append(page.words, words...)
			page.lines[len(page.lines)-1].to = len(page.words)
			page.shown++
			part.shownBy = page.shown
		case html.StartTagToken, html.SelfClosingTagToken:
			token := tokenizer.Token()
			lineEnded = lineEnded || htmlBlockTags[token.Data] && token.Data != "span"
			if !page.endOmitted(token.Data, start) {
				return nil, false
			}
			part := page.add(pagePart{
				name: token.Data, mark: attributeValue(token, quoteAttribute), start: start, inner: offset, end: offset,
			})
			part.hidden, part.loud = part.hidden || hidesItself(token), writesLoud(token)
			if token.Data == "blockquote" {
				part.quotes++
			}
			if !part.hidden && showsPicture(token) {
				page.shown++
				part.shownBy = page.shown
			}
			if !voidElements[token.Data] {
				page.open = append(page.open, len(page.parts)-1)
			}
		case html.EndTagToken:
			name, _ := tokenizer.TagName()
			lineEnded = lineEnded || htmlBlockTags[string(name)] && string(name) != "span"
			if !page.endTag(string(name), start, offset) {
				return nil, false
			}
		}
	}
}

// add puts a part where the page is being read.
func (o *pageOutline) add(part pagePart) *pagePart {
	index := len(o.parts)
	part.parent, part.before, part.last, part.shownAt, part.shownBy = top, o.last, -1, o.shown, o.shown
	if len(o.open) > 0 {
		part.parent = o.open[len(o.open)-1]
		parent := &o.parts[part.parent]
		part.before, part.quotes, part.hidden = parent.last, parent.quotes, parent.hidden
		parent.last = index
	} else {
		o.last = index
	}
	o.parts = append(o.parts, part)
	return &o.parts[index]
}

func (o *pageOutline) end(at, inner, end int) {
	part := &o.parts[o.open[at]]
	part.inner, part.end, part.shownBy = inner, end, o.shown
	o.open = o.open[:at]
}

// endOmitted ends what the start of an element ends without an end tag, as the repair before the cleaner sees it.
func (o *pageOutline) endOmitted(start string, offset int) bool {
	ended := len(o.open)
	for at := len(o.open) - 1; at >= max(0, len(o.open)-maxRepairReach); at-- {
		ends, stops := endsOmitted(start, o.parts[o.open[at]].name)
		if ends {
			ended = at
		}
		if stops {
			break
		}
	}
	return o.endAbove(ended, offset)
}

// endAbove ends what is still open from an index on, at the tag that ends what it stands in. False when a table is among it: with one
// left open, an end tag for what is round it is passed over.
func (o *pageOutline) endAbove(index, offset int) bool {
	for at := len(o.open) - 1; at >= index; at-- {
		if o.parts[o.open[at]].name == "table" {
			return false
		}
		o.end(at, offset, offset)
	}
	return true
}

func (o *pageOutline) endTag(name string, start, end int) bool {
	for at := len(o.open) - 1; at >= 0; at-- {
		if len(o.open)-at > maxRepairReach {
			return false
		}
		open := o.parts[o.open[at]].name
		if open == name {
			isBlock := endsParagraph[name] || tableElements[name]
			if !isBlock && slices.ContainsFunc(o.open[at+1:], func(above int) bool {
				return endsParagraph[o.parts[above].name] || tableElements[o.parts[above].name]
			}) {
				if goesOn[name] {
					// "<b><div></b></div>": the <div> goes on without it.
					part := &o.parts[o.open[at]]
					part.inner, part.end, part.shownBy, part.crossed = start, end, o.shown, true
					o.open = slices.Delete(o.open, at, at+1)
				}
				// "<span><div></span></div>": the end tag is passed over.
				return true
			}
			if !o.endAbove(at+1, start) {
				return false
			}
			o.end(at, start, end)
			return true
		}
		if tableElements[open] && !tableElements[name] {
			return true // a stray one, which a browser passes over
		}
	}
	return true
}

func hidesItself(token html.Token) bool {
	style := attributeValue(token, "style")
	return strings.Contains(strings.ToLower(style), "display") && slices.ContainsFunc(splitDeclarations(style), func(one declaration) bool {
		return one.property == "display" && strings.EqualFold(one.value, "none")
	})
}

// writesLoud reports an element whose words are red or stand on a colour, as answers do that are typed into the letter they answer.
// Blue is not among it: Outlook writes every reply in it, and signatures are.
func writesLoud(token html.Token) bool {
	if token.Data == "a" {
		return false
	}
	loud := token.Data == "font" && isRed(attributeValue(token, "color"))
	style := attributeValue(token, "style")
	if !strings.Contains(style, "color") && !strings.Contains(style, "background") {
		return loud
	}
	marked := false
	for _, one := range splitDeclarations(style) {
		switch one.property {
		case "color":
			loud = isRed(one.value)
		case "background", "background-color":
			// The ground of a cell or a block is how a table looks.
			marked = token.Data == "span" && isColourful(one.value)
		}
	}
	return loud || marked
}

// showsPicture is what showsSomething says of one element, and a tracker shows nothing.
func showsPicture(token html.Token) bool {
	for _, attribute := range token.Attr {
		switch attribute.Key {
		case trackerAttribute:
			return false
		case "data-nexusmail-remote-style-bg":
			return true
		case "style":
			if strings.Contains(attribute.Val, "url(") {
				return true
			}
		}
	}
	return token.Data == "img" && !isSpacer(token)
}

// stretch is a piece of the page from the beginning of one part to the end of another in the same parent.
type stretch struct {
	first, parent    int
	start, end       int
	shownAt, shownBy int
	// endless is set where only its beginning is written, and it was taken to the end of what it stands in.
	endless bool
}

// earlier is the one stretch of the page that holds the history; false when there is none, or more than one.
func (o *pageOutline) earlier() (found stretch, ok bool) {
	starts := o.quotes()
	if len(starts) == 0 {
		return stretch{}, false
	}
	isFound := false
	for _, one := range starts {
		if isFound && o.parts[one.part].start < found.end {
			continue // history in history
		}
		var next stretch
		if one.onward {
			if next, ok = o.onward(one.part); !ok {
				return stretch{}, false
			}
		} else {
			part := o.parts[one.part]
			next = stretch{first: one.part, parent: part.parent, start: part.start, end: part.end, shownAt: part.shownAt, shownBy: part.shownBy}
			o.widen(&next)
			o.takeAttribution(&next, found.end)
			o.widen(&next)
		}
		if !isFound {
			found, isFound = next, true
			continue
		}
		// Words between two quotes answer the first of them. The rest is the line above a quote and the quote.
		if next.shownAt != found.shownBy || next.parent != found.parent || o.isCrossed(found.parent) {
			return stretch{}, false
		}
		found.end, found.shownBy, found.endless = next.end, next.shownBy, found.endless || next.endless
		o.widen(&found)
	}
	// The empty lines and the rule that part the letter from its quote go with the quote.
	for before := o.parts[found.first].before; before >= 0 && o.parts[before].shownAt == o.parts[before].shownBy && !o.parts[before].crossed; before = o.parts[before].before {
		found.first, found.start = before, o.parts[before].start
	}
	return found, true
}

type quoteStart struct {
	part   int
	onward bool
}

// quotes is where history begins, in the order of the page: at the marks, and at the lines that are an "Original Message" rule.
func (o *pageOutline) quotes() []quoteStart {
	var starts []quoteStart
	for index, part := range o.parts {
		if part.mark != "" && !part.hidden {
			starts = append(starts, quoteStart{index, part.mark == quoteOnward})
		}
	}
	for _, line := range o.lines {
		if words := string(o.words[line.from:line.to]); isQuoteRule(words) {
			starts = append(starts, quoteStart{line.part, true})
		}
	}
	slices.SortStableFunc(starts, func(a, b quoteStart) int { return a.part - b.part })
	return starts
}

// isQuoteRule reports a line that is "-----Original Message-----" in one of the languages, and no more.
func isQuoteRule(line string) bool {
	return startsQuotedTail(line) && !isAttribution(strings.ToLower(strings.TrimSpace(line)))
}

// widen takes in the elements round a stretch as long as nothing else shows in them, to where a fold can stand.
func (o *pageOutline) widen(one *stretch) {
	for index := one.parent; index != top; index = o.parts[index].parent {
		round := o.parts[index]
		if round.crossed || round.shownAt != one.shownAt || round.shownBy != one.shownBy {
			return
		}
		if o.holdsFold(round.parent) {
			one.first, one.parent, one.start, one.end = index, round.parent, round.start, round.end
		}
	}
}

// noPlaceForFold are the elements a browser takes a <details> out of again.
var noPlaceForFold = map[string]bool{
	"table": true, "thead": true, "tbody": true, "tfoot": true, "tr": true, "ul": true, "ol": true, "dl": true, "colgroup": true,
}

func (o *pageOutline) holdsFold(index int) bool {
	return index == top || !noPlaceForFold[o.parts[index].name]
}

// onward is the stretch from a part to the end of what it stands in, and of the elements round that in which nothing shows before it:
// QQ and Outlook put the header, and only that, into one of its own.
func (o *pageOutline) onward(index int) (stretch, bool) {
	for round := o.parts[index].parent; round != top && o.parts[round].shownAt == o.parts[index].shownAt; round = o.parts[round].parent {
		if o.holdsFold(o.parts[round].parent) {
			index = round
		}
	}
	part := o.parts[index]
	one := stretch{first: index, parent: part.parent, start: part.start, end: o.size, shownAt: part.shownAt, shownBy: o.shown, endless: true}
	if part.parent != top {
		parent := o.parts[part.parent]
		one.end, one.shownBy = parent.inner, parent.shownBy
		// Something follows: a footer, or the letter itself where only its header stands in here.
		if one.shownBy < o.shown && (!holdsBlocks[parent.name] || !slices.ContainsFunc(o.linesIn(one), func(line pageLine) bool {
			words := o.words[line.from:line.to]
			return !headerLine.Match(words) && !isQuoteRule(string(words[:min(len(words), maxQuoteLineBytes)]))
		})) {
			return stretch{}, false
		}
	}
	return one, one.end >= part.end
}

// holdsBlocks are the elements a letter stands in as a whole. A paragraph ends, and the letter goes on in the next.
var holdsBlocks = map[string]bool{
	"div": true, "td": true, "th": true, "blockquote": true, "center": true, "main": true, "article": true, "section": true, "li": true,
}

// headerLine is one of the lines "From: …", "主题：…" a program writes above a letter it quotes.
var headerLine = regexp.MustCompile(`^\s*[^:：]{1,24}[:：]`)

func (o *pageOutline) isCrossed(index int) bool { return index != top && o.parts[index].crossed }

// takeAttribution takes in the line above a quote that says who wrote when, where the program that wrote it did not mark it.
// What stands before `from` is history already.
func (o *pageOutline) takeAttribution(one *stretch, from int) {
	at := o.linesBefore(one.first) - 1
	if at < 0 || o.parts[o.lines[at].part].start < from {
		return
	}
	line := o.lines[at]
	words := strings.ToLower(strings.TrimSpace(string(o.words[line.from:line.to])))
	if len(words) > maxQuoteLineBytes/3 || !isAttribution(words) {
		return
	}
	index, part := line.part, o.parts[line.part]
	for part.parent != one.parent {
		if part.parent == top || o.parts[part.parent].shownAt != part.shownAt {
			return
		}
		index, part = part.parent, o.parts[part.parent]
	}
	if part.crossed || o.isCrossed(part.parent) {
		return
	}
	one.first, one.start, one.shownAt = index, part.start, part.shownAt
}

// linesBefore is how many lines begin before a part does.
func (o *pageOutline) linesBefore(part int) int {
	return sort.Search(len(o.lines), func(at int) bool { return o.lines[at].part >= part })
}

// linesIn are the lines of a stretch.
func (o *pageOutline) linesIn(one stretch) []pageLine {
	from := o.linesBefore(one.first)
	to := sort.Search(len(o.lines), func(at int) bool { return o.parts[o.lines[at].part].start >= one.end })
	return o.lines[from:to]
}

// mayFold is whether the letter is still all there with the stretch closed.
func (o *pageOutline) mayFold(earlier stretch) bool {
	if o.shown == earlier.shownBy-earlier.shownAt || !o.holdsFold(earlier.parent) {
		return false // it is nothing but a quote, or there is no place for a fold
	}
	for index := earlier.parent; index != top; index = o.parts[index].parent {
		if round := o.parts[index]; round.crossed || round.name == "a" {
			return false
		}
	}
	from := o.linesBefore(earlier.first)
	lines := o.linesIn(earlier)
	if len(lines) < leastEarlierLines {
		return false
	}
	above, below := o.text(o.lines[:from]), o.text(o.lines[from+len(lines):])
	return len(above)+len(below) <= maxOwnWords && !leadsOn(above) && !pointsIntoQuote.MatchString(above) && !pointsIntoQuote.MatchString(below)
}

// isWrittenInto is whether the first letter of a stretch, the one that is answered, has something in it that writesLoud. In the older ones
// that is from another time.
func (o *pageOutline) isWrittenInto(earlier stretch, heads letterHeads) bool {
	return slices.ContainsFunc(o.parts[earlier.first:heads.older], func(part pagePart) bool {
		return part.loud && !part.hidden && part.shownBy > part.shownAt
	})
}

// partsIn are the parts of a stretch.
func (o *pageOutline) partsIn(one stretch) []pagePart {
	return o.parts[one.first : one.first+sort.Search(len(o.parts)-one.first, func(at int) bool { return o.parts[one.first+at].start >= one.end })]
}

// text is what stands in some lines, one below the other.
func (o *pageOutline) text(lines []pageLine) string {
	var text strings.Builder
	for _, line := range lines {
		text.Write(o.words[line.from:line.to])
		text.WriteByte('\n')
	}
	return text.String()
}

// leadsOn reports words that end in a colon, right above a quote: what is quoted is what they are about. One with a date or an
// address in it is the line that says who wrote when, in a language nobody here knows.
func leadsOn(above string) bool {
	above = strings.TrimSpace(above)
	last := above[strings.LastIndexByte(above, '\n')+1:]
	return (strings.HasSuffix(last, ":") || strings.HasSuffix(last, "：")) && !strings.ContainsFunc(last, unicode.IsNumber) && !strings.Contains(last, "@")
}

// pointsIntoQuote is what a letter says of itself whose answers stand in the letter it quotes: below, in a colour, in between. It
// takes in more than that ("the file below"), since of the two mistakes the one is a page as long as ever and the other an answer
// nobody sees. Only words that are in every company's footer have to stand near one for answering: "the person named above", "in this
// message". The languages are those whose headers are read (senderLine). PlainTextHistory in the app has the same words.
var pointsIntoQuote = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`\bbelow\b|\bin-?line\b|\bin[ -]?between\b|\bbetween (?:the|your) lines\b|\binterspersed\b|\bhighlight(?:ed)?\b|\bmarked\b`,
	`\bin (?:[a-z]+ )?(?:red|blue|green|yellow|purple|violet|orange|pink|colou?r|bold|italics|caps)\b`,
	`\b(?:red|blue|green|yellow|purple|violet|orange|pink|bold|colou?red) (?:text|parts?|lines?|words?|letters|font|comments?|notes?)\b`,
	englishAnswer + `[^.!?\n]{0,40}` + englishPlace, englishPlace + `[^.!?\n]{0,40}` + englishAnswer,
	`[见見如]下|下[面文方列述]|以下|[红紅蓝藍绿綠黄黃紫橙粉][色字]|[标標][红紅黄黃蓝藍绿綠注註记記]|批[注註]|高亮|加粗|逐[条條点點]|行[内內间間]`,
	`原[邮郵]件|原信|原文(?:[^件]|$)`,
	chineseAnswer + `[^。！？\n]{0,20}` + chinesePlace, chinesePlace + `[^。！？\n]{0,20}` + chineseAnswer,
	`下記|赤字|青字|文中|インライン|아래|빨간|파란|본문`,
	`\bunten\b|\bnachfolgend|\bnachstehend|\bim text\b|\bin (?:rot|blau|grün|farbe)\b|markiert`,
	`ci-dessous|ci-dessus|ci-après|plus bas|\ben (?:rouge|bleu|vert|couleur|gras)\b|dans (?:le|ton|votre) (?:texte|corps|message|mail)|surlign`,
	`\babajo\b|a continuación|\ben (?:rojo|azul|verde|negrita|color)\b|en (?:el|tu|su) (?:texto|cuerpo|correo|mensaje)|resaltad|subrayad`,
	`\babaixo\b|a seguir|\bem (?:vermelho|azul|verde|negrito)\b|\bno (?:texto|corpo|seu e-?mail)\b|destacad`,
	`\bsotto\b|di seguito|\bin (?:rosso|blu|verde|grassetto)\b|nel (?:testo|corpo)`,
}, "|"))

const (
	englishAnswer = `\b(?:answer|repl[yi]|respon[sd]|comment|thought|feedback|remark|edit|correct|annotat)\w*`
	englishPlace  = `\b(?:above|(?:in|within|inside) (?:the|your) (?:\w+ )?(?:e-?mail|mail|message|text|body|thread|letter|quote))\b`
	chineseAnswer = `(?:回[复覆答]|答[复覆]|意[见見]|[备備][注註]|修改|[说說]明)`
	chinesePlace  = `(?:[邮郵]件[里裡中內内]|信[里裡中]|文中|上[面文方]|[见見]上)`
)

var (
	senderLine  = regexp.MustCompile(`(?i)^\s*\*?(?:发件人|發件人|寄件者|寄件人|from|von|de|da|差出人|보낸 ?사람)\*?\s*[:：]`)
	dateLine    = regexp.MustCompile(`(?i)^\s*\*?(?:发送时间|發送時間|发送日期|时间|時間|日期|寄件日期|date|sent|gesendet|datum|envoyé|enviad[oa](?: el| em)?|fecha|data|inviato|日付|日時|送信日時|날짜|보낸 ?날짜)\*?\s*[:：]`)
	subjectLine = regexp.MustCompile(`(?i)^\s*\*?(?:主题|主題|标题|標題|subject|betreff|objet|asunto|assunto|oggetto|件名|제목)\*?\s*[:：]`)
	yearInLine  = regexp.MustCompile(`(?:^|[^0-9])(?:19|20)[0-9][0-9](?:[^0-9]|$)`)
)

const (
	// headerReach is how many lines a mail program takes for the beginning of its header, and the least one has.
	headerReach = 3
	// headerLines is how many lines one may have.
	headerLines = 8
)

// letterHeads are the lines of a stretch that say who wrote when: programs' own, the rules, and the headers of Outlook and QQ.
type letterHeads struct {
	// known says of each line whether it is one.
	known []bool
	// count is how many letters they stand over, each counted once though it may have two of them.
	count int
	// isCertain is whether that is all of them.
	isCertain bool
	// older is the part where the second letter begins, or where the stretch ends.
	older int
}

// headsIn finds them. No number is better than a wrong one, so it is certain only where the stretch begins with one, where every quote
// in it has one of its own, and where nothing looks like a header that cannot be read, mostly because of its language.
func (o *pageOutline) headsIn(earlier stretch) letterHeads {
	from, lines := o.linesBefore(earlier.first), o.linesIn(earlier)
	words := make([]string, len(lines))
	for at, line := range lines {
		words[at] = string(o.words[line.from:min(line.to, line.from+maxQuoteLineBytes+1)])
	}
	parts := o.partsIn(earlier)
	heads := letterHeads{known: make([]bool, len(lines)), older: earlier.first + len(parts)}
	rule := -headerReach
	for at := range words {
		isRule := isQuoteRule(words[at])
		if !isRule && !startsQuotedTail(words[at]) && !beginsHeader(words[at:min(len(words), at+headerLines)]) {
			continue
		}
		heads.known[at] = true
		// Many a program writes a rule and then the line that says who wrote when. That is one letter.
		if at-rule >= headerReach {
			if heads.count++; heads.count == 2 {
				heads.older = lines[at].part
			}
		}
		if rule = -headerReach; isRule {
			rule = at
		}
	}
	heads.isCertain = heads.known[0] && !hidesHeader(words, heads.known)

	outside := 0
	if earlier.parent != top {
		outside = o.parts[earlier.parent].quotes
	}
	quoted := map[int]bool{}
	for index, part := range parts {
		if part.quotes-outside > heads.count {
			heads.isCertain = false
		}
		// The next one beside a quote is the same letter, going on after what somebody answered there.
		if part.name != "blockquote" || part.hidden || part.shownBy == part.shownAt || quoted[part.parent] {
			continue
		}
		quoted[part.parent] = true
		at := o.linesBefore(earlier.first+index) - from
		if !(at < len(words) && heads.known[at] || at > 0 && heads.known[at-1]) {
			heads.isCertain = false
		}
	}
	return heads
}

// beginsHeader reports the first of the lines a program writes over a letter it quotes. "From" and "Date" are in an itinerary too, so
// there has to be an address, or a subject and a year.
func beginsHeader(lines []string) bool {
	if !senderLine.MatchString(lines[0]) {
		return false
	}
	date := slices.IndexFunc(lines[1:min(len(lines), 1+headerReach)], dateLine.MatchString) + 1
	return date > 0 && (strings.Contains(lines[0], "@") || yearInLine.MatchString(lines[date]) && slices.ContainsFunc(lines[1:], subjectLine.MatchString))
}

// hidesHeader reports lines that look like a header, with none among them that is known for one: several with a word and a colon, and a
// year. The last lines of a signature have no year.
func hidesHeader(words []string, known []bool) bool {
	for from := 0; from < len(words); from++ {
		to, isDated, isKnown := from, false, false
		for ; to < len(words) && headerLine.MatchString(words[to]); to++ {
			isDated, isKnown = isDated || yearInLine.MatchString(words[to]), isKnown || known[to]
		}
		if to-from >= headerReach && isDated && !isKnown {
			return true
		}
		from = max(from, to-1)
	}
	return false
}
