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
	// ListID is the list's identifier from List-Id (RFC 2919), lower case, empty when the header is missing or not
	// a valid identifier. The app remembers an unsubscribe by it, so the next issue of the same list is recognised
	// even when it comes from another address.
	ListID string
}

// maxListID bounds List-Id's identifier (RFC 2919 §2: at most 255 octets).
const maxListID = 255

// Empty reports whether the message offers no way to unsubscribe.
func (u Unsubscribe) Empty() bool { return u.HTTPS == "" && u.Mailto == "" }

// UnsubscribeFromMessage reads List-Unsubscribe and List-Unsubscribe-Post from a raw message's header block. It never
// fails: a missing or malformed header gives an empty result.
func UnsubscribeFromMessage(raw []byte) Unsubscribe {
	fields, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(raw)))
	if err != nil && fields.Len() == 0 {
		return Unsubscribe{}
	}
	result := ParseUnsubscribe(fields.Get("List-Unsubscribe"), fields.Get("List-Unsubscribe-Post"))
	result.ListID = ParseListID(fields.Get("List-Id"))
	return result
}

// ParseListID reads List-Id's value: an optional phrase, then the identifier in angle brackets (RFC 2919 §3). Only
// a dot-separated identifier of letters, digits, '-' and '_' is kept; anything else gives "".
func ParseListID(value string) string {
	ids := bracketed(value)
	if len(ids) == 0 {
		return ""
	}
	id := strings.ToLower(ids[len(ids)-1])
	if len(id) > maxListID || !strings.Contains(id, ".") || strings.HasPrefix(id, ".") || strings.HasSuffix(id, ".") ||
		strings.Contains(id, "..") {
		return ""
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
			return ""
		}
	}
	return id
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
