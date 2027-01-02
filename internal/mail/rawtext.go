package mail

import (
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	messagecharset "github.com/emersion/go-message/charset"
)

// Old company, bank and government systems write a subject, a sender's name, a file name or a whole body as plain GBK
// bytes and say nothing about it, or say us-ascii or utf-8. go-message converts only what names its charset, and the
// rest reached the screen as question marks. readableText is where every such text is made readable, so the list, the
// reader, the attachments and the code detection agree.

// readableText returns text that is not valid UTF-8 as what it most probably is: UTF-8 with a piece missing, GBK
// (read as GB18030, which holds it), or a Western single-byte charset. Valid UTF-8 comes back as it is, and the result
// always is valid UTF-8.
func readableText(input string) string {
	if utf8.ValidString(input) {
		return input
	}
	// GBK read as UTF-8 breaks in nearly every character, and what holds together by chance is two bytes long, so
	// three-byte characters count double.
	short, long, broken := countUTF8(input)
	if 2*long+short > 2*broken || long > 0 && broken == 1 {
		return strings.ToValidUTF8(input, "\uFFFD")
	}
	if looksLikeGBK(input) {
		if decoded, ok := decodeAs("gb18030", input); ok {
			return decoded
		}
	}
	if high, letters := highBytesAndLetters(input); high <= letters && short+long < broken {
		if decoded, ok := decodeAs("windows-1252", input); ok {
			return decoded
		}
	}
	return strings.ToValidUTF8(input, "\uFFFD")
}

// metaCharset finds the charset an HTML document names for itself. Only the first metaCharsetReach bytes are searched.
var metaCharset = regexp.MustCompile(`(?i)<meta\s[^>]*?charset\s*=\s*["']?\s*([a-z0-9._:-]+)`)

const metaCharsetReach = 4096

// readableHTML is readableText for an HTML body, which may name its charset in a <meta>. The names of UTF-8 and the
// Western charsets are not taken at their word: templates carry them whatever the bytes are.
func readableHTML(input string) string {
	if utf8.ValidString(input) {
		return input
	}
	if found := metaCharset.FindStringSubmatch(input[:min(len(input), metaCharsetReach)]); found != nil {
		switch label := strings.ToLower(found[1]); label {
		case "utf-8", "utf8", "us-ascii", "ascii", "iso-8859-1", "latin1", "windows-1252":
		default:
			if decoded, ok := decodeAs(label, input); ok {
				return decoded
			}
		}
	}
	return readableText(input)
}

func decodeAs(charset, input string) (string, bool) {
	reader, err := messagecharset.Reader(charset, strings.NewReader(input))
	if err != nil {
		return "", false
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		return "", false
	}
	return strings.ToValidUTF8(string(decoded), "\uFFFD"), true
}

// countUTF8 counts the two-byte characters, the longer ones and the broken ones of text read as UTF-8. One with its end
// missing is one broken character, not one for each byte that is left.
func countUTF8(input string) (short, long, broken int) {
	for i := 0; i < len(input); {
		if input[i] < utf8.RuneSelf {
			i++
			continue
		}
		if r, size := utf8.DecodeRuneInString(input[i:]); r != utf8.RuneError || size > 1 {
			if size > 2 {
				long++
			} else {
				short++
			}
			i += size
			continue
		}
		broken++
		rest := 0
		switch c := input[i]; {
		case c >= 0xC2 && c <= 0xDF:
			rest = 1
		case c >= 0xE0 && c <= 0xEF:
			rest = 2
		case c >= 0xF0 && c <= 0xF4:
			rest = 3
		}
		for i++; rest > 0 && i < len(input) && input[i]&0xC0 == 0x80; rest-- {
			i++
		}
	}
	return short, long, broken
}

// looksLikeGBK reports bytes that read as GBK with hardly an error and that no Western text would hold. The accented
// letters of a Western charset stand one by one inside words ("Größe", "créé"), so characters of the everyday Chinese
// set that touch no ASCII letter tell the two apart; so do more high bytes than letters.
func looksLikeGBK(input string) bool {
	characters, broken, clear := 0, 0, 0
	for i := 0; i < len(input); {
		lead := input[i]
		if lead < utf8.RuneSelf {
			i++
			continue
		}
		if lead == 0x80 || lead == 0xFF || i+1 == len(input) {
			broken++
			i++
			continue
		}
		trail := input[i+1]
		switch {
		case trail >= '0' && trail <= '9' && i+3 < len(input) && input[i+2] >= 0x81 && input[i+2] <= 0xFE && input[i+3] >= '0' && input[i+3] <= '9':
			// The four-byte characters of GB18030.
			characters++
			i += 4
		case trail >= 0x40 && trail != 0x7F && trail != 0xFF:
			characters++
			// Both bytes of an everyday character are high; the trail byte of the others can be a letter.
			everyday := lead >= 0xA1 && lead <= 0xF7 && trail >= 0xA1
			if everyday && (i == 0 || !isASCIILetter(input[i-1])) && (i+2 == len(input) || !isASCIILetter(input[i+2])) {
				clear++
			}
			i += 2
		default:
			broken++
			i++
		}
	}
	if characters == 0 || 2*broken > characters {
		return false
	}
	high, letters := highBytesAndLetters(input)
	return 4*clear >= characters || high > letters
}

func highBytesAndLetters(input string) (high, letters int) {
	for i := 0; i < len(input); i++ {
		switch {
		case input[i] >= utf8.RuneSelf:
			high++
		case isASCIILetter(input[i]):
			letters++
		}
	}
	return high, letters
}

func isASCIILetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
