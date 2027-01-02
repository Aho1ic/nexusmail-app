package mail

import (
	"mime"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	message "github.com/emersion/go-message"
)

// AttachmentFilename is the name a part gives its file, from the parameters of its Content-Disposition and its
// Content-Type as an IMAP server lists them (BODYSTRUCTURE), with their keys in lower case. Empty when it gives none.
func AttachmentFilename(disposition, contentType map[string]string) string {
	name := parameterNamed("filename", pairsOf(disposition))
	if name == "" {
		name = parameterNamed("name", pairsOf(contentType))
	}
	return cleanFilename(name)
}

// declaredFilename is what a part calls its file, as it wrote it: the disposition's filename, else the type's name.
func declaredFilename(h message.Header) string {
	if name := headerParameter(h.Get("Content-Disposition"), "filename"); name != "" {
		return name
	}
	return headerParameter(h.Get("Content-Type"), "name")
}

// cleanFilename is a declared name as it is shown and saved: decoded, without a path, and without the characters nobody
// sees. One of those turns the letters after it round, and "report-U+202E-fdp.exe" reads as a PDF.
func cleanFilename(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf) {
			return -1
		}
		return r
	}, decodeHeader(name))
	name = strings.TrimSpace(filepath.Base(name))
	if name == "." || name == string(filepath.Separator) {
		return ""
	}
	return name
}

// headerParameter is one parameter of a Content-Type or Content-Disposition value. The standard library gives up on the
// whole value at the first thing it does not expect, such as a name with a space or a Chinese character and no quotes,
// and leaves out a name in any charset but UTF-8 without a word; both are read here all the same.
func headerParameter(value, key string) string {
	_, parameters, err := mime.ParseMediaType(value)
	if err == nil && utf8.ValidString(value) && !strings.Contains(strings.ToLower(value), key+"*") {
		return parameters[key]
	}
	if name := parameterNamed(key, splitParameters(value)); name != "" {
		return name
	}
	return parameters[key]
}

type headerPair struct{ key, value string }

func pairsOf(parameters map[string]string) []headerPair {
	pairs := make([]headerPair, 0, len(parameters))
	for key, value := range parameters {
		pairs = append(pairs, headerPair{key: key, value: value})
	}
	return pairs
}

// splitParameters reads the parameters behind the first semicolon: an unquoted value runs to the next semicolon,
// whatever is in it, and a quoted one nobody closed to the end.
func splitParameters(value string) []headerPair {
	_, rest, _ := strings.Cut(value, ";")
	var pairs []headerPair
	for rest != "" {
		end := strings.IndexAny(rest, "=;")
		if end < 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(rest[:end]))
		if rest[end] == ';' {
			rest = rest[end+1:]
			continue
		}
		rest = strings.TrimLeft(rest[end+1:], " \t")
		if !strings.HasPrefix(rest, `"`) {
			var plain string
			plain, rest, _ = strings.Cut(rest, ";")
			pairs = append(pairs, headerPair{key: key, value: strings.TrimSpace(plain)})
			continue
		}
		var quoted strings.Builder
		at := 1
		for ; at < len(rest) && rest[at] != '"'; at++ {
			// The second byte of a GBK character can be a backslash, which then escapes nothing.
			if rest[at] == '\\' && at+1 < len(rest) && rest[at-1] < utf8.RuneSelf {
				at++
			}
			quoted.WriteByte(rest[at])
		}
		pairs = append(pairs, headerPair{key: key, value: quoted.String()})
		_, rest, _ = strings.Cut(rest[min(at+1, len(rest)):], ";")
	}
	return pairs
}

// parameterNamed puts together the value of key: written plainly, with its charset (key*, RFC 2231), or in numbered
// pieces (key*0, key*1*). One with a charset goes before the plain one, which is then a stand-in for old programs.
func parameterNamed(key string, pairs []headerPair) string {
	var plain, extended string
	pieces := map[int]headerPair{}
	for _, pair := range pairs {
		if pair.key == key {
			if plain == "" {
				plain = pair.value
			}
			continue
		}
		suffix, ok := strings.CutPrefix(pair.key, key+"*")
		if !ok {
			continue
		}
		if suffix == "" {
			if extended == "" {
				extended = decodeExtended(pair.value)
			}
			continue
		}
		if number, err := strconv.Atoi(strings.TrimSuffix(suffix, "*")); err == nil {
			pieces[number] = pair
		}
	}
	if extended != "" {
		return extended
	}
	if name := joinPieces(pieces); name != "" {
		return name
	}
	return readableText(plain)
}

// joinPieces is a value that came in pieces. Only the first one names the charset, and a character may be cut in two
// between them, so they are put together before anything is decoded.
func joinPieces(pieces map[int]headerPair) string {
	var joined strings.Builder
	charset := ""
	for number := 0; ; number++ {
		piece, ok := pieces[number]
		if !ok {
			break
		}
		value := piece.value
		if strings.HasSuffix(piece.key, "*") {
			if number == 0 {
				charset, value = cutCharset(value)
			}
			value = unescapePercent(value)
		}
		joined.WriteString(value)
	}
	return textIn(charset, joined.String())
}

func decodeExtended(value string) string {
	charset, value := cutCharset(value)
	return textIn(charset, unescapePercent(value))
}

// cutCharset takes the charset and the language off the front of an extended value: GBK'zh'%B1%A8. Without them all of
// it is the value.
func cutCharset(value string) (charset, rest string) {
	charset, rest, ok := strings.Cut(value, "'")
	if !ok {
		return "", value
	}
	if _, rest, ok = strings.Cut(rest, "'"); !ok {
		return "", value
	}
	return strings.TrimSpace(charset), rest
}

func textIn(charset, value string) string {
	switch strings.ToLower(charset) {
	case "", "utf-8", "utf8", "us-ascii":
		return readableText(value)
	}
	if decoded, ok := decodeAs(charset, value); ok {
		return decoded
	}
	return readableText(value)
}

func unescapePercent(value string) string {
	var output strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '%' && i+2 < len(value) && isHexDigit(value[i+1]) && isHexDigit(value[i+2]) {
			if b, err := strconv.ParseUint(value[i+1:i+3], 16, 8); err == nil {
				output.WriteByte(byte(b))
				i += 2
				continue
			}
		}
		output.WriteByte(value[i])
	}
	return output.String()
}
