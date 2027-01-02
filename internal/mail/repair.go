package mail

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/html"
)

const (
	// maxRepairReach is how far up the open elements the pass looks for one, so that neither thousands of nested
	// elements nor thousands of stray end tags make it slow.
	maxRepairReach = 64
	// maxOpenElements is how many open elements are remembered. A mail of nothing but start tags would otherwise take
	// many times its own size in memory. WebKit nests no deeper than 512.
	maxOpenElements = 4096
	// maxVariableUses is how often var() is expanded in one message.
	maxVariableUses = 20_000
	// maxFormLinkBytes is what the links made from a message's forms may add to it: every button repeats the fields.
	maxFormLinkBytes = 256 << 10
)

// repairHTML rewrites the ways of writing mail that browsers read and the cleaner does not know, so that a button
// keeps its colour and its link: a style with one bad declaration, colours in old attributes, on <body> and in <style>
// blocks, addresses with a space or a line end in them, buttons that are no links.
//
// It runs before the cleaner and never after it. What it writes is as untrusted as what it read, and the cleaner stays
// the only security boundary: joining "java\nscript:" into one word is safe only because the cleaner sees the result.
func repairHTML(input string) string {
	budget := maxVariableUses
	pass := repairPass{sheet: newStyleSheet(), variableBudget: &budget, formLinkBudget: maxFormLinkBytes}
	pass.survey(input)
	pass.quotes = surveyQuotes(input)
	pass.output.Grow(len(input) + len(input)/8)
	tokenizer := html.NewTokenizer(strings.NewReader(input))
	for {
		switch kind := tokenizer.Next(); kind {
		case html.ErrorToken:
			pass.closeAbove(0)
			return pass.marked()
		case html.StartTagToken, html.SelfClosingTagToken:
			// Token may change the bytes Raw returns, so they are copied before it reads them.
			raw := string(tokenizer.Raw())
			pass.startTag(tokenizer.Token(), raw)
		case html.EndTagToken:
			raw := string(tokenizer.Raw())
			pass.endTag(tokenizer.Token().Data, raw)
		default:
			pass.output.Write(tokenizer.Raw())
		}
	}
}

type repairPass struct {
	output strings.Builder
	open   []openElement
	sheet  styleSheet

	forms       []mailForm
	form        *mailForm
	inForm      bool
	formsSeen   int
	buttonLinks []bool
	buttonsSeen int

	// quotes says of each element quoteKind knows whether it holds quoted history (surveyQuotes).
	quotes     []bool
	quotesSeen int
	blocks     []*quoteBlock

	variableBudget *int
	formLinkBudget int
}

// openElement is one of the elements the current tag stands in.
type openElement struct {
	name string
	// end is written in place of its end tag when the element was replaced by another one, or by nothing.
	end      string
	replaced bool
	inLink   bool
	// plain is set in a button that is dropped: its paint goes, so its words must not keep theirs.
	plain bool
	// painted is set where it has a colour or a frame of its own, or is a cell on its table's.
	painted bool
	// quoted is set in the history a reply quotes.
	quoted bool
	// block is the quoteBlock it stands in or, with opensBlock, is.
	block      *quoteBlock
	opensBlock bool
	// marks are its classes and id, while there are rules to hold against them.
	marks []string
}

// mailForm is a form of the message: where it leads, when sending it is no more than opening an address.
type mailForm struct {
	action string
	fields []string
}

var voidElements = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true, "img": true, "input": true, "link": true,
	"meta": true, "param": true, "source": true, "track": true, "wbr": true,
}

