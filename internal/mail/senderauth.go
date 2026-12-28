package mail

import (
	"bytes"
	netmail "net/mail"
	"strings"

	"golang.org/x/net/publicsuffix"
)

// SenderAuth is what the receiving mail service says about who sent a message, read only from the results the
// user's own provider wrote (ReceiverSenderAuth). VerifiedDomain is the From domain when the provider found the
// message really came from it (aligned DMARC pass, or a passing DKIM signature of that domain or a parent of it);
// DMARCFailed is set when the provider's DMARC check of the From domain failed. Both are empty for a provider not
// trusted to write these results, for a message without them, and whenever anything about them is unclear.
type SenderAuth struct {
	VerifiedDomain string
	DMARCFailed    bool
	FromDomain     string
}

const (
	maxAuthHeaderBytes = 256 * 1024
	maxAuthTraceFields = 128
)

// ReceiverSenderAuth reads the Authentication-Results (RFC 8601) the receiving provider prepended to raw.
//
// Anybody can write such a field, so only one group counts: the first Authentication-Results above the message's
// own header fields (From, Subject, ...), up to the next Received trace field. A receiving provider adds its results
// at the top, above anything the sender wrote. That holds only for a provider that always writes its results, so
// the group's authserv-id must also be one this provider is known to use (trusted, from the provider preset: an
// exact name such as "mx.google.com", or ".icloud.com" for any name under it). For any other provider the answer
// is empty: a provider that writes nothing would leave a result the sender forged on top.
//
// Within the group, too, only the top speaks for the provider: a field the sender wrote as the first line of the
// message sits directly below the provider's, and whether the provider removes one under its own name (RFC 8601
// section 5) is not known. A provider with one exact name writes one field, so the first is all there is. One with a
// name per check (".icloud.com") writes a field for each, so of each method the topmost field counts and any later one
// is ignored, whatever the first said.
//
// A malformed field, or one from another authserv-id, ends the look: results further down are an earlier hop's or the
// sender's, and are never consulted instead. Below the provider's own fields it no longer verifies anybody, but the
// provider's failed DMARC check above it stands. SPF alone never verifies a sender.
func ReceiverSenderAuth(raw []byte, trusted []string) SenderAuth {
	header := rawHeader(raw)
	fields := headerFields(header)
	var result SenderAuth
	var from []string
	for _, field := range fields {
		if strings.EqualFold(field.key, "From") {
			from = append(from, field.value)
		}
	}
	if len(from) != 1 {
		return result
	}
	addresses, err := netmail.ParseAddressList(from[0])
	if err != nil || len(addresses) != 1 {
		return result
	}
	_, domain, ok := strings.Cut(addresses[0].Address, "@")
	if !ok {
		return result
	}
	fromDomain := authDomain(domain)
	if fromDomain == "" {
		return result
	}
	result.FromDomain = fromDomain
	if len(trusted) == 0 {
		return result
	}

	group := receiverGroup(fields)
	if len(group) == 0 {
		return result
	}
	var clauses []authClause
	unclear := false
	seen := map[string]bool{}
	for _, value := range group {
		id, parsed, ok := parseAuthResults(value)
		known, fieldPerCheck := trustedAuthserv(id, trusted)
		if !ok || !known {
			unclear = true
			break
		}
		// One field may hold several results of a method (a message with two DKIM signatures), so a method is
		// settled by its field, not by its first clause.
		here := map[string]bool{}
		for _, clause := range parsed {
			if !seen[clause.method] {
				clauses = append(clauses, clause)
				here[clause.method] = true
			}
		}
		for method := range here {
			seen[method] = true
		}
		if !fieldPerCheck {
			break
		}
	}

	verified, failed := false, false
	for _, clause := range clauses {
		switch clause.method {
		case "dmarc":
			if authDomain(clause.props["header.from"]) != fromDomain {
				continue
			}
			switch clause.result {
			case "pass":
				verified = true
			case "fail":
				failed = true
			}
		case "dkim":
			if clause.result != "pass" {
				continue
			}
			signer := authDomain(clause.props["header.d"])
			if signer == "" {
				if _, identity, ok := strings.Cut(clause.props["header.i"], "@"); ok {
					signer = authDomain(identity)
				}
			}
			if signer != "" && registrableOrBelow(signer) && (fromDomain == signer || strings.HasSuffix(fromDomain, "."+signer)) {
				verified = true
			}
		}
	}
	// A failing DMARC check is the provider's verdict on the From domain; a DKIM pass of another selector does not
	// outweigh it.
	if failed {
		result.DMARCFailed = true
		return result
	}
	if verified && !unclear {
		result.VerifiedDomain = fromDomain
	}
	return result
}

type headerField struct{ key, value string }

func rawHeader(raw []byte) []byte {
	if len(raw) > maxAuthHeaderBytes {
		raw = raw[:maxAuthHeaderBytes]
	}
	if end := bytes.Index(raw, []byte("\r\n\r\n")); end >= 0 {
		return raw[:end]
	}
	if end := bytes.Index(raw, []byte("\n\n")); end >= 0 {
		return raw[:end]
	}
	return raw
}

