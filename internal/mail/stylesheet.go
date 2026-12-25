package mail

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

const (
	// maxSheetRules is how many selectors of a message are read, maxSelectorParts how long one may be.
	maxSheetRules    = 2_000
	maxSelectorParts = 8
	// maxSheetSteps is how often a tag, class or id of a selector is held against an element, in the whole message.
	maxSheetSteps = 4_000_000
	// maxSheetBytes is what the rules may add to a message. Cleaned bodies are kept on the device by the hundred.
	maxSheetBytes = 512 << 10
)

// styleSheet is what the <style> blocks of a message say about its elements by tag, class and id. The cleaner keeps
// neither the blocks nor the classes, so the pass before it writes what applies into each element's own style, where it
// is checked like any other.
//
// Only what holds without a condition is read: no media query, no :hover, no attribute selector (Outlook's dark mode
// hacks are written with those).
type styleSheet struct {
	// rules are filed under the last class, id or tag of their selector: an element is held only against its own.
	rules     map[string][]styleRule
	variables map[string]string
	// ownRootSize is set when the document's text size is not 16 pixels, which every length in rem counts from.
	ownRootSize bool
	count       int
	steps       int
	bytes       int
}

type styleRule struct {
	parts        []selectorPart
	specificity  int
	order        int
	declarations []declaration
	bytes        int
}

// selectorPart is one element of a selector: "td.button" of ".card > td.button a".
type selectorPart struct {
	tag   string
	marks []string
	// child is set when the element has to stand directly in the one before.
	child bool
}

func newStyleSheet() styleSheet {
	return styleSheet{rules: map[string][]styleRule{}, variables: map[string]string{}, steps: maxSheetSteps, bytes: maxSheetBytes}
}

var (
	// An unclosed comment runs to the end, as in a browser. Looked for only with its end, every "<!--" after it would
	// be a new search through the rest of the text.
	cssNoise = regexp.MustCompile(`(?s)/\*.*?(?:\*/|\z)|<!--|-->`)
	// onScreen is a media list without a condition: "all", "screen", "only screen", "screen, print".
	onScreen = regexp.MustCompile(`(?i)(?:^|,)\s*(?:only\s+)?(?:all|screen)\s*(?:,|$)`)
)

// readsStyle reports whether a <style> element holds CSS for every reader.
func readsStyle(token html.Token) bool {
	media, kind := attributeValue(token, "media"), strings.TrimSpace(attributeValue(token, "type"))
	return (strings.TrimSpace(media) == "" || onScreen.MatchString(media)) && (kind == "" || strings.EqualFold(kind, "text/css"))
}

func (s *styleSheet) read(text string) { s.readRules(cssNoise.ReplaceAllString(text, " "), 0) }

func (s *styleSheet) readRules(text string, depth int) {
	for s.count < maxSheetRules {
		text = strings.TrimSpace(text)
		ends := "{"
		if strings.HasPrefix(text, "@") {
			ends = "{;" // @import and @charset have no block
		}
		end := strings.IndexAny(text, ends)
		if end < 0 {
			return
		}
		head, ended := strings.TrimSpace(text[:end]), text[end]
		if text = text[end+1:]; ended == ';' {
			continue
		}
		var block string
		block, text = cssBlock(text)
		switch {
		case ends == "{":
			s.addRule(head, block)
		case depth < 4 && hasPrefixFold(head, "@media") && onScreen.MatchString(head[len("@media"):]):
			s.readRules(block, depth+1)
		}
	}
}

// cssBlock splits the text after a { at its }.
func cssBlock(text string) (block, rest string) {
	depth := 0
	for i := 0; i < len(text); i++ {
		switch c := text[i]; c {
		case '\\':
			i++
		case '"', '\'':
			for i++; i < len(text) && text[i] != c && text[i] != '\n'; i++ {
				if text[i] == '\\' {
					i++
				}
			}
		case '{':
			depth++
		case '}':
			if depth == 0 {
				return text[:i], text[i+1:]
			}
			depth--
		}
	}
	return text, ""
}

