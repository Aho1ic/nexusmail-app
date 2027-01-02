package mail

import (
	"bytes"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

const (
	// remoteSourceAttribute is where blockRemoteImages parks the address of a picture until the person asks for pictures.
	remoteSourceAttribute = "data-nexusmail-remote-src"
	// remoteBackgroundAttribute is where it parks those of a background, joined with "|||".
	remoteBackgroundAttribute = "data-nexusmail-remote-style-bg"
	// trackerAttribute stands on what is left of a picture that was there to be fetched and not to be seen: nothing else of it
	// is kept, so no later yes to pictures can ask for it. A sender cannot write the mark, the cleaner drops what it does not
	// know, and in a text or an attribute "<" is escaped. The app counts these tags.
	trackerAttribute = "data-nexusmail-tracker"
)

// DropTrackers takes the counting pictures out of a cleaned page (isTracker) and leaves a mark where each of them stood.
//
// It is a step of its own and not part of the cleaner: what temporary mail and the self-hosted server store goes through the
// cleaner too, and an address taken out there would be gone for good.
//
// A picture that is hidden and yet has the size of a real one is mostly the phone's version of a banner, which a rule for small
// screens would have shown and the cleaner does not keep. It can never be seen here, so it loses its address as well, but it is
// not counted: the number the person reads has to be true.
//
// A background picture can count as an <img> does. It is there to be fetched only where the element it is behind is a dot, or is empty
// and has no height of its own, and where its address serves nothing else (seenBackgrounds).
//
// Not covered: counting by a link, by a picture in an element that is hidden itself, and by the background of an element that is
// seen: that one is a picture like any other, and waits for the person's yes.
func DropTrackers(cleaned string) string {
	if !strings.Contains(cleaned, remoteSourceAttribute) && !strings.Contains(cleaned, remoteBackgroundAttribute) {
		return cleaned
	}
	tokenizer := html.NewTokenizer(strings.NewReader(cleaned))
	var output strings.Builder
	output.Grow(len(cleaned))
	// box is a start tag whose background is a tracker's if nothing stands in it: what comes next says so.
	var box struct {
		tag   string
		token html.Token
	}
	for {
		kind := tokenizer.Next()
		raw := tokenizer.Raw()
		if box.tag != "" {
			if kind == html.EndTagToken && string(raw) == "</"+box.token.Data+">" {
				writeWithoutBackground(&output, box.token, nil, 1)
			} else {
				output.WriteString(box.tag)
			}
			box.tag = ""
		}
		if kind == html.ErrorToken {
			return output.String()
		}
		isPicture := bytes.HasPrefix(raw, []byte("<img")) && bytes.Contains(raw, []byte(remoteSourceAttribute))
		if !isPicture && (kind != html.StartTagToken && kind != html.SelfClosingTagToken || !bytes.Contains(raw, []byte(remoteBackgroundAttribute))) {
			output.Write(raw)
			continue
		}
		// Token may change the bytes Raw returns.
		tag := string(raw)
		token := tokenizer.Token()
		address := attributeValue(token, remoteSourceAttribute)
		switch {
		case !isPicture:
			kept, dropped := seenBackgrounds(token)
			switch {
			case dropped > 0 || len(kept) == 0:
				writeWithoutBackground(&output, token, kept, dropped)
			case kind == html.StartTagToken && isFlatWhenEmpty(token):
				box.tag, box.token = tag, token
			default:
				output.WriteString(tag)
			}
		case token.Data != "img" || address == "":
			output.WriteString(tag)
		case isTracker(token, address):
			output.WriteString(trackerMark)
		case isHiddenPicture(token):
			output.WriteString(without(token, remoteSourceAttribute).String())
		default:
			output.WriteString(tag)
		}
	}
}

const trackerMark = `<img ` + trackerAttribute + `="">`

func without(token html.Token, key string) html.Token {
	token.Attr = slices.DeleteFunc(slices.Clone(token.Attr), func(attribute html.Attribute) bool { return attribute.Key == key })
	return token
}

// seenBackgrounds are the background pictures of an element that can be seen, and how many are there to be fetched only. An element that
// is hidden has none that can be seen, and none that is counted: mostly it is the phone's version of a banner.
func seenBackgrounds(token html.Token) (seen []string, trackers int) {
	isDot, isHidden := isDotBox(token), isHiddenPicture(token)
	for _, address := range strings.Split(attributeValue(token, remoteBackgroundAttribute), "|||") {
		switch {
		case isDot, servesTrackers(address):
			trackers++
		case !isHidden:
			seen = append(seen, address)
		}
	}
	return seen, trackers
}

// isDotBox reports a box that is a dot whatever stands in it. A cell is not one: it grows with what it holds. Nor is a box of no height
// with a padding, which is how a picture keeps its shape at any width.
func isDotBox(token html.Token) bool {
	switch token.Data {
	case "table", "tbody", "thead", "tfoot", "tr", "td", "th":
		return false
	}
	return hasDotSides(token) && !declaresAny(token, "padding", "min-", "aspect-ratio", "border")
}

// hasDotSides reports that what the element says of its size makes it a dot, or nothing at all.
func hasDotSides(token html.Token) bool {
	width, saysWidth := declaredSide(token, "width")
	height, saysHeight := declaredSide(token, "height")
	return saysWidth && width == 0 || saysHeight && height == 0 || saysWidth && saysHeight && width <= largestDot && height <= largestDot
}

// declaresAny reports whether the element's own style says anything under one of these beginnings of a property.
func declaresAny(token html.Token, beginnings ...string) bool {
	return slices.ContainsFunc(splitDeclarations(attributeValue(token, "style")), func(one declaration) bool {
		return slices.ContainsFunc(beginnings, func(beginning string) bool { return strings.HasPrefix(one.property, beginning) })
	})
}

// writeWithoutBackground writes an element's tag with these of its background pictures alone, and the marks of the trackers: inside it, or
// before it where nothing stands inside. Between rows and cells there is no place for one, and it is not counted.
func writeWithoutBackground(output *strings.Builder, token html.Token, seen []string, trackers int) {
	marks := strings.Repeat(trackerMark, trackers)
	if len(seen) == 0 {
		token = without(token, remoteBackgroundAttribute)
	} else {
		token.Attr = slices.Clone(token.Attr)
		for i := range token.Attr {
			if token.Attr[i].Key == remoteBackgroundAttribute {
				token.Attr[i].Val = strings.Join(seen, "|||")
			}
		}
	}
	switch token.Data {
	case "table", "hr", "br", "img":
		output.WriteString(marks + token.String())
	case "tbody", "thead", "tfoot", "tr", "col", "colgroup":
		output.WriteString(token.String())
	default:
		output.WriteString(token.String() + marks)
	}
}

// isFlatWhenEmpty reports an element that has no height worth seeing as long as nothing stands in it: a box without a height, or a cell
// that says it is a dot.
func isFlatWhenEmpty(token html.Token) bool {
	switch token.Data {
	case "td", "th":
		return hasDotSides(token) && !declaresAny(token, "padding", "min-", "border")
	case "div", "p", "span", "center", "section", "article", "header", "footer":
		return attributeValue(token, "height") == "" &&
			!declaresAny(token, "height", "min-", "padding", "border", "aspect-ratio", "position", "inset", "flex", "grid", "display")
	}
	return false
}

// isTracker reports a remote picture that is there to be fetched, not to be seen: a dot, one without any width or height, one
// that is hidden and does not say that it is larger than a dot, or one from an address that serves nothing else.
//
// A line of 600 by 1 is a line, and is not counted. It stays blocked like any picture until pictures are shown.
func isTracker(token html.Token, address string) bool {
	if hasDotSides(token) {
		return true
	}
	if isHiddenPicture(token) {
		width, saysWidth := declaredSide(token, "width")
		height, saysHeight := declaredSide(token, "height")
		return !(saysWidth && width > largestDot) && !(saysHeight && height > largestDot)
	}
	return servesTrackers(address)
}

// largestDot is the longest side, in points, of what nobody is meant to see.
const largestDot = 2

// isHiddenPicture reports a picture whose own style keeps it from being seen. One hidden by its visibility comes from repairHTML with
// this display.
func isHiddenPicture(token html.Token) bool {
	hidden := false
	for _, one := range splitDeclarations(attributeValue(token, "style")) {
		switch one.property {
		case "display":
			hidden = strings.EqualFold(one.value, "none")
		case "opacity":
			if opacity, err := strconv.ParseFloat(strings.TrimSuffix(one.value, "%"), 64); err == nil && opacity <= 0 {
				return true
			}
		}
	}
	return hidden
}

// declaredSide is a picture's width or height in points, when it says so: its style first, as in a browser, then the attribute. A
// share of what stands round it says nothing, unless it is none.
func declaredSide(token html.Token, side string) (points float64, said bool) {
	declared := attributeValue(token, side)
	for _, one := range splitDeclarations(attributeValue(token, "style")) {
		if one.property == side {
			declared = one.value
		}
	}
	number := strings.ToLower(strings.TrimSpace(declared))
	unit := strings.TrimLeft(number, "+-.0123456789")
	points, err := strconv.ParseFloat(strings.TrimSuffix(number, unit), 64)
	if err != nil || points < 0 || points > 0 && unit != "" && unit != "px" {
		return 0, false
	}
	return points, true
}

// trackerAddresses are the addresses under which a service serves the picture that counts who opened a mail, and no other, as the
// service itself says in public: AWS on the open tracking of SES, Mailchimp on that of Mandrill, Meta on its pixel. It is short on
// purpose. The counting pictures of the other services say that they are a dot, which is enough.
var trackerAddresses = []struct{ host, path string }{
	{"awstrack.me", "/"},
	{"mandrillapp.com", "/track/open"},
	{"facebook.com", "/tr"},
}

func servesTrackers(address string) bool {
	host := strings.TrimSuffix(remoteHost(address), ".")
	path := remotePath(address)
	for _, known := range trackerAddresses {
		if (host == known.host || strings.HasSuffix(host, "."+known.host)) && isUnder(path, known.path) {
			return true
		}
	}
	return false
}

// isUnder reports whether a path is prefix, goes on under it, or names a file by it: /tr is not the beginning of /translate.
func isUnder(path, prefix string) bool {
	rest, found := strings.CutPrefix(path, prefix)
	return found && (rest == "" || strings.HasSuffix(prefix, "/") || rest[0] == '/' || rest[0] == '.')
}

// remotePath is the path a browser would ask remoteHost for, "/" for none.
func remotePath(address string) string {
	address = strings.ToLower(urlNoise.Replace(strings.TrimSpace(address)))
	for _, scheme := range []string{"https:", "http:"} {
		address = strings.TrimPrefix(address, scheme)
	}
	address = strings.TrimLeft(address, "/")
	if end := strings.IndexAny(address, "?#"); end >= 0 {
		address = address[:end]
	}
	if start := strings.IndexByte(address, '/'); start >= 0 {
		return address[start:]
	}
	return "/"
}