func (p *repairPass) startTag(token html.Token, raw string) {
	p.endOmitted(token.Data)
	element := openElement{name: token.Data}
	if token.Data == "a" {
		// A link cannot stand in a link: the browser ends the first one here, and what was opened in it stays open.
		if at := p.openIndex("a"); at >= 0 {
			p.open = slices.Delete(p.open, at, at+1)
			for i := at; i < len(p.open); i++ {
				p.open[i].inLink = false
			}
		}
	}
	if len(p.open) > 0 {
		parent := p.open[len(p.open)-1]
		element.inLink, element.plain, element.quoted, element.block = parent.inLink, parent.plain, parent.quoted, parent.block
	}
	quote := ""
	if len(p.quotes) > 0 {
		if kind := quoteKind(token); kind != "" {
			quote = p.quoteMark(&element, token, kind, p.quotesSeen < len(p.quotes) && p.quotes[p.quotesSeen])
			p.quotesSeen++
		}
	}

	style, picture, address, changed := "", "", "", false
	attributes := token.Attr[:0]
	for _, attribute := range token.Attr {
		switch {
		case element.plain && (attribute.Key == "style" || attribute.Key == "color" || attribute.Key == "bgcolor"):
			changed = true
			continue
		case attribute.Key == "style":
			style, changed = attribute.Val, true
			continue
		case attribute.Key == quoteAttribute:
			// Ours alone to write.
			changed = true
			continue
		case attribute.Key == "href":
			address = repairAddress(attribute.Val)
			changed = changed || address != attribute.Val
			attribute.Val = address
		case attribute.Key == "src" && token.Data == "img":
			repaired := repairAddress(attribute.Val)
			changed = changed || repaired != attribute.Val
			attribute.Val = repaired
		case (attribute.Key == "width" || attribute.Key == "height") && token.Data == "img":
			plain := plainLength(attribute.Val)
			changed = changed || plain != attribute.Val
			attribute.Val = plain
		case attribute.Key == "background" && takesPicture[token.Data]:
			picture, changed = repairAddress(attribute.Val), true
			continue
		}
		attributes = append(attributes, attribute)
	}
	if quote != "" {
		attributes = append(attributes, html.Attribute{Key: quoteAttribute, Val: quote})
		changed = true
	}
	token.Attr = attributes
	var declared, ruled []declaration
	if isRemoteURL(picture) || strings.HasPrefix(strings.ToLower(picture), "cid:") {
		// Weaker than any style, so it comes first. The cleaner parks it like any other background picture.
		declared = append(declared, declaration{property: "background-image", value: "url('" + cssAddress.Replace(picture) + "')"})
	}
	if p.sheet.count > 0 && !element.plain {
		element.marks = marksOf(token)
		// Put there and taken off again: a path made for each element copied thousands of open ones a million times.
		p.open = append(p.open, element)
		ruled = p.sheet.declarations(p.open)
		p.open = p.open[:len(p.open)-1]
	}
	own := splitDeclarations(style)
	if p.sheet.count > 0 {
		inPainted := len(p.open) > 0 && p.open[len(p.open)-1].painted && tableElements[token.Data] && token.Data != "table"
		element.painted = isPainted(token, ruled, own, inPainted)
	}
	if len(ruled) > 0 {
		declared, changed = append(declared, p.sheet.fitToElement(token, ruled, own, element.painted)...), true
	}
	declared = append(declared, own...)
	if token.Data == "img" && isInvisible(own) {
		// The cleaner keeps no visibility, and shows what the sender has hidden: a counting picture for one.
		declared = append(declared, declaration{property: "display", value: "none", important: true})
	}

	switch token.Data {
	case "a":
		element.inLink = element.inLink || address != ""
	case "form":
		// A form cannot stand in a form: the browser passes over the inner start tag.
		if !p.inForm {
			if p.formsSeen < len(p.forms) {
				p.form = &p.forms[p.formsSeen]
			}
			p.formsSeen++
			p.inForm = true
		}
	case "button":
		holdsLink := p.buttonsSeen < len(p.buttonLinks) && p.buttonLinks[p.buttonsSeen]
		p.buttonsSeen++
		if element.inLink || holdsLink {
			p.replace(element, "span", nil, buttonLook(declared))
			return
		}
		if target := p.formAddress(token); target != "" {
			p.replace(element, "a", []html.Attribute{{Key: "href", Val: target}}, buttonLook(declared))
			return
		}
		element.plain = true
	case "input":
		if p.inputButton(token, element, declared) {
			return
		}
	case "v:roundrect", "v:rect":
		// Outlook's own button, where the comment that hides it from everyone else is missing.
		if address != "" && !element.inLink {
			p.replace(element, "a", []html.Attribute{{Key: "href", Val: address}}, vmlLook(token))
			return
		}
	case "body":
		if look := darkBody(token, declared); look != nil {
			p.replace(element, "div", nil, look)
			return
		}
	}
	written := p.inlineStyle(declared)
	if written != "" {
		token.Attr = append(token.Attr, html.Attribute{Key: "style", Val: written})
	}
	switch {
	case token.Data == "a" && address == "" && !slices.ContainsFunc(token.Attr, keptOnAnchor):
		// <a name="top"> is dropped by the cleaner together with the first </a> it meets, which is the next link's when
		// nobody closed this one: that link then ran on over the text after it.
		element.replaced = true
	case changed:
		p.output.WriteString(token.String())
	default:
		p.output.WriteString(raw)
	}
	if element.opensBlock {
		element.block.start = p.output.Len()
		element.block.tagEnd = element.block.start - len(">")
	}
	if !voidElements[token.Data] && !(token.Type == html.SelfClosingTagToken && strings.Contains(token.Data, ":")) {
		p.push(element)
	}
}

