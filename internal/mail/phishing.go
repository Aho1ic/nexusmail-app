package mail

import (
	"net"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// DetectPhishing looks for signs that a message pretends to be from somebody else, on the device and from the
// message alone: no DNS, no web request, no model. Every signal is one fact the reader can check for themselves
// ("claims to be PayPal, but the address is paypal-verify.top"), never a score. The rules are tuned against false
// alarms first, because a warning on ordinary mail teaches people to ignore it:
//
//   - a display name counts as a claim only when it is the brand's name, alone or with words like "Support",
//     "安全中心"; "Apple Rubber Co" is not a claim;
//   - a link whose text names the sender's own domain, or that a mail service or security gateway wraps, is not a
//     mismatch, because marketing mail routes nearly every link through a tracker;
//   - privacy relays (Hide My Email, DuckDuckGo, Firefox Relay) keep the original sender's name on purpose.
//
// The app words each Kind in the reader's language; this function returns no text meant for display.
const (
	PhishingLevelDanger  = "danger"
	PhishingLevelCaution = "caution"

	PhishingHiddenCharacters = "hidden-characters"
	PhishingLookalikeLetters = "lookalike-letters"
	PhishingNearBrandDomain  = "near-brand-domain"
	PhishingBrandDisplayName = "brand-display-name"
	PhishingDisplayNameAddr  = "display-name-address"
	PhishingLinkTextMismatch = "link-text-mismatch"
	PhishingIPLink           = "ip-link"
	// PhishingSenderUnverified is the receiving provider's failed DMARC check (ReceiverSenderAuth), added by the
	// bridge after a fetch; DetectPhishing itself never returns it.
	PhishingSenderUnverified  = "sender-unverified"
	maxPhishingLinkSignals    = 3
	maxPhishingShownRunes     = 80
	maxPhishingAnchorTextRune = 200
)

// PhishingSignal is one reason to doubt a message. Brand is the brand's name when the signal is about one; Shown is
// what the message shows (a display name, a link's text); Actual is what is really there (the sender's domain, the
// link's host); Href is the link itself for the two link kinds, so the app can warn again when that link is opened.
type PhishingSignal struct {
	Kind   string `json:"kind"`
	Level  string `json:"level"`
	Brand  string `json:"brand,omitempty"`
	Shown  string `json:"shown,omitempty"`
	Actual string `json:"actual,omitempty"`
	Href   string `json:"href,omitempty"`
}

var (
	embeddedAddress = regexp.MustCompile(`[^\s<>"'()@]+@[^\s<>"'()@]+\.[^\s<>"'()@]+`)
	wholeAddress    = regexp.MustCompile(`^[^\s<>"'()@]+@[^\s<>"'()@]+\.[^\s<>"'()@]+$`)
	relayedName     = regexp.MustCompile(`(?i)\bvia\b|代发|代發|代表`)
	nameSeparators  = regexp.MustCompile(`[\s\-_|·•:：,，.。()（）\[\]【】「」'"“”‘’&/+!！]+`)
	linkTextDomain  = regexp.MustCompile(`(?i)^(https?://)?((?:[\p{L}\p{N}](?:[\p{L}\p{N}-]*[\p{L}\p{N}])?\.)+\p{L}{2,})(?::\d{1,5})?(?:[/?#]\S*)?$`)
)

// commonWordNames are brand names that are also ordinary names or words ("Chase", "Apple"): alone they are no claim,
// only with a service word ("Chase Bank", "Apple Support").
var commonWordNames = map[string]bool{
	"apple": true, "chase": true, "visa": true, "ups": true, "meta": true, "steam": true, "adobe": true,
	"stripe": true, "cmb": true, "ccb": true, "okx": true, "outlook": true, "discord": true, "telegram": true,
}

// serviceWords may surround a brand's name in a display name that claims to be the brand.
var serviceWords = []string{
	"support", "security", "secure", "account", "accounts", "team", "service", "services", "customer", "care",
	"billing", "payments", "payment", "notification", "notifications", "notice", "alert", "alerts", "official",
	"help", "helpdesk", "center", "centre", "id", "noreply", "donotreply", "info", "online", "verification",
	"verify", "mail", "inc", "ltd", "llc", "corp", "corporation", "message", "messages", "update", "updates",
	"system", "admin", "administrator", "safety", "protection", "the", "department", "desk", "global",
	"官方", "官网", "官網", "客服", "支持", "技术支持", "安全", "中心", "通知", "团队", "團隊", "服务", "服務",
	"账户", "账号", "帐户", "帐号", "帳戶", "帳號", "系统", "系統", "提醒", "中国", "中國", "有限公司", "股份",
	"公司", "邮件", "郵件", "信用卡", "网上银行", "网银", "手机银行", "客户", "客戶", "管理员", "管理員", "消息",
	"助手", "小助手", "平台", "运营", "運營", "信息", "资讯", "部", "风控", "風控", "认证", "認證", "验证", "驗證",
}

// lureWords are what look-alike domains add to a brand's name: paypal-verify, apple-id-support, secure-alipay.
var lureWords = []string{
	"secure", "security", "verify", "verification", "verified", "login", "logon", "signin", "sign", "account",
	"accounts", "support", "service", "services", "update", "billing", "alert", "alerts", "notice", "help",
	"helpdesk", "id", "online", "auth", "center", "centre", "team", "wallet", "confirm", "recovery", "unlock",
	"limited", "customer", "care", "official", "info", "safe", "check", "pay", "payment", "payments", "refund",
	"invoice", "member", "members", "user", "my", "cn", "hk", "us", "kefu", "anquan", "web", "portal", "access",
	"reset", "notify", "mail", "group", "global", "claim", "reward", "rewards", "gift", "prize", "bank", "banking",
	"track", "tracking",
}

// DetectPhishing returns the message's phishing signals, danger first, or none. fromName and fromAddress are the
// first From address's decoded display name and address; htmlBody is the message's HTML, if any.
func DetectPhishing(fromName, fromAddress, htmlBody string) []PhishingSignal {
	var signals []PhishingSignal
	address := strings.TrimSpace(fromAddress)
	// The last @ ends the mailbox name: "service@paypal.com"@evil.example is a mailbox of evil.example.
	rawDomain := address[strings.LastIndexByte(address, '@')+1:]
	if rawDomain == address {
		rawDomain = ""
	}
	rawDomain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(rawDomain)), ".")
	asciiDomain, unicodeDomain := domainForms(rawDomain)
	senderRegistrable := registrableDomain(asciiDomain)

	if hasHiddenCharacters(fromName, false) || hasHiddenCharacters(address, true) {
		signals = append(signals, PhishingSignal{Kind: PhishingHiddenCharacters, Level: PhishingLevelDanger,
			Actual: visibleOnly(address)})
	}
	if unicodeDomain != "" && hasLookalikeLetters(unicodeDomain) {
		signals = append(signals, PhishingSignal{Kind: PhishingLookalikeLetters, Level: PhishingLevelDanger,
			Shown: unicodeDomain, Actual: asciiDomain})
	}

	senderBrand := brandOwning(senderRegistrable)
	if senderRegistrable != "" && senderBrand == nil {
		if brand := nearBrand(senderRegistrable); brand != nil {
			signals = append(signals, PhishingSignal{Kind: PhishingNearBrandDomain, Level: PhishingLevelDanger,
				Brand: brand.Name, Actual: unicodeDomain})
		}
	}

	name := cleanDisplayName(fromName)
	if senderRegistrable != "" && name != "" {
		if embedded := strings.Trim(name, `"' `); wholeAddress.MatchString(embedded) {
			_, embeddedDomain, _ := strings.Cut(strings.ToLower(embedded), "@")
			embeddedASCII, _ := domainForms(embeddedDomain)
			if embeddedRegistrable := registrableDomain(embeddedASCII); embeddedRegistrable != "" && embeddedRegistrable != senderRegistrable {
				level := PhishingLevelCaution
				if brandOwning(embeddedRegistrable) != nil {
					level = PhishingLevelDanger
				}
				signals = append(signals, PhishingSignal{Kind: PhishingDisplayNameAddr, Level: level,
					Shown: shorten(embedded), Actual: shorten(visibleOnly(address))})
			}
		} else if !privacyRelayDomains[senderRegistrable] && !relayedName.MatchString(name) {
			if brand := claimedBrand(name); brand != nil && !brand.owns(senderRegistrable) {
				signals = append(signals, PhishingSignal{Kind: PhishingBrandDisplayName, Level: PhishingLevelDanger,
					Brand: brand.Name, Shown: shorten(strings.TrimSpace(visibleOnly(fromName))), Actual: unicodeDomain})
			}
		}
	}

	if strings.TrimSpace(htmlBody) != "" {
		signals = append(signals, linkSignals(htmlBody, senderRegistrable)...)
	}
	ordered := make([]PhishingSignal, 0, len(signals))
	for _, level := range []string{PhishingLevelDanger, PhishingLevelCaution} {
		for _, signal := range signals {
			if signal.Level == level {
				ordered = append(ordered, signal)
			}
		}
	}
	return ordered
}

