package mail

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// declaration is one property of a style: the property in lower case, white space in the value collapsed, !important
// taken off it.
type declaration struct {
	property, value string
	important       bool
}

// maxStyleValue bounds a value, the addresses in it aside. No value in real mail comes near it, and the cleaner's CSS
// parser takes time that grows with the square of a value's length.
const maxStyleValue = 1024

// splitDeclarations reads a style the way a browser does: a declaration that makes no sense loses itself, never its
// neighbours. The cleaner's parser empties the whole attribute for one stray semicolon, missing colon or unclosed
// quote, which left white labels without the colour they stood on.
//
// A declaration with a backslash goes as well. In mail it is a hack for old Internet Explorer (width:100px\9), which
// browsers ignore, or a way to write url( that a check for url( does not see. Only in the address of a url() is it
// read: that comes out plain, with what would end the url() percent-encoded.
func splitDeclarations(style string) []declaration {
	var declarations []declaration
	var piece strings.Builder
	depth, broken, named := 0, false, false
	finish := func() {
		if one, ok := parseDeclaration(piece.String()); ok && !broken {
			declarations = append(declarations, one)
		}
		piece.Reset()
		depth, broken, named = 0, false, false
	}
	for i := 0; i < len(style); i++ {
		switch c := style[i]; {
		case c == '"' || c == '\'':
			end, escaped := i+1, false
			for end < len(style) && style[end] != c && style[end] != '\n' {
				if style[end] == '\\' {
					escaped = true
					end++
				}
				end++
			}
			if end >= len(style) || style[end] == '\n' {
				// Unclosed: it takes the rest of its line, or of the attribute, with it.
				broken = true
				i = end
				continue
			}
			text := style[i+1 : end]
			if strings.HasSuffix(piece.String(), "(") && endsWithURL(strings.TrimSuffix(piece.String(), "(")) {
				text = plainAddress(text)
			} else if escaped {
				broken = true
			}
			// The cleaner's scanner takes a string with a control character in it for an unclosed one.
			broken = broken || strings.ContainsFunc(text, unicode.IsControl)
			piece.WriteString(string(c) + text + string(c))
			i = end
		case c == '(' && endsWithURL(piece.String()) && !quoteFollows(style[i+1:]):
			// The parentheses of a bare url(…) hold no strings and no comments, only the address.
			end := strings.IndexByte(style[i:], ')')
			if end < 0 {
				broken = true
				i = len(style)
				continue
			}
			address := strings.TrimSpace(style[i+1 : i+end])
			broken = broken || strings.ContainsAny(address, "\"'( \t\n\f")
			piece.WriteString("(" + plainAddress(address) + ")")
			i += end
		case c == '/' && strings.HasPrefix(style[i:], "/*"):
			end := strings.Index(style[i+2:], "*/")
			if end < 0 {
				i = len(style)
				continue
			}
			i += end + 3
			writeSpace(&piece)
		case c == ';' && depth == 0:
			finish()
		case c == ';' || c == ':' && named:
			// No value a style may have here holds either, and the cleaner's parser would begin a declaration there.
			broken = true
		case c == ':':
			named = true
			piece.WriteByte(c)
		case c == '(' || c == '[' || c == '{':
			depth++
			broken = broken || c != '('
			piece.WriteByte(c)
		case c == ')' || c == ']' || c == '}':
			broken = broken || c != ')' || depth == 0
			depth = max(0, depth-1)
			piece.WriteByte(c)
			if c == '}' && depth == 0 {
				finish()
			}
		case c == '\\':
			broken = true
			i++
		case c == ' ' || c == '\t' || c == '\n' || c == '\f':
			writeSpace(&piece)
		default:
			piece.WriteByte(c)
		}
	}
	// A browser closes the parentheses that the end of the attribute left open.
	for ; depth > 0 && !broken; depth-- {
		piece.WriteByte(')')
	}
	finish()
	return declarations
}

// writeSpace writes white space as one space, and none at a beginning, where it says nothing.
func writeSpace(piece *strings.Builder) {
	if text := piece.String(); text != "" && text[len(text)-1] != ' ' && text[len(text)-1] != '(' {
		piece.WriteByte(' ')
	}
}