func (p *repairPass) endTag(name, raw string) {
	if name == "form" {
		p.form, p.inForm = nil, false
	}
	at := p.openIndex(name)
	if at < 0 {
		p.output.WriteString(raw)
		return
	}
	p.closeAbove(at + 1)
	if p.open[at].replaced {
		p.output.WriteString(p.open[at].end)
	} else {
		p.output.WriteString(raw)
	}
	p.open = p.open[:at]
}

// push remembers an open element, and forgets the outermost ones when there are too many.
func (p *repairPass) push(element openElement) {
	if len(p.open) == maxOpenElements {
		p.open = slices.Delete(p.open, 0, maxOpenElements/2)
	}
	p.open = append(p.open, element)
}

func (p *repairPass) inlineStyle(declared []declaration) string {
	return inlineStyle(declared, &variableScope{declared: declared, document: p.sheet.variables, budget: p.variableBudget})
}

// replace opens another element in the place of one the cleaner does not keep.
func (p *repairPass) replace(element openElement, name string, attributes []html.Attribute, look []declaration) {
	if style := p.inlineStyle(look); style != "" {
		attributes = append(attributes, html.Attribute{Key: "style", Val: style})
	}
	p.output.WriteString(html.Token{Type: html.StartTagToken, Data: name, Attr: attributes}.String())
	element.end, element.replaced = "</"+name+">", true
	element.inLink = element.inLink || name == "a"
	p.push(element)
}

// closeAbove forgets the open elements from index on, and ends those that were replaced: their own end tag never came.
func (p *repairPass) closeAbove(index int) {
	for at := len(p.open) - 1; at >= index; at-- {
		p.output.WriteString(p.open[at].end)
	}
	p.open = p.open[:index]
}

var (
	tableElements = map[string]bool{
		"table": true, "caption": true, "thead": true, "tbody": true, "tfoot": true, "tr": true, "td": true, "th": true,
	}
	takesPicture = map[string]bool{"table": true, "tr": true, "td": true, "th": true, "body": true}
	// endsParagraph are the elements that cannot stand in a <p>: their start ends one that is open.
	endsParagraph = map[string]bool{
		"address": true, "article": true, "aside": true, "blockquote": true, "center": true, "dd": true, "details": true,
		"div": true, "dl": true, "dt": true, "fieldset": true, "figcaption": true, "figure": true, "footer": true, "form": true,
		"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "header": true, "hr": true, "li": true,
		"main": true, "nav": true, "ol": true, "p": true, "pre": true, "section": true, "summary": true, "table": true, "ul": true,
	}
	// goesOn are the elements that a browser opens again in the next block when a paragraph ends round them.
	goesOn = map[string]bool{
		"a": true, "b": true, "big": true, "code": true, "em": true, "font": true, "i": true, "s": true, "small": true,
		"strike": true, "strong": true, "tt": true, "u": true,
	}
)