// maxDomainBytes is well above the 253 a name can have in the DNS; writing longer ones in punycode takes ever longer.
const maxDomainBytes = 1000

// domainForms returns a domain's ASCII (punycode) and Unicode spellings, lower case; "" for both when it is not a
// domain at all.
func domainForms(domain string) (ascii, unicodeForm string) {
	if domain == "" || len(domain) > maxDomainBytes || strings.ContainsAny(domain, " \t/\\@") {
		return "", ""
	}
	ascii, err := idna.Lookup.ToASCII(domain)
	if err != nil {
		ascii, err = idna.Punycode.ToASCII(domain)
		if err != nil {
			return "", ""
		}
	}
	ascii = strings.ToLower(ascii)
	unicodeForm, err = idna.Punycode.ToUnicode(ascii)
	if err != nil {
		unicodeForm = domain
	}
	return ascii, strings.ToLower(unicodeForm)
}

// registrableDomain is the public suffix plus one label (mail.paypal.co.uk → paypal.co.uk), "" for an IP address,
// a bare suffix or a suffix nobody registers under (a private name such as example.internal).
func registrableDomain(asciiDomain string) string {
	if asciiDomain == "" || net.ParseIP(strings.Trim(asciiDomain, "[]")) != nil {
		return ""
	}
	if _, icann := publicsuffix.PublicSuffix(asciiDomain); !icann {
		return ""
	}
	registrable, err := publicsuffix.EffectiveTLDPlusOne(asciiDomain)
	if err != nil {
		return ""
	}
	return registrable
}