// headerFields splits a header section into its fields in wire order, with folded lines joined.
func headerFields(header []byte) []headerField {
	var fields []headerField
	for _, line := range strings.Split(strings.ReplaceAll(string(header), "\r\n", "\n"), "\n") {
		if line == "" {
			continue
		}
		if (line[0] == ' ' || line[0] == '\t') && len(fields) > 0 {
			fields[len(fields)-1].value += " " + strings.TrimSpace(line)
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields = append(fields, headerField{key: strings.TrimSpace(key), value: strings.TrimSpace(value)})
	}
	return fields
}

// receiverGroup is the value of each Authentication-Results field in the topmost group of the trace.
func receiverGroup(fields []headerField) []string {
	var group []string
	for index, field := range fields {
		if index >= maxAuthTraceFields {
			return nil
		}
		switch strings.ToLower(field.key) {
		case "from", "subject", "date", "message-id", "mime-version", "content-type", "to", "cc", "reply-to", "sender":
			return group // the message's own header fields: anything below is the sender's
		case "received":
			if len(group) > 0 {
				return group
			}
		case "authentication-results":
			group = append(group, field.value)
		}
	}
	return group
}

// trustedAuthserv reports whether id is one of the provider's names, and whether that provider writes a field per
// check, each under a name of its own (a trusted name with a leading dot).
func trustedAuthserv(id string, trusted []string) (known, fieldPerCheck bool) {
	for _, name := range trusted {
		if strings.HasPrefix(name, ".") {
			if strings.HasSuffix(id, name) && len(id) > len(name) {
				return true, true
			}
		} else if id == name {
			return true, false
		}
	}
	return false, false
}

type authClause struct {
	method, result string
	props          map[string]string
}

// parseAuthResults reads one Authentication-Results value: an authserv-id, an optional version, then
// "method=result" clauses with "ptype.property=value" properties. Comments are dropped first, so a reason in
// parentheses can never supply a property. Anything unexpected fails the whole field.
func parseAuthResults(value string) (string, []authClause, bool) {
	text, ok := withoutComments(value)
	if !ok {
		return "", nil, false
	}
	parts, ok := splitOutsideQuotes(text, ';')
	if !ok || len(parts) == 0 {
		return "", nil, false
	}
	head := strings.Fields(parts[0])
	if len(head) == 0 || len(head) > 2 || strings.ContainsAny(head[0], "=\"") {
		return "", nil, false
	}
	if len(head) == 2 && head[1] != "1" {
		return "", nil, false
	}
	id := strings.TrimSuffix(strings.ToLower(head[0]), ".")
	var clauses []authClause
	for _, part := range parts[1:] {
		words, ok := splitOutsideQuotes(strings.TrimSpace(part), ' ')
		if !ok {
			return "", nil, false
		}
		var tokens []string
		for _, word := range words {
			if word = strings.TrimSpace(word); word != "" {
				tokens = append(tokens, word)
			}
		}
		if len(tokens) == 0 || (len(tokens) == 1 && strings.EqualFold(tokens[0], "none")) {
			continue
		}
		method, result, ok := strings.Cut(tokens[0], "=")
		if !ok || method == "" || result == "" || strings.Contains(result, "\"") {
			return "", nil, false
		}
		method, _, _ = strings.Cut(strings.ToLower(method), "/")
		clause := authClause{method: method, result: strings.ToLower(result), props: map[string]string{}}
		for _, token := range tokens[1:] {
			key, propValue, ok := strings.Cut(token, "=")
			if !ok {
				// "reason=..." and similar may be spelled across tokens; a bare word is not a property.
				continue
			}
			key = strings.ToLower(key)
			if _, dup := clause.props[key]; dup {
				return "", nil, false
			}
			clause.props[key] = unquote(propValue)
		}
		clauses = append(clauses, clause)
	}
	return id, clauses, true
}

// withoutComments drops RFC 5322 comments (nested, with quoted pairs), leaving quoted strings alone.
func withoutComments(value string) (string, bool) {
	var builder strings.Builder
	depth, quoted, escaped := 0, false, false
	for _, r := range value {
		switch {
		case escaped:
			escaped = false
			if depth == 0 {
				builder.WriteRune(r)
			}
		case r == '\\':
			escaped = true
			if depth == 0 {
				builder.WriteRune(r)
			}
		case quoted:
			if r == '"' {
				quoted = false
			}
			builder.WriteRune(r)
		case r == '"' && depth == 0:
			quoted = true
			builder.WriteRune(r)
		case r == '(':
			depth++
		case r == ')':
			if depth == 0 {
				return "", false
			}
			depth--
			if depth == 0 {
				builder.WriteRune(' ')
			}
		default:
			if depth == 0 {
				builder.WriteRune(r)
			}
		}
	}
	return builder.String(), depth == 0 && !quoted
}

func splitOutsideQuotes(text string, separator rune) ([]string, bool) {
	var parts []string
	var current strings.Builder
	quoted, escaped := false, false
	for _, r := range text {
		switch {
		case escaped:
			escaped = false
			current.WriteRune(r)
		case r == '\\' && quoted:
			escaped = true
			current.WriteRune(r)
		case r == '"':
			quoted = !quoted
			current.WriteRune(r)
		case (r == separator || (separator == ' ' && (r == '\t'))) && !quoted:
			parts = append(parts, current.String())
			current.Reset()
		default:
			current.WriteRune(r)
		}
	}
	parts = append(parts, current.String())
	return parts, !quoted
}

func unquote(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		value = strings.ReplaceAll(value[1:len(value)-1], `\"`, `"`)
	}
	return value
}

// authDomain normalises a domain from a header or a result: lower case ASCII, no root dot, "" when it is not a
// domain.
func authDomain(value string) string {
	value = strings.TrimSuffix(strings.TrimSpace(unquote(value)), ".")
	if value == "" || strings.ContainsAny(value, " @\"") {
		return ""
	}
	ascii, _ := domainForms(value)
	return ascii
}

// registrableOrBelow reports a domain that is a registrable domain or below one: a signature by a public suffix
// (d=co.uk) vouches for nobody.
func registrableOrBelow(domain string) bool {
	registrable, err := publicsuffix.EffectiveTLDPlusOne(domain)
	return err == nil && (domain == registrable || strings.HasSuffix(domain, "."+registrable))
}