func endsWithURL(piece string) bool {
	return len(piece) >= 3 && strings.EqualFold(piece[len(piece)-3:], "url")
}

func quoteFollows(rest string) bool {
	rest = strings.TrimLeft(rest, " \t\n\f")
	return rest != "" && (rest[0] == '"' || rest[0] == '\'')
}

// cssAddress writes an address so that nothing in it can end a url(). Browsers read a backslash there as a slash.
var cssAddress = strings.NewReplacer("'", "%27", `"`, "%22", "(", "%28", ")", "%29", `\`, "/", " ", "%20", "\n", "", "\t", "")

// plainAddress reads the escapes of a url()'s address: \68 is h, and a backslash before anything else is that character.
func plainAddress(text string) string {
	if !strings.Contains(text, `\`) {
		return cssAddress.Replace(strings.TrimSpace(text))
	}
	var plain strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '\\' || i+1 == len(text) {
			plain.WriteByte(text[i])
			continue
		}
		end := i + 1
		for end < min(len(text), i+7) && isHexDigit(text[end]) {
			end++
		}
		if end == i+1 {
			i++
			plain.WriteByte(text[i])
			continue
		}
		code, _ := strconv.ParseUint(text[i+1:end], 16, 32)
		plain.WriteRune(rune(code))
		if end < len(text) && strings.IndexByte(" \t\n\f", text[end]) >= 0 {
			end++
		}
		i = end - 1
	}
	return cssAddress.Replace(strings.TrimSpace(plain.String()))
}

func parseDeclaration(piece string) (declaration, bool) {
	property, value, _ := strings.Cut(piece, ":")
	property, value = strings.TrimSpace(property), strings.TrimSpace(value)
	if !strings.HasPrefix(property, "--") {
		property = strings.ToLower(property)
	}
	important := false
	if at := strings.LastIndexByte(value, '!'); at >= 0 && strings.EqualFold(strings.TrimSpace(value[at+1:]), "important") {
		important, value = true, strings.TrimSpace(value[:at])
	}
	if value == "" || !isCSSName(property) {
		return declaration{}, false
	}
	if len(value) > maxStyleValue && len(remoteCSSURL.ReplaceAllString(value, "url()")) > maxStyleValue {
		return declaration{}, false
	}
	return declaration{property: property, value: value, important: important}, true
}

func isCSSName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-' || c == '_'
		if !letter && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return name != ""
}

// hashlessColours are the properties whose hex colour senders write without its #, which browsers read only in
// documents without a doctype. The reader's page has one.
var hashlessColours = map[string]bool{
	"color": true, "background-color": true, "border-color": true, "border-top-color": true, "border-right-color": true,
	"border-bottom-color": true, "border-left-color": true,
}

func isBareHex(value string) bool {
	if len(value) != 3 && len(value) != 6 {
		return false
	}
	for i := range len(value) {
		if !isHexDigit(value[i]) {
			return false
		}
	}
	return true
}

// inlineStyle writes the declarations as a style attribute. The important ones go last, where they win as they did
// before: the cleaner keeps the order and not the word. What the cleaner would refuse for its name alone is left out,
// since its parser is the slowest part of cleaning.
func inlineStyle(declarations []declaration, variables *variableScope) string {
	inLetters := slices.ContainsFunc(declarations, clipsToLetters)
	var style strings.Builder
	write := func(important bool) {
		for _, one := range declarations {
			if one.important != important || !keepsProperty(one.property) {
				continue
			}
			value, ok := variables.resolve(one.value)
			if !ok {
				continue
			}
			if strings.HasPrefix(one.property, "background") {
				if value = usableBackground(value); value == "" || inLetters {
					continue
				}
			}
			if isBareHex(value) && hashlessColours[one.property] {
				value = "#" + value
			}
			style.WriteString(one.property + ":" + value + ";")
		}
	}
	write(false)
	write(true)
	return style.String()
}

// clipsToLetters reports a background that shows only in the letters. The clip is not kept, and without it the colours
// would fill the whole box behind them.
func clipsToLetters(one declaration) bool {
	return strings.HasSuffix(one.property, "background-clip") && strings.Contains(one.value, "text")
}

func keepsProperty(property string) bool {
	return styleHandlers[strings.TrimPrefix(property, "-webkit-")] != nil
}

// variableScope answers var(--x): the values an element declares itself, then those of the whole document, and how much
// may still be expanded.
type variableScope struct {
	declared []declaration
	// own are the variables among declared, by name. They are gathered at the first var(), which few elements have.
	own, document map[string]string
	// budget is shared by the whole message: a few variables that name each other twice each double at every step.
	budget *int
}

// resolve replaces var(--x, fallback) by the variable's value or its fallback. With neither the declaration is no use,
// and an earlier one for the same property counts instead.
func (s *variableScope) resolve(value string) (string, bool) {
	if !strings.Contains(value, "var(") {
		return value, true
	}
	return s.expand(value, 4)
}

func (s *variableScope) expand(value string, depth int) (string, bool) {
	// A variable may hold a picture of megabytes, and be named by every element.
	if len(value) > maxStyleValue {
		return "", false
	}
	var resolved strings.Builder
	for {
		before, rest, found := strings.Cut(value, "var(")
		resolved.WriteString(before)
		if !found {
			return resolved.String(), resolved.Len() <= maxStyleValue
		}
		end := closingParenthesis(rest)
		if *s.budget--; end < 0 || depth == 0 || *s.budget < 0 || resolved.Len() > maxStyleValue {
			return "", false
		}
		name, replacement, hasFallback := strings.Cut(rest[:end], ",")
		if own, declared := s.value(strings.TrimSpace(name)); declared {
			replacement = own
		} else if !hasFallback {
			return "", false
		}
		replacement, ok := s.expand(strings.TrimSpace(replacement), depth-1)
		if !ok {
			return "", false
		}
		resolved.WriteString(replacement)
		value = rest[end+1:]
	}
}

func (s *variableScope) value(name string) (string, bool) {
	if s.own == nil {
		s.own = map[string]string{}
		for _, one := range s.declared {
			if strings.HasPrefix(one.property, "--") {
				s.own[one.property] = one.value
			}
		}
	}
	if value, ok := s.own[name]; ok {
		return value, true
	}
	value, ok := s.document[name]
	return value, ok
}

func closingParenthesis(text string) int {
	depth := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return -1
}

// paintProperties take a colour, and the backgrounds a gradient or a picture as well. They have a check of their own:
// the library knows no gradient and few spellings of a colour, and tries every way to cut a shorthand into parts, so a
// value of a dozen words kept it busy for minutes.
var paintProperties = map[string]bool{
	"color": true, "background": true, "background-color": true, "background-image": true, "text-decoration": true,
	"border": true, "border-top": true, "border-right": true, "border-bottom": true, "border-left": true,
	"border-color": true, "border-top-color": true, "border-right-color": true, "border-bottom-color": true,
	"border-left-color": true,
}

// paintFunctions are the functions such a value may call. None can fetch, run or name an element. url() is not among
// them, it has its own path in allowPaint; image-set(), cross-fade(), element(), src() and whatever comes next are
// refused for not being here.
var paintFunctions = map[string]bool{
	"rgb": true, "rgba": true, "hsl": true, "hsla": true, "hwb": true, "lab": true, "lch": true, "oklab": true, "oklch": true,
	"color": true, "color-mix": true, "linear-gradient": true, "radial-gradient": true, "conic-gradient": true,
	"repeating-linear-gradient": true, "repeating-radial-gradient": true, "repeating-conic-gradient": true,
	"-webkit-linear-gradient": true, "-webkit-radial-gradient": true, "-webkit-repeating-linear-gradient": true,
	"-webkit-repeating-radial-gradient": true,
}

var (
	paintCharacters = regexp.MustCompile(`^[#%,./() +0-9a-z-]+$`)
	functionCall    = regexp.MustCompile(`([a-z0-9-]*)\(`)
	// fontShorthand is what the library accepts for font, read in one pass.
	fontShorthand = regexp.MustCompile(`^(?:(?:[0-9.]+(?:%|[a-z]+)?|[a-z-]+|'[a-z -]+')(?:[ ,/]+|$))+$`)
)

// allowStyleValue is the cleaner's check of one value, in lower case and with its CSS escapes already read.
func allowStyleValue(property, value string, library func(string) bool) bool {
	switch {
	case value == "" || len(value) > maxStyleValue && !strings.Contains(value, "url("):
		return false
	case paintProperties[property]:
		return allowPaint(property, value)
	case narrowedSide.MatchString(value):
		return strings.HasPrefix(property, "padding-") || strings.HasPrefix(property, "margin-")
	case strings.ContainsAny(value, "()"):
		// No other property takes a function, url() least of all.
		return false
	case property == "font":
		return fontShorthand.MatchString(value)
	case property != "font-family" && strings.Count(value, " ") > 3:
		// Nothing left takes more than four words, and margin costs the library the cube of their number.
		return false
	}
	return library(value)
}

// allowPaint accepts a colour or a background. A url() is let through only for the pass after the cleaner to park, and
// what stands around it has to be paint by itself: image-set('https://…') beside a cid: picture would load on render.
func allowPaint(property, value string) bool {
	if strings.Contains(value, "url(") {
		if property != "background" && property != "background-image" {
			return false
		}
		parkable := true
		value = remoteCSSURL.ReplaceAllStringFunc(value, func(match string) string {
			parkable = parkable && allowStyleURL(cssURLTarget(match))
			return ""
		})
		if !parkable {
			return false
		}
		if value = strings.Trim(value, " ,"); value == "" {
			return true
		}
	}
	// Only a background clipped to the letters makes transparent text show, and that is not kept.
	if property == "color" && strings.Contains(value, "transparent") {
		return false
	}
	// Closed parentheses keep a browser reading the declarations as they were judged: an open one would take in the next.
	if len(value) > maxStyleValue || !paintCharacters.MatchString(value) || strings.Contains(value, "//") || !isBalanced(value) {
		return false
	}
	for _, call := range functionCall.FindAllStringSubmatch(value, -1) {
		if !paintFunctions[call[1]] {
			return false
		}
	}
	return true
}

func isBalanced(value string) bool {
	depth := 0
	for i := range len(value) {
		switch value[i] {
		case '(':
			depth++
		case ')':
			if depth--; depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

var firstColour = regexp.MustCompile(`(?i)#([0-9a-f]{8}|[0-9a-f]{6}|[0-9a-f]{3,4})\b|rgba?\(([^)]*)|` +
	`\b(black|navy|midnightblue|darkblue|maroon|darkred|darkgreen|darkslategr[ae]y|indigo|purple)\b`)

// isDark reports whether the first colour in a background is one white text reads on (4.5:1 or better).
func isDark(background string) bool {
	match := firstColour.FindStringSubmatch(remoteCSSURL.ReplaceAllString(background, ""))
	if match == nil {
		return false
	}
	if match[3] != "" {
		return true
	}
	channels := channelsOf(match[1], match[2])
	if channels == nil {
		return false
	}
	light := 0.0
	for i, weight := range []float64{0.2126, 0.7152, 0.0722} {
		channel := channels[i] / 255
		if channel <= 0.03928 {
			light += weight * channel / 12.92
		} else {
			light += weight * math.Pow((channel+0.055)/1.055, 2.4)
		}
	}
	return 1.05/(light+0.05) >= 4.5
}

// splitAtCommas cuts a list, as the layers of a background are, at its own commas.
func splitAtCommas(value string) []string {
	var items []string
	depth, quote, start := 0, byte(0), 0
	for i := 0; i < len(value); i++ {
		switch c := value[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == ',' && depth == 0:
			items = append(items, value[start:i])
			start = i + 1
		}
	}
	return append(items, value[start:])
}

// mapPictures rewrites the pictures of a background. A layer with nothing left in it is gone.
func mapPictures(background string, rewrite func(picture, address string) string) string {
	var layers []string
	for _, layer := range splitAtCommas(background) {
		layer = remoteCSSURL.ReplaceAllStringFunc(layer, func(picture string) string {
			return rewrite(picture, cssURLTarget(picture))
		})
		if layer = strings.Join(strings.Fields(layer), " "); layer != "" {
			layers = append(layers, layer)
		}
	}
	return strings.Join(layers, ", ")
}

// usableBackground takes out of a background the pictures nobody could show: an empty url(), a path on the sender's disk,
// SVG. The cleaner would refuse the colour beside them as well. Words that only place such a picture go with it, because
// a shorthand without a colour takes away the one the element has.
func usableBackground(value string) string {
	if !strings.Contains(strings.ToLower(value), "url(") {
		return value
	}
	lost := false
	rest := mapPictures(value, func(picture, address string) string {
		if allowStyleURL(strings.ToLower(address)) {
			return picture
		}
		lost = true
		return ""
	})
	if lost && !namesPaint(rest) {
		return ""
	}
	return rest
}

// channelsOf is red, green and blue of a colour that is more than half there, from 0 to 255: the digits of its hex or what stands in its
// rgb(). Nil when it cannot be read.
func channelsOf(hex, call string) []float64 {
	var channels []float64
	if hex != "" {
		if len(hex) < 6 {
			doubled := make([]byte, 0, 8)
			for i := range len(hex) {
				doubled = append(doubled, hex[i], hex[i])
			}
			hex = string(doubled)
		}
		for i := 0; i+2 <= len(hex); i += 2 {
			channel, _ := strconv.ParseUint(hex[i:i+2], 16, 8)
			channels = append(channels, float64(channel))
		}
		if len(channels) == 4 {
			channels[3] /= 255
		}
	} else {
		for _, part := range strings.FieldsFunc(call, func(r rune) bool { return r == ',' || r == ' ' || r == '/' }) {
			channel, err := strconv.ParseFloat(strings.TrimSuffix(part, "%"), 64)
			if err != nil {
				return nil
			}
			if strings.HasSuffix(part, "%") {
				if channel /= 100; len(channels) < 3 {
					channel *= 255
				}
			}
			channels = append(channels, channel)
		}
	}
	if len(channels) < 3 || len(channels) > 3 && channels[3] < 0.5 {
		return nil
	}
	return channels[:3]
}

var (
	redNames    = regexp.MustCompile(`(?i)^\s*(?:red|crimson|firebrick|orangered)\b`)
	markerNames = regexp.MustCompile(`(?i)^\s*(?:yellow|gold|orange|lime|aqua|cyan|fuchsia|magenta|red)\b`)
)

func plainChannels(colour string) []float64 {
	match := firstColour.FindStringSubmatch(colour)
	if match == nil || match[3] != "" {
		return nil
	}
	return channelsOf(match[1], match[2])
}

// isRed reports the red somebody writes in to be seen, from Outlook's dark red to a bright one.
func isRed(colour string) bool {
	channels := plainChannels(colour)
	return redNames.MatchString(colour) || channels != nil && channels[0] >= 160 && max(channels[1], channels[2]) <= 80
}

// isColourful reports a colour that is no grey and no white, nor a tint one hardly sees.
func isColourful(colour string) bool {
	channels := plainChannels(colour)
	return markerNames.MatchString(colour) || channels != nil && slices.Max(channels)-slices.Min(channels) >= 60
}

var backgroundPlacing = regexp.MustCompile(`(?i)^(?:(?:[0-9.+-]+(?:%|[a-z]+)?|repeat(?:-[xy])?|no-repeat|space|round|` +
	`scroll|fixed|local|left|right|top|bottom|center|auto|cover|contain|none|(?:border|padding|content)-box)(?:[ /,]+|$))*$`)

// namesPaint reports whether what is left of a background says more than where its picture goes.
func namesPaint(background string) bool { return !backgroundPlacing.MatchString(background) }

// attributeColour is an old colour attribute (bgcolor, text, fillcolor) as CSS writes it, or "". Browsers read
// "C74634" there without a #, and Office appends a theme index.
func attributeColour(value string) string {
	value, _, _ = strings.Cut(value, " [")
	value = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), ";"))
	if isBareHex(value) {
		return "#" + value
	}
	if !cssColorValue.MatchString(value) {
		return ""
	}
	return value
}