func hasHiddenCharacters(text string, isAddress bool) bool {
	for _, r := range text {
		switch {
		case r == 0x200B, r == 0x2060, r == 0xFEFF, r == 0x00AD,
			r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
			return true
		// Joiners and direction marks belong in emoji sequences and in Persian, Arabic and Hebrew names; an
		// address has no use for them.
		case isAddress && (r >= 0x200C && r <= 0x200F || r >= 0x2061 && r <= 0x2064):
			return true
		}
	}
	return false
}

func visibleOnly(text string) string {
	return strings.Map(func(r rune) rune {
		if hasHiddenCharacters(string(r), true) {
			return -1
		}
		return r
	}, text)
}

// lookalikeLetters maps Cyrillic and Greek letters that look like Latin ones to those Latin letters.
var lookalikeLetters = map[rune]rune{
	'а': 'a', 'е': 'e', 'о': 'o', 'р': 'p', 'с': 'c', 'у': 'y', 'х': 'x', 'і': 'i', 'ј': 'j', 'ѕ': 's', 'ԁ': 'd',
	'һ': 'h', 'ӏ': 'l', 'к': 'k', 'ԛ': 'q', 'ԝ': 'w', 'ɡ': 'g', 'ɑ': 'a',
	'α': 'a', 'ο': 'o', 'ρ': 'p', 'ν': 'v', 'ι': 'i', 'κ': 'k', 'τ': 't', 'υ': 'u', 'χ': 'x', 'ϲ': 'c', 'ε': 'e',
}