// endOmitted ends the elements that another one's start ends without an end tag of their own, as HTML allows: a cell at
// the next cell, a paragraph at the next block. A rule for what stands in the first cell would otherwise reach all that
// come after it, and a few dozen paragraphs left open push the elements round them out of reach.
func (p *repairPass) endOmitted(start string) {
	ended := len(p.open)
	for at := len(p.open) - 1; at >= max(0, len(p.open)-maxRepairReach); at-- {
		ends, stops := endsOmitted(start, p.open[at].name)
		if ends {
			ended = at
		}
		if stops {
			break
		}
	}
	for at := len(p.open) - 1; at >= ended; at-- {
		if tableElements[start] || !goesOn[p.open[at].name] {
			p.output.WriteString(p.open[at].end)
			p.open = slices.Delete(p.open, at, at+1)
		}
	}
}

// endsOmitted reports whether the start of one element ends an open one, and whether none further out can be meant.
func endsOmitted(start, open string) (ends, stops bool) {
	switch start {
	case "td", "th":
		return open == "td" || open == "th", open == "tr" || open == "table"
	case "tr":
		return open == "tr" || open == "td" || open == "th", open == "table"
	case "thead", "tbody", "tfoot":
		return open != "table" && tableElements[open], open == "table"
	case "li":
		return open == "li" || open == "p", open == "ul" || open == "ol" || tableElements[open]
	case "dt", "dd":
		return open == "dt" || open == "dd" || open == "p", open == "dl" || tableElements[open]
	}
	if !endsParagraph[start] {
		return false, true
	}
	// Whatever ends a paragraph has ended those round it when it began itself.
	return open == "p", endsParagraph[open] || tableElements[open]
}

// openIndex finds the open element an end tag ends, or -1. Like a browser it does not look out of the table cell the
// tag stands in: a stray </div> there would otherwise end everything the table is in.
func (p *repairPass) openIndex(name string) int {
	for at := len(p.open) - 1; at >= max(0, len(p.open)-maxRepairReach); at-- {
		if p.open[at].name == name {
			return at
		}
		if tableElements[p.open[at].name] && !tableElements[name] {
			return -1
		}
	}
	return -1
}

var worthSurveying = regexp.MustCompile(`(?i)<(form|button|style)`)

// survey reads what shows only later than it is needed: the <style> blocks, which may stand anywhere, the hidden fields
// of a form that stand behind its button, and whether a <button> holds a link.
func (p *repairPass) survey(input string) {
	if !worthSurveying.MatchString(input) {
		return
	}
	inForm, inStyle, button := false, false, -1
	tokenizer := html.NewTokenizer(strings.NewReader(input))
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			return
		case html.TextToken:
			if inStyle {
				p.sheet.read(string(tokenizer.Text()))
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := tokenizer.TagName()
			token := html.Token{Data: string(name)}
			inStyle = false
			switch token.Data {
			case "form", "input", "button", "style":
			case "a":
				if button < 0 {
					continue
				}
			default:
				continue
			}
			for more := true; more; {
				var key, value []byte
				key, value, more = tokenizer.TagAttr()
				token.Attr = append(token.Attr, html.Attribute{Key: string(key), Val: string(value)})
			}
			switch token.Data {
			case "style":
				inStyle = readsStyle(token)
			case "form":
				if inForm {
					continue
				}
				inForm = true
				form := mailForm{}
				if method := strings.ToLower(strings.TrimSpace(attributeValue(token, "method"))); method == "" || method == "get" {
					form.action = repairAddress(attributeValue(token, "action"))
				}
				p.forms = append(p.forms, form)
			case "input":
				if name := attributeValue(token, "name"); inForm && name != "" && strings.EqualFold(attributeValue(token, "type"), "hidden") {
					form := &p.forms[len(p.forms)-1]
					form.fields = append(form.fields, formField(name, attributeValue(token, "value")))
				}
			case "button":
				p.buttonLinks = append(p.buttonLinks, false)
				button = len(p.buttonLinks) - 1
			case "a":
				if attributeValue(token, "href") != "" {
					p.buttonLinks[button] = true
				}
			}
		case html.EndTagToken:
			inStyle = false
			name, _ := tokenizer.TagName()
			switch string(name) {
			case "form":
				inForm = false
			case "button":
				button = -1
			}
		}
	}
}

