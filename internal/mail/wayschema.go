package mail

import (
	"encoding/json"
	"strings"

	"golang.org/x/net/html"
)

// What a page says of itself in the vocabulary of schema.org, which airlines, hotels and shops put into their confirmations for mail
// programs to read: as JSON-LD in a script, or as microdata on the elements. The cleaner takes both out, so this is read before it.

const (
	maxMarkupBytes = 256 << 10
	maxMarkupItems = 16
	maxMarkupDepth = 8
)

var markedTypes = map[string]bool{
	"FlightReservation": true, "TrainReservation": true, "LodgingReservation": true, "ParcelDelivery": true, "Order": true,
}

// markedUp gives the reservations, parcels and orders a page names, each as the JSON object it would be. Nil for nearly every page, after one
// look for the vocabulary's name.
func markedUp(page string) []map[string]any {
	if !strings.Contains(page, "schema.org") {
		return nil
	}
	var found []map[string]any
	take := func(value any) {}
	take = func(value any) {
		switch value := value.(type) {
		case []any:
			for _, one := range value {
				take(one)
			}
		case map[string]any:
			if graph, ok := value["@graph"]; ok {
				take(graph)
			}
			if len(found) < maxMarkupItems && markedTypes[markedType(value)] {
				found = append(found, value)
			}
		}
	}
	tokenizer := html.NewTokenizer(strings.NewReader(page))
	tokenizer.SetMaxBuf(maxMarkupBytes)
	var items itemReader
	read := 0
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			take(items.finish())
			return found
		case html.StartTagToken, html.SelfClosingTagToken:
			token := tokenizer.Token()
			if token.Data == "script" && strings.EqualFold(strings.TrimSpace(attribute(token, "type")), "application/ld+json") {
				if tokenizer.Next() != html.TextToken {
					continue
				}
				raw := tokenizer.Raw()
				if read += len(raw); read > maxMarkupBytes {
					continue
				}
				var value any
				if json.Unmarshal(raw, &value) == nil && depthOf(value) <= maxMarkupDepth {
					take(value)
				}
				continue
			}
			items.start(token)
		case html.EndTagToken:
			name, _ := tokenizer.TagName()
			items.end(string(name))
		case html.TextToken:
			items.text(string(tokenizer.Text()))
		}
	}
}

func markedType(item map[string]any) string {
	name, _ := item["@type"].(string)
	if list, ok := item["@type"].([]any); ok && len(list) > 0 {
		name, _ = list[0].(string)
	}
	if slash := strings.LastIndexAny(name, "/#"); slash >= 0 {
		name = name[slash+1:]
	}
	return name
}

func attribute(token html.Token, name string) string {
	for _, attr := range token.Attr {
		if attr.Key == name {
			return attr.Val
		}
	}
	return ""
}

func depthOf(value any) int {
	deepest := 0
	switch value := value.(type) {
	case []any:
		for _, one := range value {
			deepest = max(deepest, depthOf(one))
		}
	case map[string]any:
		for _, one := range value {
			deepest = max(deepest, depthOf(one))
		}
	default:
		return 0
	}
	return deepest + 1
}

// itemReader puts microdata together as the page is read.
type itemReader struct {
	open  []openItem
	found []any
	count int
}

type openItem struct {
	// tag closes it, once as many of the same name are closed as were opened inside.
	tag    string
	nested int
	// item is nil for a property whose value is its text.
	item map[string]any
	name string
	text strings.Builder
}

func (r *itemReader) start(token html.Token) {
	isVoid := voidElements[token.Data] || token.Type == html.SelfClosingTagToken
	if !isVoid {
		for i := range r.open {
			if r.open[i].tag == token.Data {
				r.open[i].nested++
			}
		}
	}
	name, hasScope := attribute(token, "itemprop"), false
	for _, attr := range token.Attr {
		hasScope = hasScope || attr.Key == "itemscope"
	}
	switch {
	case hasScope && r.count < maxMarkupItems*maxMarkupDepth && len(r.open) < 2*maxMarkupDepth:
		r.count++
		item := map[string]any{"@type": attribute(token, "itemtype")}
		if isVoid {
			r.set(name, item)
			return
		}
		r.open = append(r.open, openItem{tag: token.Data, item: item, name: name})
	case name != "" && len(r.open) > 0:
		for _, key := range []string{"content", "datetime", "href", "src"} {
			if value := attribute(token, key); value != "" {
				r.set(name, value)
				return
			}
		}
		if !isVoid && len(r.open) < 2*maxMarkupDepth {
			r.open = append(r.open, openItem{tag: token.Data, name: name})
		}
	}
}

func (r *itemReader) end(tag string) {
	for i := len(r.open) - 1; i >= 0; i-- {
		if r.open[i].tag != tag {
			continue
		}
		if r.open[i].nested > 0 {
			for j := i; j >= 0; j-- {
				if r.open[j].tag == tag && r.open[j].nested > 0 {
					r.open[j].nested--
				}
			}
			return
		}
		r.close(i)
		for j := i - 1; j >= 0; j-- {
			if r.open[j].tag == tag && r.open[j].nested > 0 {
				r.open[j].nested--
			}
		}
		return
	}
}

// close ends the item at a place and whatever was left open in it.
func (r *itemReader) close(at int) {
	for len(r.open) > at {
		last := r.open[len(r.open)-1]
		r.open = r.open[:len(r.open)-1]
		switch {
		case last.item == nil:
			r.set(last.name, strings.Join(strings.Fields(last.text.String()), " "))
		case last.name != "" && len(r.open) > 0:
			r.set(last.name, last.item)
		default:
			r.found = append(r.found, last.item)
		}
	}
}

func (r *itemReader) set(name string, value any) {
	for i := len(r.open) - 1; i >= 0; i-- {
		if r.open[i].item == nil {
			continue
		}
		for _, one := range strings.Fields(name) {
			if _, known := r.open[i].item[one]; !known && len(r.open[i].item) < 40 {
				r.open[i].item[one] = value
			}
		}
		return
	}
	if item, ok := value.(map[string]any); ok {
		r.found = append(r.found, item)
	}
}

func (r *itemReader) text(text string) {
	for i := range r.open {
		if r.open[i].item == nil && r.open[i].text.Len() < 500 {
			r.open[i].text.WriteString(text)
		}
	}
}

func (r *itemReader) finish() []any {
	r.close(0)
	return r.found
}
