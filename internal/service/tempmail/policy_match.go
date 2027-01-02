package tempmail

import (
	"regexp"
	"slices"
	"strings"
	"sync"

	"nexusmail/internal/domain"
)

var (
	regexCacheMu sync.RWMutex
	regexCache   = make(map[string]*regexp.Regexp)
)

func getCompiledRegex(pattern string) (*regexp.Regexp, error) {
	regexCacheMu.RLock()
	re, ok := regexCache[pattern]
	regexCacheMu.RUnlock()
	if ok {
		return re, nil
	}

	compiled, err := regexp.Compile("(?i)" + pattern)
	if err != nil {
		return nil, err
	}

	regexCacheMu.Lock()
	regexCache[pattern] = compiled
	regexCacheMu.Unlock()
	return compiled, nil
}

type PolicyCondition struct {
	Field    string `json:"field"`    // from, from_domain, to, domain, subject, content, has_attachments, has_otp
	Operator string `json:"operator"` // contains, equals, starts_with, ends_with, regex
	Value    string `json:"value"`
}

// Blank reports a condition nobody filled in. Every text contains, starts and ends with nothing, so such a condition
// would match all mail, and a forward action behind it would send all of it on. It is refused when a policy is
// saved; EvaluateConditions says what one stored before that does. has_attachments and has_otp compare a yes or no,
// where nothing written has always meant no.
func (c PolicyCondition) Blank() bool {
	switch strings.ToLower(c.Field) {
	case "has_attachments", "has_otp":
		return false
	}
	return strings.TrimSpace(c.Value) == ""
}

type ConditionResult struct {
	Field    string `json:"field"`
	Operator string `json:"operator"`
	Value    string `json:"value"`
	Actual   string `json:"actual"`
	Matched  bool   `json:"matched"`
}

// EvaluateConditions says whether a message meets the conditions, and how it does with each. A blank condition on its own
// never matches. Beside one that was filled in, and with all of them to be met, it keeps the result it has always had. The
// filled one decides then, and refusing here too would stop a policy that worked, without a trace in the log.
func EvaluateConditions(conditions []PolicyCondition, mode string, msg domain.TempMessage) (bool, []ConditionResult) {
	if len(conditions) == 0 {
		return true, nil
	}

	results := make([]ConditionResult, 0, len(conditions))
	allMatched := true
	anyMatched := false
	matchAny := strings.EqualFold(mode, "any")
	filled := slices.ContainsFunc(conditions, func(cond PolicyCondition) bool { return !cond.Blank() })

	for _, cond := range conditions {
		actual, matched := evaluateSingleCondition(cond, msg)
		if cond.Blank() && (matchAny || !filled) {
			matched = false
		}
		res := ConditionResult{
			Field:    cond.Field,
			Operator: cond.Operator,
			Value:    cond.Value,
			Actual:   actual,
			Matched:  matched,
		}
		results = append(results, res)

		if matched {
			anyMatched = true
		} else {
			allMatched = false
		}
	}

	if matchAny {
		return anyMatched, results
	}
	return allMatched, results
}

func evaluateSingleCondition(cond PolicyCondition, msg domain.TempMessage) (string, bool) {
	field := strings.ToLower(cond.Field)
	op := strings.ToLower(cond.Operator)
	expected := cond.Value

	var actual string
	switch field {
	case "from":
		actual = msg.EnvelopeFrom
		if actual == "" {
			actual = msg.Sender
		}
	case "from_domain":
		actual = extractDomain(msg.EnvelopeFrom)
		if actual == "" {
			actual = extractDomain(msg.Sender)
		}
	case "to":
		actual = msg.Recipients
	case "domain":
		actual = extractDomain(msg.Recipients)
	case "subject":
		actual = msg.Subject
	case "content":
		actual = msg.BodyText
		if len(actual) > 65536 {
			actual = actual[:65536]
		}
	case "has_attachments":
		actual = "false"
		if msg.HasAttachments {
			actual = "true"
		}
		expectedBool := strings.EqualFold(expected, "true") || expected == "1"
		return actual, msg.HasAttachments == expectedBool
	case "has_otp":
		hasOTP := msg.OTPCode != nil && *msg.OTPCode != ""
		actual = "false"
		if hasOTP {
			actual = "true"
		}
		expectedBool := strings.EqualFold(expected, "true") || expected == "1"
		return actual, hasOTP == expectedBool
	default:
		actual = ""
	}

	actLower := strings.ToLower(actual)
	expLower := strings.ToLower(expected)

	switch op {
	case "equals":
		return actual, actLower == expLower
	case "contains":
		return actual, strings.Contains(actLower, expLower)
	case "starts_with":
		return actual, strings.HasPrefix(actLower, expLower)
	case "ends_with":
		return actual, strings.HasSuffix(actLower, expLower)
	case "regex":
		if len(expected) > 512 {
			return actual, false
		}
		re, err := getCompiledRegex(expected)
		if err != nil {
			return actual, false
		}
		return actual, re.MatchString(actual)
	default:
		return actual, false
	}
}

func extractDomain(addr string) string {
	parts := strings.Split(addr, "@")
	if len(parts) >= 2 {
		return strings.Trim(parts[len(parts)-1], ">")
	}
	return ""
}