func formField(name, value string) string {
	return url.QueryEscape(name) + "=" + url.QueryEscape(value)
}

// formAddress is what pressing the button would open, or "" when it sends anything else than a plain address. As in a
// browser the fields take the place of the action's own query, and what the button says of its own goes before the form:
// another address, another way to send, another form.
func (p *repairPass) formAddress(button html.Token) string {
	if p.form == nil || p.form.action == "" || p.formLinkBudget <= 0 || attributeValue(button, "form") != "" {
		return ""
	}
	switch strings.ToLower(attributeValue(button, "type")) {
	case "button", "reset":
		return ""
	}
	if method := attributeValue(button, "formmethod"); method != "" && !strings.EqualFold(method, "get") {
		return ""
	}
	address := p.form.action
	if action := attributeValue(button, "formaction"); action != "" {
		address = repairAddress(action)
	}
	if !isRemoteURL(address) {
		return ""
	}
	fields := slices.Clip(p.form.fields)
	if name := attributeValue(button, "name"); name != "" {
		fields = append(fields, formField(name, attributeValue(button, "value")))
	}
	if len(fields) > 0 {
		address, _, _ = strings.Cut(address, "#")
		address, _, _ = strings.Cut(address, "?")
		address += "?" + strings.Join(fields, "&")
	}
	p.formLinkBudget -= len(address)
	return address
}

// inputButton writes an <input> that is a button: a link where pressing it opens an address, a styled label inside a
// link, and otherwise only its words, because no form is ever sent from here and a button that does nothing is worse.
func (p *repairPass) inputButton(token html.Token, element openElement, declared []declaration) bool {
	switch strings.ToLower(attributeValue(token, "type")) {
	case "submit", "button", "image":
	default:
		return false
	}
	target := ""
	if !element.inLink {
		target = p.formAddress(token)
	}
	label := strings.TrimSpace(attributeValue(token, "value"))
	if label == "" {
		label = strings.TrimSpace(attributeValue(token, "alt"))
	}
	if label == "" && target != "" {
		if parsed, err := url.Parse(target); err == nil {
			label = parsed.Hostname()
		}
	}
	if label == "" {
		return false
	}
	switch {
	case target != "":
		p.replace(element, "a", []html.Attribute{{Key: "href", Val: target}}, buttonLook(declared))
	case element.inLink:
		p.replace(element, "span", nil, buttonLook(declared))
	default:
		p.replace(element, "span", nil, nil)
	}
	p.output.WriteString(html.EscapeString(label))
	p.closeAbove(len(p.open) - 1)
	return true
}

// buttonLook is the style of a button that became a link or a span. A painted button gets a browser's black label under
// the sender's own colours, or the reader's link blue would land on the sender's paint.
func buttonLook(declared []declaration) []declaration {
	look := []declaration{{property: "display", value: "inline-block"}}
	if slices.ContainsFunc(declared, func(one declaration) bool { return strings.HasPrefix(one.property, "background") }) {
		look = append(look, declaration{property: "color", value: "#000"}, declaration{property: "text-decoration", value: "none"})
	}
	return append(look, declared...)
}

func vmlLook(token html.Token) []declaration {
	look := []declaration{
		{property: "display", value: "inline-block"}, {property: "padding", value: "10px 24px"},
		{property: "text-decoration", value: "none"},
	}
	filled := strings.ToLower(attributeValue(token, "filled"))
	if fill := attributeColour(attributeValue(token, "fillcolor")); fill != "" && !strings.HasPrefix(filled, "f") {
		look = append(look, declaration{property: "background-color", value: fill})
	}
	return look
}

