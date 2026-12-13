package mail

import (
	"bufio"
	"bytes"
	"net/url"
	"strings"

	"github.com/emersion/go-message/textproto"
)

// maxUnsubscribeURL bounds each address kept from List-Unsubscribe. Real ones are a few hundred bytes; anything far
// longer is not something the reader should open or post to.
const maxUnsubscribeURL = 2048

// Unsubscribe is what a message's List-Unsubscribe header offers (RFC 2369), with RFC 8058's one-click flag.
type Unsubscribe struct {
	// HTTPS is the first https address in the header, empty when there is none. Plain http is not kept: RFC 8058
	// requires https for one-click, and the app opens nothing else from a header it cannot vouch for.
	HTTPS string
	// Mailto is the first mailto address, empty when there is none.
	Mailto string
	// OneClick is true when List-Unsubscribe-Post is exactly "List-Unsubscribe=One-Click" and there is an HTTPS
	// address: a POST with that body unsubscribes without opening a page.
	OneClick bool
}

// Empty reports whether the message offers no way to unsubscribe.
func (u Unsubscribe) Empty() bool { return u.HTTPS == "" && u.Mailto == "" }

// UnsubscribeFromMessage reads List-Unsubscribe and List-Unsubscribe-Post from a raw message's header block. It never
// fails: a missing or malformed header gives an empty result.
func UnsubscribeFromMessage(raw []byte) Unsubscribe {
	fields, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(raw)))
	if err != nil && fields.Len() == 0 {
		return Unsubscribe{}
	}
	return ParseUnsubscribe(fields.Get("List-Unsubscribe"), fields.Get("List-Unsubscribe-Post"))
}

// ParseUnsubscribe reads the two header values. List-Unsubscribe is a comma-separated list of <URI>; anything outside
// angle brackets is a comment and ignored (RFC 2369 §2).
func ParseUnsubscribe(list, post string) Unsubscribe {
	var result Unsubscribe
	for _, candidate := range bracketed(list) {
		parsed, err := url.Parse(candidate)
		if err != nil || len(candidate) > maxUnsubscribeURL {
			continue
		}
		switch strings.ToLower(parsed.Scheme) {
		case "https":
			if result.HTTPS == "" && parsed.Host != "" && parsed.User == nil {
				result.HTTPS = candidate
			}
		case "mailto":
			if result.Mailto == "" && strings.Contains(parsed.Opaque, "@") {
				result.Mailto = candidate
			}
		}
	}
	result.OneClick = result.HTTPS != "" && strings.EqualFold(strings.TrimSpace(post), "List-Unsubscribe=One-Click")
	return result
}

// bracketed returns the <…> parts of a header value, trimmed, in order. Folding whitespace inside a URI is dropped.
func bracketed(value string) []string {
	var out []string
	for {
		start := strings.IndexByte(value, '<')
		if start < 0 {
			return out
		}
		end := strings.IndexByte(value[start+1:], '>')
		if end < 0 {
			return out
		}
		candidate := strings.Join(strings.Fields(value[start+1:start+1+end]), "")
		if candidate != "" {
			out = append(out, candidate)
		}
		value = value[start+1+end+1:]
	}
}
