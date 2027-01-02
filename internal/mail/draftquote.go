package mail

import (
	"strings"

	"golang.org/x/net/html"
)

// DraftQuoteHTML is the original under an answer, out of the HTML of one of the app's drafts as the cleaner left it. The app puts it in one
// <div id="isReplyContent">, which the cleaner marks as a quote (quoteKind): first a <div> with the lines that say who wrote when, then
// the original. The person's own words come before it and hold no such mark. Pictures from other servers have their addresses back
// (ReaderHTML), since this is what is sent. "" where there is none.
func DraftQuoteHTML(cleaned string) string {
	tokenizer := html.NewTokenizer(strings.NewReader(cleaned))
	// depth counts the <div>s that are open in the quote, itself included; from is where the original begins.
	offset, depth, from := 0, 0, -1
	for {
		kind := tokenizer.Next()
		start := offset
		offset += len(tokenizer.Raw())
		if kind == html.ErrorToken {
			return ""
		}
		if kind != html.StartTagToken && kind != html.EndTagToken {
			continue
		}
		token := tokenizer.Token()
		if token.Data != "div" {
			continue
		}
		switch {
		case kind == html.StartTagToken && depth == 0:
			if attributeValue(token, quoteAttribute) == quoteWithin {
				depth = 1
			}
		case kind == html.StartTagToken:
			depth++
		case depth > 0:
			depth--
			if depth == 1 && from < 0 {
				from = offset
			}
			if depth == 0 {
				if from < 0 {
					return ""
				}
				return ReaderHTML(cleaned[from:start], true)
			}
		}
	}
}
