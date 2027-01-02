// Package searchwords splits what someone typed into a search box into the words that all have to be found.
package searchwords

import (
	"strings"
	"unicode"
)

// maxWords bounds the conditions one search is made of. What is typed behind the last of them stays with it.
const maxWords = 8

// Split returns the words of a query, which may be anywhere in a message and in any order: "张三 发票" finds a letter
// from 张三 about an 发票. What stands between double quotes, straight or curly, is kept together. A query without a word
// comes back whole, so the result is never empty for a query that is not blank.
func Split(query string) []string {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	var words []string
	for rest := query; rest != ""; {
		rest = strings.TrimLeftFunc(rest, unicode.IsSpace)
		if len(words) == maxWords-1 {
			rest = strings.TrimSpace(rest)
			if rest != "" {
				words = append(words, rest)
			}
			break
		}
		word := ""
		if phrase, after, ok := quoted(rest); ok {
			word, rest = strings.TrimSpace(phrase), after
		} else {
			end := strings.IndexFunc(rest, unicode.IsSpace)
			if end < 0 {
				end = len(rest)
			}
			word, rest = rest[:end], rest[end:]
		}
		if word != "" {
			words = append(words, word)
		}
	}
	if len(words) == 0 {
		return []string{query}
	}
	return words
}

// quoted takes a phrase in double quotes off the front of text. A quote nobody closed is an ordinary character.
func quoted(text string) (phrase, rest string, ok bool) {
	for _, pair := range [][2]string{{`"`, `"`}, {"“", "”"}, {"„", "“"}, {"「", "」"}} {
		inner, found := strings.CutPrefix(text, pair[0])
		if !found {
			continue
		}
		if phrase, rest, closed := strings.Cut(inner, pair[1]); closed {
			return phrase, rest, true
		}
	}
	return "", "", false
}