// hasLookalikeLetters reports a domain label that mixes Latin with Cyrillic or Greek letters, or a Cyrillic or Greek
// label that reads as a brand's name in Latin letters (аррӏе). A label in one script (müller, пример, 日本語) is an
// ordinary international domain.
func hasLookalikeLetters(unicodeDomain string) bool {
	labels := strings.Split(unicodeDomain, ".")
	for index, label := range labels {
		var latin, cyrillic, greek bool
		for _, r := range label {
			switch {
			case unicode.Is(unicode.Latin, r):
				latin = true
			case unicode.Is(unicode.Cyrillic, r):
				cyrillic = true
			case unicode.Is(unicode.Greek, r):
				greek = true
			}
		}
		scripts := 0
		for _, present := range []bool{latin, cyrillic, greek} {
			if present {
				scripts++
			}
		}
		if scripts > 1 {
			return true
		}
		if !cyrillic && !greek {
			continue
		}
		skeleton, ok := latinSkeleton(label)
		if !ok {
			continue
		}
		rewritten := append(append(append([]string{}, labels[:index]...), skeleton), labels[index+1:]...)
		candidate := strings.Join(rewritten, ".")
		if registrable := registrableDomain(candidate); registrable != "" && brandOwning(registrable) != nil {
			return true
		}
		for _, brand := range phishingBrands {
			if skeleton == brand.Token {
				return true
			}
		}
	}
	return false
}

func latinSkeleton(label string) (string, bool) {
	var builder strings.Builder
	for _, r := range label {
		switch {
		case r < utf8.RuneSelf:
			builder.WriteRune(r)
		case lookalikeLetters[r] != 0:
			builder.WriteRune(lookalikeLetters[r])
		default:
			return "", false
		}
	}
	return builder.String(), true
}

// nearBrand returns the brand a registrable domain imitates: its name with look-alike characters (paypa1, rnicrosoft),
// one slip of the keyboard (paypall, micosoft, gooogle), or a lure word added (paypal-verify, apple-id-support).
func nearBrand(registrable string) *phishingBrand {
	label, _, _ := strings.Cut(registrable, ".")
	if label == "" || strings.HasPrefix(label, "xn--") {
		return nil
	}
	for index := range phishingBrands {
		brand := &phishingBrands[index]
		token := brand.Token
		if label == token {
			continue
		}
		if len(token) >= 4 && foldLookalikes(label) == token {
			return brand
		}
		if brand.Distinctive && len(token) >= 6 && oneSlipFrom(label, token) {
			return brand
		}
		if hasLure(label, token, brand.Distinctive) {
			return brand
		}
	}
	return nil
}

var lookalikeASCII = strings.NewReplacer("rn", "m", "vv", "w", "0", "o", "1", "l", "3", "e", "5", "s", "$", "s")

func foldLookalikes(label string) string { return lookalikeASCII.Replace(label) }

// similarLetters are the substitutions that read as the same letter at a glance.
var similarLetters = map[[2]byte]bool{
	{'i', 'l'}: true, {'l', 'i'}: true, {'u', 'v'}: true, {'v', 'u'}: true, {'g', 'q'}: true, {'q', 'g'}: true,
	{'o', 'q'}: true, {'q', 'o'}: true, {'n', 'm'}: true, {'m', 'n'}: true,
}