func (s *styleSheet) addRule(selectors, block string) {
	var kept, variables []declaration
	bytes := 0
	keep := func(one declaration) {
		bytes += len(one.property) + len(one.value) + 2
		kept = append(kept, one)
	}
	for _, one := range splitDeclarations(block) {
		if strings.HasPrefix(one.property, "--") {
			variables = append(variables, one)
			keep(one)
		} else if fitted, ok := fitToReader(one); ok && (keepsProperty(fitted.property) || clipsToLetters(fitted)) {
			if fitted.property == "width" && fitted.value == "100%" {
				// Its padding is meant to count: what says so is most often a rule for *, which is not read.
				keep(declaration{property: "box-sizing", value: "border-box"})
			}
			keep(fitted)
		}
	}
	if len(kept) == 0 {
		return
	}
	sizesText := slices.ContainsFunc(kept, func(one declaration) bool {
		return one.property == "font-size" && one.value != "16px" && one.value != "100%"
	})
	for _, selector := range splitAtCommas(selectors) {
		if s.count >= maxSheetRules {
			return
		}
		selector = strings.TrimSpace(selector)
		if selector == ":root" || selector == "*" || selector == "html" || selector == "body" {
			for _, one := range variables {
				s.variables[one.property] = one.value
			}
			variables = nil
		}
		s.ownRootSize = s.ownRootSize || sizesText && (selector == ":root" || selector == "html")
		parts, specificity, ok := readSelector(selector)
		if !ok {
			continue
		}
		last := parts[len(parts)-1]
		key := last.tag
		if len(last.marks) > 0 {
			key = last.marks[len(last.marks)-1]
		}
		s.rules[key] = append(s.rules[key], styleRule{parts, specificity, s.count, kept, bytes})
		s.count++
	}
}