// darkBody is the look of a box to stand in for a <body> with a dark background, which the cleaner drops with its
// colours: white text would be left on the reader's white page. A light body is left out on purpose, or most
// newsletters would sit in a coloured frame.
func darkBody(token html.Token, declared []declaration) []declaration {
	look := []declaration{
		{property: "background-color", value: attributeColour(attributeValue(token, "bgcolor"))},
		{property: "color", value: attributeColour(attributeValue(token, "text"))},
	}
	for _, one := range declared {
		if one.property == "color" || strings.HasPrefix(one.property, "background") {
			look = append(look, one)
		}
	}
	look = slices.DeleteFunc(look, func(one declaration) bool { return one.value == "" })
	dark := false
	for _, one := range look {
		if one.property == "background-color" || one.property == "background" {
			dark = isDark(one.value)
		}
	}
	if !dark {
		return nil
	}
	return append(look, declaration{property: "padding", value: "16px"})
}

// keptOnAnchor reports an attribute for which the cleaner keeps an <a> that leads nowhere.
func keptOnAnchor(attribute html.Attribute) bool {
	switch attribute.Key {
	case "style", "id", "title", "dir", "lang":
		return true
	}
	return false
}

func attributeValue(token html.Token, key string) string {
	for _, attribute := range token.Attr {
		if attribute.Key == key {
			return attribute.Val
		}
	}
	return ""
}

var lengthNumber = regexp.MustCompile(`^\s*\+?([0-9]+)(?:\.[0-9]*)?\s*(%?)`)

// plainLength writes the width or height of a picture as the cleaner knows it: a browser reads the number and passes over what stands
// behind it ("1px"), and the cleaner refused both.
func plainLength(value string) string {
	if number := lengthNumber.FindStringSubmatch(value); number != nil {
		return number[1] + number[2]
	}
	return value
}

// isInvisible reports the style of an element that says so by its visibility. A style sheet's is not read.
func isInvisible(declared []declaration) bool {
	value, important := "", false
	for _, one := range declared {
		if one.property == "visibility" && (one.important || !important) {
			value, important = one.value, one.important
		}
	}
	return strings.EqualFold(value, "hidden") || strings.EqualFold(value, "collapse")
}

var lineBreaks = strings.NewReplacer("\t", "", "\n", "", "\r", "")

// repairAddress writes an address the way a browser reads it: line ends inside it do not count, a space or a stray %
// stands for itself. The cleaner refuses all three, which left buttons that did nothing. "//host" and "www.host" lead
// nowhere on the reader's page, which has no address of its own.
func repairAddress(address string) string {
	address = strings.TrimSpace(lineBreaks.Replace(address))
	switch {
	case strings.HasPrefix(address, "//"):
		address = "https:" + address
	case hasPrefixFold(address, "www."):
		address = "https://" + address
	case hasPrefixFold(address, "mailto:"):
		address = "mailto:" + strings.TrimSpace(address[len("mailto:"):])
	case hasPrefixFold(address, "http:"), hasPrefixFold(address, "https:"):
	default:
		return address
	}
	var repaired strings.Builder
	query := false
	for i := 0; i < len(address); i++ {
		c := address[i]
		switch {
		case c == '?':
			query = true
		case c == '#':
			query = false
		}
		switch {
		case c <= ' ' || c == 0x7f:
			fmt.Fprintf(&repaired, "%%%02X", c)
		case c == '%' && !query && !(i+2 < len(address) && isHexDigit(address[i+1]) && isHexDigit(address[i+2])):
			repaired.WriteString("%25")
		default:
			repaired.WriteByte(c)
		}
	}
	return repaired.String()
}

func hasPrefixFold(text, prefix string) bool {
	return len(text) >= len(prefix) && strings.EqualFold(text[:len(prefix)], prefix)
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}