// oneSlipFrom reports a label one keyboard slip away from token: a letter left out, a letter doubled, two neighbours
// swapped, or a letter replaced by one that looks the same. Arbitrary one-letter differences are not enough:
// paypay is a different payment service, not a misspelt paypal.
func oneSlipFrom(label, token string) bool {
	switch len(label) - len(token) {
	case -1:
		for index := 0; index < len(token); index++ {
			if token[:index]+token[index+1:] == label {
				return true
			}
		}
	case 1:
		for index := 0; index < len(token); index++ {
			if token[:index+1]+token[index:] == label {
				return true
			}
		}
	case 0:
		var differences []int
		for index := 0; index < len(token); index++ {
			if label[index] != token[index] {
				differences = append(differences, index)
			}
		}
		switch len(differences) {
		case 1:
			at := differences[0]
			return similarLetters[[2]byte{token[at], label[at]}]
		case 2:
			first, second := differences[0], differences[1]
			return second == first+1 && label[first] == token[second] && label[second] == token[first]
		}
	}
	return false
}

// hasLure reports token plus lure words making up the whole label. An ordinary-word token (apple, amazon) must be a
// hyphenated part of its own (apple-id-support, not pineapplestore).
func hasLure(label, token string, distinctive bool) bool {
	if !strings.Contains(label, token) {
		return false
	}
	if !distinctive {
		parts := strings.Split(label, "-")
		found := false
		for _, part := range parts {
			switch {
			case part == token && !found:
				found = true
			case part == "" || isDigits(part) || segments(part, lureWords):
			default:
				return false
			}
		}
		return found && len(parts) > 1
	}
	before, after, _ := strings.Cut(label, token)
	rest := strings.Trim(before+after, "-0123456789")
	rest = strings.ReplaceAll(rest, "-", "")
	return rest != "" && segments(rest, lureWords)
}

func isDigits(text string) bool {
	for _, r := range text {
		if r < '0' || r > '9' {
			return false
		}
	}
	return text != ""
}

// segments reports whether text is made of words from the list and nothing else.
func segments(text string, words []string) bool {
	if text == "" {
		return true
	}
	reachable := make([]bool, len(text)+1)
	reachable[0] = true
	for start := 0; start < len(text); start++ {
		if !reachable[start] {
			continue
		}
		for _, word := range words {
			if strings.HasPrefix(text[start:], word) {
				reachable[start+len(word)] = true
			}
		}
	}
	return reachable[len(text)]
}

// cleanDisplayName is a display name as a claim is read from it: visible characters, lower case, single spaces,
// with any address inside it kept only when it is the whole name.
func cleanDisplayName(name string) string {
	cleaned := strings.ToLower(strings.Join(strings.Fields(visibleOnly(name)), " "))
	if wholeAddress.MatchString(strings.Trim(cleaned, `"' `)) {
		return cleaned
	}
	return strings.TrimSpace(embeddedAddress.ReplaceAllString(cleaned, " "))
}

// claimedBrand returns the brand a display name claims to be: one of its names, with nothing around it but service
// words ("PayPal", "Apple Support", "中国工商银行客服中心").
func claimedBrand(name string) *phishingBrand {
	for index := range phishingBrands {
		brand := &phishingBrands[index]
		for _, brandName := range brand.Names {
			at := nameAt(name, brandName)
			if at < 0 {
				continue
			}
			rest := nameSeparators.ReplaceAllString(name[:at]+" "+name[at+len(brandName):], "")
			if rest == "" && commonWordNames[brandName] {
				continue
			}
			if segments(rest, serviceWords) {
				return brand
			}
		}
	}
	return nil
}