var (
	// unvisited is the one state a link in the reader has: it keeps no history. A rule for :visited must not count, or
	// every link of a mail written in Outlook, which colours both, came out purple.
	unvisited    = regexp.MustCompile(`(?i):(?:link|any-link)\b`)
	plainPart    = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9-]*)?((?:[.#][\w-]+)*)$`)
	selectorMark = regexp.MustCompile(`[.#][\w-]+`)
)

func readSelector(selector string) (parts []selectorPart, specificity int, ok bool) {
	specificity = 1_000 * len(unvisited.FindAllStringIndex(selector, -1))
	selector = strings.ReplaceAll(unvisited.ReplaceAllString(selector, ""), ">", " > ")
	child := false
	for _, word := range strings.Fields(selector) {
		if word == ">" {
			if child || len(parts) == 0 {
				return nil, 0, false
			}
			child = true
			continue
		}
		match := plainPart.FindStringSubmatch(word)
		if match == nil || len(parts) == maxSelectorParts {
			return nil, 0, false
		}
		part := selectorPart{tag: strings.ToLower(match[1]), marks: selectorMark.FindAllString(match[2], -1), child: child}
		for _, mark := range part.marks {
			if mark[0] == '#' {
				specificity += 1_000_000
			} else {
				specificity += 1_000
			}
		}
		if part.tag != "" {
			specificity++
		}
		parts, child = append(parts, part), false
	}
	return parts, specificity, len(parts) > 0 && !child
}

const (
	// widestOnPhone is a width that fits beside the margins of every phone, smallestFromSheet a size still read there.
	widestOnPhone     = 320
	smallestFromSheet = 13
)

var (
	zeroSize = regexp.MustCompile(`^0+(?:\.0*)?(?:[a-z]+|%)?$`)
	farOff   = regexp.MustCompile(`(?:^|\s)-\d{3,}`)
)

// pixelsOf is a length in pixels or points as pixels, else 0.
func pixelsOf(value string) float64 {
	number, points := strings.CutSuffix(value, "pt")
	pixels, err := strconv.ParseFloat(strings.TrimSuffix(number, "px"), 64)
	if err != nil {
		return 0
	}
	if points {
		pixels *= 4.0 / 3
	}
	return pixels
}

// fitToReader is a sheet's declaration as the reader can take it over, or none.
//
// A sheet is written for a wide window and takes back in a media query, which is not read, what does not suit a phone.
// So nothing in it hides anything: the same rule shows it again elsewhere. Nothing in it holds a width a phone does not
// have, or the reader would shrink the whole message to fit. And small print stays large enough to read there, but for a
// size of a pixel or two, which is how a preheader hides.
func fitToReader(one declaration) (declaration, bool) {
	value := strings.ToLower(one.value)
	pixels := pixelsOf(value)
	switch one.property {
	case "display":
		return one, value != "none"
	case "font-size":
		if pixels >= 6 && pixels < smallestFromSheet {
			one.value = strconv.Itoa(smallestFromSheet) + "px"
		}
		return one, !zeroSize.MatchString(value)
	case "line-height", "opacity", "max-width":
		return one, !zeroSize.MatchString(value)
	case "text-indent", "margin", "margin-left", "margin-top":
		return one, !farOff.MatchString(value)
	case "width":
		if pixels > widestOnPhone {
			one.property = "max-width"
		}
		return one, value == "100%" || value == "auto" || pixels > 0
	case "height", "min-height":
		// A height was meant for text at its first size, and nothing cuts off what flows over it. One of the window's size
		// has no end in a reader that is as high as the message.
		one.property = "min-height"
		return one, pixels > 0
	case "min-width", "max-height", "float", "clear", "table-layout", "font",
		"white-space", "word-break", "word-wrap", "overflow-wrap":
		return one, false
	}
	return one, true
}

const (
	// phoneSide is the space beside its words that a box keeps on a phone, however much a sheet gives it.
	phoneSide = 24
	// A button may have more: up to buttonSide beside its words, with no more than buttonHeight above them.
	buttonSide, buttonHeight = 64, 20
)

var (
	// narrowedSide is what narrowSides writes: phoneSide on a phone, and all that was asked for, up to 100 pixels, in a
	// window of 600. It is the one function the cleaner lets into a length.
	narrowedSide = regexp.MustCompile(`^min\([0-9.]{1,8}px, max\(24px, 40vw - 140px\)\)$`)
	// sideBoxes hold running text. Lists need their indent for the numbers, links and buttons their look.
	sideBoxes = map[string]bool{
		"table": true, "td": true, "th": true, "div": true, "p": true, "center": true, "section": true, "article": true,
		"header": true, "footer": true, "main": true, "h1": true, "h2": true, "h3": true, "h4": true,
	}
)

// narrowSides adds to a sheet's paddings and margins what gives them up on a phone, where the words between 96 pixels on
// either side stood two or three to a line. Senders take such sides back in a media query, which is not read. A cell
// that a button is drawn with keeps its sides: they squeeze nothing, and it would look like another button.
func (s *styleSheet) narrowSides(ruled, own []declaration, painted bool) []declaration {
	if !slices.ContainsFunc(ruled, func(one declaration) bool { left, right := wideSides(one); return left+right > 0 }) {
		return ruled
	}
	above := 0.0
	for _, one := range slices.Concat(ruled, own) {
		if one.property == "padding" || one.property == "padding-top" {
			above = pixelsOf(strings.ToLower(strings.Fields(one.value)[0]))
		}
	}
	button := painted && above > 0 && above <= buttonHeight
	narrowed := make([]declaration, 0, len(ruled)+2)
	for _, one := range ruled {
		narrowed = append(narrowed, one)
		left, right := wideSides(one)
		kind, _, _ := strings.Cut(one.property, "-")
		for i, pixels := range []float64{left, right} {
			if pixels == 0 || button && pixels <= buttonSide || s.bytes < 0 {
				continue
			}
			side := declaration{property: kind + []string{"-left", "-right"}[i], important: one.important}
			side.value = "min(" + strconv.FormatFloat(pixels, 'f', -1, 64) + "px, max(24px, 40vw - 140px))"
			s.bytes -= len(side.property) + len(side.value) + 2
			narrowed = append(narrowed, side)
		}
	}
	return narrowed
}

// wideSides are the sides of a padding or margin that a phone has no room for, in pixels, else 0.
func wideSides(one declaration) (left, right float64) {
	wide := func(value string) float64 {
		value = strings.ToLower(value)
		if pixels := pixelsOf(value); pixels > phoneSide && (strings.HasSuffix(value, "px") || strings.HasSuffix(value, "pt")) {
			return math.Round(pixels)
		}
		return 0
	}
	switch one.property {
	case "padding-left", "margin-left":
		return wide(one.value), 0
	case "padding-right", "margin-right":
		return 0, wide(one.value)
	case "padding", "margin":
		sides := strings.Fields(one.value)
		if right = wide(sides[min(1, len(sides)-1)]); len(sides) == 4 {
			return wide(sides[3]), right
		}
		return right, right
	}
	return 0, 0
}

// isPainted reports whether an element stands out from the page by a colour or a frame. White is the page's own.
func isPainted(token html.Token, ruled, own []declaration, painted bool) bool {
	ground := func(colour string) bool {
		switch strings.ToLower(strings.TrimSpace(colour)) {
		case "#fff", "#ffffff", "fff", "ffffff", "white", "transparent", "none":
			return false
		}
		return true
	}
	if colour := attributeValue(token, "bgcolor"); colour != "" {
		painted = ground(colour)
	}
	for _, declared := range [][]declaration{ruled, own} {
		for _, one := range declared {
			switch {
			case strings.HasPrefix(one.property, "background"):
				painted = ground(one.value)
			case one.property == "border" && !strings.HasPrefix(one.value, "0") && !strings.EqualFold(one.value, "none"):
				painted = true
			}
		}
	}
	return painted
}

// fitToElement leaves out what of a sheet would undo the readers' own rules for this element. A picture is narrowed to
// fit and keeps its proportions, which a least height would take from it. A table with a fixed width is held inside the
// window by a limit of 100% on the web, which the sheet's own limit would take the place of.
func (s *styleSheet) fitToElement(token html.Token, ruled, own []declaration, painted bool) []declaration {
	if sideBoxes[token.Data] {
		ruled = s.narrowSides(ruled, own, painted)
	}
	if token.Data != "img" && token.Data != "table" {
		return ruled
	}
	width := attributeValue(token, "width")
	for _, important := range []bool{false, true} {
		for _, one := range slices.Concat(ruled, own) {
			if one.property == "width" && one.important == important {
				width = one.value
			}
		}
	}
	return slices.DeleteFunc(ruled, func(one declaration) bool {
		return one.property == "min-height" && token.Data == "img" ||
			one.property == "max-width" && pixelsOf(one.value) > widestOnPhone && pixelsOf(width) > widestOnPhone
	})
}

// marksOf are an element's classes and id as selectors write them.
func marksOf(token html.Token) []string {
	var marks []string
	for _, class := range strings.Fields(attributeValue(token, "class")) {
		if mark := "." + class; len(marks) < 32 && !slices.Contains(marks, mark) {
			marks = append(marks, mark)
		}
	}
	if id := strings.TrimSpace(attributeValue(token, "id")); id != "" {
		marks = append(marks, "#"+id)
	}
	return marks
}

var rootLength = regexp.MustCompile(`[0-9.]rem\b`)

// declarations are what the sheet says about the last element of path, the weakest first.
func (s *styleSheet) declarations(path []openElement) []declaration {
	if s.count == 0 || s.bytes < 0 || s.steps <= 0 {
		return nil
	}
	var matched []*styleRule
	collect := func(key string) {
		rules := s.rules[key]
		for i := 0; i < len(rules) && s.steps > 0; i++ {
			if s.matches(rules[i].parts, path) {
				matched = append(matched, &rules[i])
			}
		}
	}
	element := path[len(path)-1]
	collect(element.name)
	for _, mark := range element.marks {
		collect(mark)
	}
	slices.SortFunc(matched, func(a, b *styleRule) int {
		return cmp.Or(cmp.Compare(a.specificity, b.specificity), cmp.Compare(a.order, b.order))
	})
	for _, rule := range matched {
		s.bytes -= rule.bytes
	}
	if s.bytes < 0 || s.steps <= 0 {
		return nil // all or nothing: half of a rule's colours are worse than none
	}
	var declared []declaration
	for _, rule := range matched {
		declared = append(declared, rule.declarations...)
	}
	if s.ownRootSize {
		// The reader's document has 16 pixels: 1.6rem of a document with 10 would be half as large again.
		declared = slices.DeleteFunc(declared, func(one declaration) bool { return rootLength.MatchString(one.value) })
	}
	return declared
}

// matches holds a selector against an element and what it stands in. The selector is taken apart at its spaces, and
// each piece placed as close to the element as it fits: that leaves the most room for the pieces before it.
func (s *styleSheet) matches(parts []selectorPart, path []openElement) bool {
	at, end := len(path)-1, len(parts)
	for end > 0 {
		start := end - 1
		for parts[start].child {
			start--
		}
		for !s.fits(parts[start:end], path[:at+1]) {
			if at--; end == len(parts) || at < 0 || at < len(path)-1-maxRepairReach {
				return false
			}
		}
		at -= end - start
		end = start
	}
	return true
}

// fits reports whether the last elements of path are the parts, each directly in the one before.
func (s *styleSheet) fits(parts []selectorPart, path []openElement) bool {
	if len(path) < len(parts) {
		return false
	}
	path = path[len(path)-len(parts):]
	for i, part := range parts {
		s.steps -= 1 + len(part.marks)
		if part.tag != "" && part.tag != path[i].name {
			return false
		}
		for _, mark := range part.marks {
			if !slices.Contains(path[i].marks, mark) {
				return false
			}
		}
	}
	return true
}