// nameAt finds a brand's name in a display name: a Latin name only as a whole word (ups, not startups).
func nameAt(name, brandName string) int {
	for offset := 0; offset < len(name); {
		at := strings.Index(name[offset:], brandName)
		if at < 0 {
			return -1
		}
		at += offset
		if !isASCIIWord(brandName) || wordBoundary(name, at, at+len(brandName)) {
			return at
		}
		offset = at + 1
	}
	return -1
}

func isASCIIWord(text string) bool {
	for _, r := range text {
		if r >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func wordBoundary(text string, start, end int) bool {
	if start > 0 {
		if r, _ := utf8.DecodeLastRuneInString(text[:start]); r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			return false
		}
	}
	if end < len(text) {
		if r, _ := utf8.DecodeRuneInString(text[end:]); r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			return false
		}
	}
	return true
}

func shorten(text string) string {
	if utf8.RuneCountInString(text) <= maxPhishingShownRunes {
		return text
	}
	runes := []rune(text)
	return string(runes[:maxPhishingShownRunes-1]) + "…"
}

type phishingAnchor struct {
	href, text string
}

func anchorsOf(body string) []phishingAnchor {
	if len(body) > maxSignInScanBytes {
		body = body[:maxSignInScanBytes]
	}
	var anchors []phishingAnchor
	tokenizer := html.NewTokenizer(strings.NewReader(body))
	var current *phishingAnchor
	runes := 0
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			return anchors
		case html.StartTagToken:
			name, hasAttr := tokenizer.TagName()
			if string(name) != "a" {
				continue
			}
			current, runes = &phishingAnchor{}, 0
			for hasAttr {
				var key, value []byte
				key, value, hasAttr = tokenizer.TagAttr()
				if strings.EqualFold(string(key), "href") {
					current.href = strings.TrimSpace(string(value))
				}
			}
		case html.TextToken:
			if left := maxPhishingAnchorTextRune - runes; current != nil && left > 0 {
				text := []rune(string(tokenizer.Text()))
				text = text[:min(len(text), left)]
				runes += len(text)
				current.text += string(text)
			}
		case html.EndTagToken:
			if name, _ := tokenizer.TagName(); string(name) == "a" && current != nil {
				anchors = append(anchors, *current)
				current = nil
			}
		}
	}
}

// linkTextSuffixes are the endings a link's text must have to be read as a web address when it has neither a scheme
// nor "www.": "setup.py" and "readme.md" are file names, not Paraguay and Moldova.
var linkTextSuffixes = map[string]bool{
	"com": true, "net": true, "org": true, "cn": true, "com.cn": true, "net.cn": true, "gov.cn": true, "io": true,
	"co": true, "uk": true, "co.uk": true, "de": true, "jp": true, "co.jp": true, "hk": true, "com.hk": true,
	"tw": true, "com.tw": true, "me": true, "app": true, "dev": true, "info": true, "biz": true, "xyz": true,
	"top": true, "us": true, "ca": true, "com.au": true, "fr": true, "it": true, "es": true, "ru": true, "kr": true,
	"co.kr": true, "in": true, "sg": true, "com.sg": true, "gov": true, "edu": true, "cc": true, "tv": true,
	"eu": true, "nl": true, "br": true, "com.br": true, "mx": true, "ch": true, "se": true, "shop": true, "site": true,
	"online": true, "vip": true, "club": true, "store": true, "link": true, "live": true, "pro": true,
}

func linkSignals(body, senderRegistrable string) []PhishingSignal {
	var signals []PhishingSignal
	seen := map[string]bool{}
	for _, anchor := range anchorsOf(body) {
		if len(signals) >= maxPhishingLinkSignals {
			break
		}
		target, err := url.Parse(anchor.href)
		if err != nil || (!strings.EqualFold(target.Scheme, "https") && !strings.EqualFold(target.Scheme, "http")) {
			continue
		}
		host := strings.ToLower(target.Hostname())
		if host == "" {
			continue
		}
		if ip := net.ParseIP(host); ip != nil {
			if !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsUnspecified() && !seen["ip "+host] {
				seen["ip "+host] = true
				signals = append(signals, PhishingSignal{Kind: PhishingIPLink, Level: PhishingLevelCaution,
					Actual: host, Href: anchor.href})
			}
			continue
		}
		shownHost := shownLinkHost(anchor.text)
		if shownHost == "" {
			continue
		}
		shownASCII, shownUnicode := domainForms(shownHost)
		shownRegistrable := registrableDomain(shownASCII)
		if shownRegistrable == "" || shownRegistrable == senderRegistrable {
			continue
		}
		finalHost := strings.ToLower(unwrappedHost(target))
		finalASCII, finalUnicode := domainForms(finalHost)
		if finalASCII == "" || hostUnder(finalASCII, linkWrapperDomains) {
			continue
		}
		finalRegistrable := registrableDomain(finalASCII)
		if finalRegistrable == "" || finalRegistrable == shownRegistrable {
			continue
		}
		shownBrand := brandOwning(shownRegistrable)
		// A sender routing its links through its own tracking domain is the common case; a sender doing it under
		// a brand's address is not.
		if shownBrand == nil && finalRegistrable == senderRegistrable {
			continue
		}
		if shownBrand != nil && shownBrand.owns(finalRegistrable) {
			continue
		}
		key := shownRegistrable + " " + finalRegistrable
		if seen[key] {
			continue
		}
		seen[key] = true
		level := PhishingLevelCaution
		if shownBrand != nil {
			level = PhishingLevelDanger
		}
		signals = append(signals, PhishingSignal{Kind: PhishingLinkTextMismatch, Level: level,
			Shown: strings.TrimPrefix(shownUnicode, "www."), Actual: strings.TrimPrefix(finalUnicode, "www."),
			Href: anchor.href})
	}
	return signals
}

// shownLinkHost is the host a link's text names when the text is nothing but a web address ("www.icbc.com.cn",
// "https://paypal.com/signin"), or "".
func shownLinkHost(text string) string {
	fields := strings.Fields(visibleOnly(text))
	if len(fields) != 1 {
		return ""
	}
	text = strings.Trim(fields[0], "<>[]()「」【】.,;:!?。，；：！？")
	match := linkTextDomain.FindStringSubmatch(text)
	if match == nil {
		return ""
	}
	host := strings.ToLower(match[2])
	if match[1] == "" && !strings.HasPrefix(host, "www.") {
		ascii, _ := domainForms(host)
		suffix, icann := publicsuffix.PublicSuffix(ascii)
		if !icann || !linkTextSuffixes[suffix] {
			return ""
		}
	}
	return host
}

// unwrappedHost is where a link really goes when a mail gateway or redirect rewrote it with the destination in its
// query: Outlook Safe Links (?url=) and Google's redirect (google.com/url?q=).
func unwrappedHost(target *url.URL) string {
	host := strings.ToLower(target.Hostname())
	var inner string
	switch {
	case strings.HasSuffix(host, ".safelinks.protection.outlook.com"):
		inner = target.Query().Get("url")
	case (host == "www.google.com" || host == "google.com") && target.Path == "/url":
		inner = target.Query().Get("q")
		if inner == "" {
			inner = target.Query().Get("url")
		}
	}
	if inner != "" {
		if parsed, err := url.Parse(inner); err == nil && parsed.Hostname() != "" &&
			(strings.EqualFold(parsed.Scheme, "https") || strings.EqualFold(parsed.Scheme, "http")) {
			return parsed.Hostname()
		}
	}
	return host
}

// hostUnder reports a host that is one of the domains or below one of them.
func hostUnder(host string, domains map[string]bool) bool {
	for candidate := host; candidate != ""; {
		if domains[candidate] {
			return true
		}
		_, rest, ok := strings.Cut(candidate, ".")
		if !ok {
			return false
		}
		candidate = rest
	}
	return false
}
