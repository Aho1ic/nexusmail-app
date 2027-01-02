package mail

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

const (
	maxOTPScanBytes = 16 * 1024
	// A code normally follows its keyword ("验证码：123456"), but a few templates
	// lead with it ("123456 is your verification code"), so both sides are scanned
	// with the trailing side given a much larger window. Provider HTML often
	// inserts a table of spacers between the phrase and the digits, so the
	// trailing window has to outrun a few dozen block-tag newlines.
	otpWindowAfter   = 200
	otpWindowBefore  = 64
	otpBeforePenalty = 100
)

// otpKeywords anchor the search. ASCII entries are matched on word boundaries so
// "pin code" cannot fire on "shipping" and "otp" cannot fire mid-word. Multi-word
// phrases allow any whitespace — including the newlines htmlToText inserts at
// block tags — between their words, so "Here is your<br>code" still matches.
//
// Bare "code" is deliberately absent: promo, coupon, discount and QR codes are
// far more common in mail than one-time passwords. Provider templates that only
// say "code" almost always qualify it ("your code", "reset code", "enter this
// code"); those phrases are listed instead.
var otpKeywords = []string{
	"验证码", "校验码", "验证代码", "动态密码", "动态口令", "短信码", "验证碼", "驗證碼",
	"登录码", "登陆码", "确认码", "安全码", "安全代码", "安全验证码", "校验代码", "你的代码",
	"此代码", "该代码", "动态码", "激活码", "一次性代码", "一次性密码", "临时密码", "通行码",
	"verification code", "verify code", "confirmation code", "security code",
	"login code", "access code", "auth code", "authentication code",
	"one-time password", "one time password", "one-time code", "one time code",
	"passcode", "pin code", "otp", "PIN",
	// Microsoft, Adobe and similar identity mails lead with "Here is your code:"
	// and never say "verification code". "your code" is the smallest phrase that
	// catches those without also matching "discount code" / "promo code".
	"your code", "reset code", "recovery code",
	"sign-in code", "signin code", "sign in code",
	"enter this code", "enter the code", "enter code",
	"code is", "code:",
	"secret code", "temporary code", "backup code",
	"sms code", "email code", "2fa code", "totp",
	// The app's other languages, the same list as the Swift extractor
	// (OTPExtractor.keywords). The subject check that decides whether a
	// notification or widget may show a subject runs here, so a keyword missing
	// from this list put a Japanese or Korean code on the lock screen
	// (2026-12-01 R04).
	// Traditional Chinese.
	"驗證代碼", "確認碼", "安全碼", "安全代碼", "動態密碼", "動態碼", "一次性密碼", "登入碼", "認證碼", "啟用碼",
	"你的代碼", "此代碼",
	// Japanese.
	"認証コード", "確認コード", "認証番号", "確認番号", "ワンタイムパスワード", "ワンタイムコード",
	"セキュリティコード", "パスコード", "ログインコード", "検証コード",
	// Korean.
	"인증번호", "인증 번호", "인증코드", "인증 코드", "확인코드", "확인 코드", "보안코드", "보안 코드",
	"일회용 비밀번호", "로그인 코드",
	// German.
	"bestätigungscode", "verifizierungscode", "sicherheitscode", "einmalpasswort", "einmalcode",
	"anmeldecode", "zugangscode", "ihr code", "dein code", "code lautet",
	// French.
	"code de vérification", "code de validation", "code de confirmation", "code de sécurité",
	"code à usage unique", "mot de passe à usage unique", "code de connexion", "code d'accès", "code d’accès",
	"votre code",
	// Spanish.
	"código de verificación", "código de validación", "código de confirmación", "código de seguridad",
	"código de acceso", "código de un solo uso", "contraseña de un solo uso", "código de inicio de sesión",
	"tu código", "su código",
	// Portuguese (Brazil).
	"código de verificação", "código de validação", "código de confirmação", "código de segurança",
	"código de acesso", "código de uso único", "senha de uso único", "código de login", "seu código",
}

// DetectOTP reports the one-time code a message carries, if any.
//
// Detection is keyword-anchored and never guesses from a bare digit run: order
// numbers, tracking numbers, dates and amounts all look like codes, and putting
// the wrong number in a notification the user copies blindly is worse than
// showing no notification at all.
func DetectOTP(subject, text, htmlBody string) (string, bool) {
	return detectOTPInSegments(otpSegments(subject, text, htmlBody))
}

func detectOTPInSegments(segments []string) (string, bool) {
	for _, segment := range segments {
		if code, ok := detectOTPInSegment(segment); ok {
			return code, true
		}
	}
	return "", false
}

// otpSegments orders the corpus by trustworthiness. The HTML rendition is
// scanned before Parsed.Text because when a message has no text/plain part the
// parser fills Text with a tag-stripped copy (parser.go) that glues adjacent
// cells together, so "<td>123456</td><td>10 分钟</td>" arrives as "12345610" —
// an 8-digit run that would pass for a code.
//
// History a reply quotes is not scanned, nor are addresses (textForCodes, codeScan).
func otpSegments(subject, text, htmlBody string) []string {
	fromHTML, fromText := textForCodes(subject, text, htmlBody)
	return codeSegments(subject, fromHTML, fromText)
}

// codeSegments are the texts that say something, as the extractor reads them (codeScan).
func codeSegments(texts ...string) []string {
	segments := make([]string, 0, len(texts))
	for _, candidate := range texts {
		if trimmed := strings.TrimSpace(codeScan(candidate)); trimmed != "" {
			segments = append(segments, truncateUTF8(trimmed, maxOTPScanBytes))
		}
	}
	return segments
}

// OTPScanText is the plain text another extractor should read for the same
// message: the subject, then the HTML flattened at block boundaries, or the
// text part when there is no HTML. It is never the raw markup (CSS colours and
// attribute values read as codes) and never the parser's tag-stripped fallback,
// which glues table cells into one run. Quoted history and addresses are left out
// as they are for DetectOTP. The result fits maxOTPScanBytes.
func OTPScanText(subject, text, htmlBody string) string {
	body, plain := textForCodes(subject, text, htmlBody)
	if strings.TrimSpace(body) == "" {
		body = plain
	}
	return truncateUTF8(strings.TrimSpace(codeScan(subject))+"\n"+strings.TrimSpace(codeScan(body)), maxOTPScanBytes)
}

func detectOTPInSegment(segment string) (string, bool) {
	runs := alnumRuns(segment)
	if len(runs) == 0 {
		return "", false
	}
	best, bestRank := "", 0
	for _, keyword := range otpKeywords {
		for _, match := range indexAllKeyword(segment, keyword) {
			for _, run := range runs {
				distance, near := keywordDistance(run, match.start, match.end)
				if !near {
					continue
				}
				score := otpScore(run, segment)
				if score == 0 {
					continue
				}
				// Shape dominates proximity: a 6-digit run 40 bytes away still beats
				// a 4-digit run sitting right next to the keyword.
				if rank := score*1000 - distance; rank > bestRank {
					best, bestRank = run.value, rank
				}
			}
		}
	}
	return best, bestRank > 0
}

// codesInSegment returns every run near a keyword that can be a code, the likeliest shapes first and the upper ones of a
// shape before the lower: a reply has the newest letter on top. "Code:" and "code is" are said of products and errors too, so
// they speak only for the one run detectOTPInSegment would choose, and not for the quantity and the price beside it.
func codesInSegment(segment string) []string {
	type candidate struct {
		alnumRun
		score int
		taken bool
	}
	var candidates []candidate
	for _, run := range alnumRuns(segment) {
		if score := otpScore(run, segment); score > 0 && !isYearOrOffset(run, segment) {
			candidates = append(candidates, candidate{alnumRun: run, score: score})
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	for _, keyword := range otpKeywords {
		loose := keyword == "code:" || keyword == "code is"
		for _, match := range indexAllKeyword(segment, keyword) {
			best, bestRank := -1, 0
			for i := range candidates {
				distance, near := keywordDistance(candidates[i].alnumRun, match.start, match.end)
				if !near {
					continue
				}
				if rank := candidates[i].score*1000 - distance; rank > bestRank {
					best, bestRank = i, rank
				}
				candidates[i].taken = candidates[i].taken || !loose
			}
			if best >= 0 {
				candidates[best].taken = true
			}
		}
	}
	candidates = slices.DeleteFunc(candidates, func(one candidate) bool { return !one.taken })
	slices.SortFunc(candidates, func(a, b candidate) int { return cmp.Or(b.score-a.score, a.start-b.start) })
	var codes []string
	for _, one := range candidates {
		if !slices.Contains(codes, one.value) {
			codes = append(codes, one.value)
		}
	}
	return codes
}

// codeWord is the bare word, which otpKeywords leaves out.
var codeWord = regexp.MustCompile(`(?i)\bcodes?\b|\bcódigos?\b|代码|代碼|コード|코드`)

// codesBelowTheirWords returns what looks like a code and stands alone on the line below one that speaks of a code. That is not
// sure enough to offer, and enough to hide: half of Steam's codes have one digit or none, and GitHub says "entering the code below:".
func codesBelowTheirWords(segment string) []string {
	var codes []string
	above := ""
	for line := range strings.SplitSeq(segment, "\n") {
		line = strings.Trim(line, " \t\r\u00a0>*")
		if !strings.ContainsFunc(line, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
			continue
		}
		if code := loneCode(line); code != "" && (codeWord.MatchString(above) ||
			slices.ContainsFunc(otpKeywords, func(keyword string) bool { return indexAllKeyword(above, keyword) != nil })) {
			codes = append(codes, code)
		}
		above = line
	}
	return codes
}

// loneCode returns the line in one piece when it is five to eight capitals and digits and nothing else. Four could be a year, which
// would then be hidden in every date. Without a digit it counts when it has no vowel: "PRICE" below "PRODUCT CODE" is a word.
func loneCode(line string) string {
	if len(line) > len("1234 5678") {
		return ""
	}
	for _, run := range alnumRuns(line) {
		if run.start == 0 && run.end == len(line) && len(run.value) >= 5 && len(run.value) <= 8 && run.value == strings.ToUpper(run.value) &&
			(strings.ContainsAny(run.value, "0123456789") || !strings.ContainsAny(run.value, "AEIOU")) {
			return run.value
		}
	}
	return ""
}

var (
	zoneOffset = regexp.MustCompile(`^[01]\d(?:00|30|45)$`)
	dateGoesOn = regexp.MustCompile(`^(?:년|\.\s?\d|,?\s+(?:at |um |à )?\d{1,2}:\d\d)`)
)

// isYearOrOffset reports the "2026" of "Dec 1, 2026" and the "0800" of "+0800". The line above a quoted letter has them close
// to its words, and a year taken for a code would be hidden wherever a date stands, in this mail and in the next ones. A year
// is a code only where one stands: first on its line or after a colon, with no month or time behind it.
func isYearOrOffset(run alnumRun, segment string) bool {
	if len(run.value) != 4 || !isAllDigits(run.value) {
		return false
	}
	before := segment[:run.start]
	if (strings.HasSuffix(before, "+") || strings.HasSuffix(before, "-")) && zoneOffset.MatchString(run.value) {
		return true
	}
	if !strings.HasPrefix(run.value, "19") && !strings.HasPrefix(run.value, "20") {
		return false
	}
	before = strings.TrimRight(before, " \t>")
	startsValue := before == "" || strings.HasSuffix(before, "\n") || strings.HasSuffix(before, ":") || strings.HasSuffix(before, "：")
	return !startsValue || dateGoesOn.MatchString(segment[run.end:])
}

func keywordDistance(run alnumRun, keywordStart, keywordEnd int) (int, bool) {
	if run.start >= keywordEnd {
		distance := run.start - keywordEnd
		return distance, distance <= otpWindowAfter
	}
	if run.end <= keywordStart {
		distance := keywordStart - run.end
		return distance + otpBeforePenalty, distance <= otpWindowBefore
	}
	// The run overlaps the keyword, so it is the keyword itself ("OTP") rather
	// than a code next to it.
	return 0, false
}

// otpScore ranks a candidate by shape, returning 0 for anything that cannot be a
// code. Six digits is by far the most common length, so it outranks every other
// shape regardless of how close a rival sits to the keyword.
func otpScore(run alnumRun, segment string) int {
	value := run.value
	if run.isDashed {
		// Slack-style "ABC-D3F": two halves of three upper-case letters or digits.
		// It may have no digit at all, so it ranks below every digit shape and an
		// all-letter one below a mixed one.
		if strings.ContainsAny(value, "0123456789") {
			return 50
		}
		return 40
	}
	if len(value) < 4 || len(value) > 8 {
		return 0
	}
	digits := 0
	for index := 0; index < len(value); index++ {
		if value[index] >= '0' && value[index] <= '9' {
			digits++
		}
	}
	if digits == 0 {
		return 0
	}
	if digits < len(value) {
		// Mixed alphanumeric codes are always printed uppercase; a lower-case mix
		// is a word with a digit stuck to it ("step2", "utf8", "h5page").
		if value != strings.ToUpper(value) || digits < 2 {
			return 0
		}
		return 50
	}
	if looksLikeAmountOrDate(run, segment) {
		return 0
	}
	switch len(value) {
	case 6:
		return 100
	case 4:
		return 85
	case 5:
		return 80
	case 8:
		if run.isSegmented {
			return 90
		}
		return 70
	default:
		return 65
	}
}

// looksLikeAmountOrDate rejects digit runs whose neighbours mark them as prices,
// percentages, dates, times or dotted version numbers.
func looksLikeAmountOrDate(run alnumRun, segment string) bool {
	before := segment[max(0, run.start-15):run.start]
	after := segment[run.end:min(len(segment), run.end+10)]
	// Units and currency marks are commonly spaced away from the number, while a
	// date separator never is, so only the former tolerate whitespace.
	spacedBefore := strings.TrimRight(before, " \t :：#")
	spacedAfter := strings.TrimLeft(after, " \t ")
	for _, symbol := range []string{"¥", "￥", "$", "€", "£"} {
		if strings.HasSuffix(spacedBefore, symbol) {
			return true
		}
	}
	for _, curr := range []string{"usd", "cny", "rmb", "eur", "gbp"} {
		if strings.HasSuffix(strings.ToLower(spacedBefore), curr) {
			return true
		}
	}
	for _, prefix := range []string{"订单号", "订单编号", "物流单号", "运单号", "快递单号", "单号", "order id", "order no", "order #", "tracking #"} {
		if strings.HasSuffix(strings.ToLower(spacedBefore), prefix) {
			return true
		}
	}
	for _, unit := range []string{"年", "%", "％", "元"} {
		if strings.HasPrefix(spacedAfter, unit) {
			return true
		}
	}
	// A digit on the far side of a separator means this run is one field of a
	// larger number: 2024-08-20, 12:30:00, 1.234.567, 3/4.
	if len(after) >= 2 && strings.ContainsRune(".-/:", rune(after[0])) && after[1] >= '0' && after[1] <= '9' {
		return true
	}
	if length := len(before); length >= 2 && strings.ContainsRune(".-/:", rune(before[length-1])) && before[length-2] >= '0' && before[length-2] <= '9' {
		return true
	}
	return false
}

type alnumRun struct {
	value       string
	start       int
	end         int
	isSegmented bool
	// isDashed marks two three-character upper-case halves joined by one
	// hyphen ("ABC-D3F"), the shape Slack and a few others mail.
	isDashed bool
}

func alnumRuns(input string) []alnumRun {
	var basicRuns []alnumRun
	for offset := 0; offset < len(input); {
		if !isASCIIAlnum(input[offset]) {
			offset++
			continue
		}
		start := offset
		for offset < len(input) && isASCIIAlnum(input[offset]) {
			offset++
		}
		basicRuns = append(basicRuns, alnumRun{value: input[start:offset], start: start, end: offset})
	}

	runs := make([]alnumRun, len(basicRuns))
	copy(runs, basicRuns)

	// Also detect segmented digit runs (e.g. 123 456, 123-456, 1234 5678, 1234-5678, 12 34 56)
	for i := 0; i < len(basicRuns)-1; i++ {
		r1 := basicRuns[i]
		r2 := basicRuns[i+1]
		sep := input[r1.end:r2.start]
		if dashedHalves(input, r1, r2) {
			runs = append(runs, alnumRun{value: r1.value + r2.value, start: r1.start, end: r2.end, isSegmented: true, isDashed: true})
			continue
		}
		if !isAllDigits(r1.value) || !isAllDigits(r2.value) {
			continue
		}
		if sep != " " && sep != "-" {
			continue
		}
		if (len(r1.value) == 3 && len(r2.value) == 3) || (len(r1.value) == 4 && len(r2.value) == 4) {
			runs = append(runs, alnumRun{
				value:       r1.value + r2.value,
				start:       r1.start,
				end:         r2.end,
				isSegmented: true,
			})
		} else if len(r1.value) == 2 && len(r2.value) == 2 && i+2 < len(basicRuns) {
			r3 := basicRuns[i+2]
			if isAllDigits(r3.value) && len(r3.value) == 2 && input[r2.end:r3.start] == sep {
				runs = append(runs, alnumRun{
					value:       r1.value + r2.value + r3.value,
					start:       r1.start,
					end:         r3.end,
					isSegmented: true,
				})
			}
		}
	}
	return runs
}

// dashedHalves reports "ABC-D3F": two runs of exactly three upper-case letters
// or digits, at least one of them not all digits (3+3 digits are handled above),
// joined by a single hyphen and not part of a longer hyphenated chain such as a
// part number or UUID ("ABC-DEF-GHI").
func dashedHalves(input string, r1, r2 alnumRun) bool {
	if len(r1.value) != 3 || len(r2.value) != 3 || input[r1.end:r2.start] != "-" {
		return false
	}
	if isAllDigits(r1.value) && isAllDigits(r2.value) {
		return false
	}
	if r1.value != strings.ToUpper(r1.value) || r2.value != strings.ToUpper(r2.value) {
		return false
	}
	if r1.start > 0 && (input[r1.start-1] == '-' || input[r1.start-1] == '_') {
		return false
	}
	if r2.end < len(input) && (input[r2.end] == '-' || input[r2.end] == '_') {
		return false
	}
	return true
}

func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := range s {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

type keywordSpan struct {
	start int
	end   int
}

// indexAllKeyword finds every case-insensitive occurrence of keyword while
// keeping offsets in the original string, and requires a non-alphanumeric
// neighbour on any ASCII edge so keywords cannot match inside a longer word.
// Multi-word keywords accept any Unicode whitespace between their words so a
// phrase split across HTML blocks still counts as one hit.
func indexAllKeyword(haystack, keyword string) []keywordSpan {
	parts := strings.Fields(keyword)
	if len(parts) == 0 {
		return nil
	}
	if len(parts) == 1 {
		return indexAllKeywordExact(haystack, parts[0])
	}
	return indexAllKeywordFlexible(haystack, parts)
}

func indexAllKeywordExact(haystack, keyword string) []keywordSpan {
	var positions []keywordSpan
	for offset := 0; offset+len(keyword) <= len(haystack); offset++ {
		end := offset + len(keyword)
		if keyword == "PIN" {
			if haystack[offset:end] != "PIN" {
				continue
			}
		} else if !strings.EqualFold(haystack[offset:end], keyword) {
			continue
		}
		if keyword == "code:" {
			before := strings.TrimRight(haystack[:offset], " \t\n\r")
			lowerBefore := strings.ToLower(before)
			if strings.HasSuffix(lowerBefore, "discount") || strings.HasSuffix(lowerBefore, "promo") ||
				strings.HasSuffix(lowerBefore, "coupon") || strings.HasSuffix(lowerBefore, "voucher") ||
				strings.HasSuffix(lowerBefore, "gift") || strings.HasSuffix(lowerBefore, "qr") {
				continue
			}
		}
		if !asciiKeywordBoundary(haystack, offset, end, keyword[0], keyword[len(keyword)-1]) {
			continue
		}
		positions = append(positions, keywordSpan{start: offset, end: end})
		offset = end - 1
	}
	return positions
}

func indexAllKeywordFlexible(haystack string, parts []string) []keywordSpan {
	var positions []keywordSpan
	first := parts[0]
	for offset := 0; offset+len(first) <= len(haystack); offset++ {
		if !strings.EqualFold(haystack[offset:offset+len(first)], first) {
			continue
		}
		if strings.Join(parts, " ") == "code is" {
			before := strings.TrimRight(haystack[:offset], " \t\n\r")
			lowerBefore := strings.ToLower(before)
			if strings.HasSuffix(lowerBefore, "discount") || strings.HasSuffix(lowerBefore, "promo") ||
				strings.HasSuffix(lowerBefore, "coupon") || strings.HasSuffix(lowerBefore, "voucher") ||
				strings.HasSuffix(lowerBefore, "gift") || strings.HasSuffix(lowerBefore, "qr") {
				continue
			}
		}
		if !asciiKeywordBoundaryLeft(haystack, offset, first[0]) {
			continue
		}
		end, ok := matchKeywordParts(haystack, offset, parts)
		if !ok {
			continue
		}
		positions = append(positions, keywordSpan{start: offset, end: end})
		offset = end - 1
	}
	return positions
}

func matchKeywordParts(haystack string, start int, parts []string) (int, bool) {
	cursor := start + len(parts[0])
	for _, part := range parts[1:] {
		gap := skipKeywordGap(haystack, cursor)
		if gap == cursor {
			return 0, false
		}
		if gap+len(part) > len(haystack) || !strings.EqualFold(haystack[gap:gap+len(part)], part) {
			return 0, false
		}
		cursor = gap + len(part)
	}
	if !asciiKeywordBoundaryRight(haystack, cursor, parts[len(parts)-1][len(parts[len(parts)-1])-1]) {
		return 0, false
	}
	return cursor, true
}

func skipKeywordGap(input string, offset int) int {
	cursor := offset
	for cursor < len(input) {
		r, size := utf8.DecodeRuneInString(input[cursor:])
		if !unicode.IsSpace(r) && r != '-' {
			break
		}
		cursor += size
	}
	return cursor
}

func asciiKeywordBoundary(haystack string, start, end int, first, last byte) bool {
	return asciiKeywordBoundaryLeft(haystack, start, first) && asciiKeywordBoundaryRight(haystack, end, last)
}

func asciiKeywordBoundaryLeft(haystack string, start int, first byte) bool {
	return start == 0 || !isASCIIAlnum(first) || !isASCIIAlnum(haystack[start-1])
}

func asciiKeywordBoundaryRight(haystack string, end int, last byte) bool {
	return end == len(haystack) || !isASCIIAlnum(last) || !isASCIIAlnum(haystack[end])
}

func isASCIIAlnum(value byte) bool {
	return (value >= '0' && value <= '9') || (value >= 'a' && value <= 'z') || (value >= 'A' && value <= 'Z')
}

func truncateUTF8(input string, limit int) string {
	if len(input) <= limit {
		return input
	}
	cut := limit
	for cut > 0 && input[cut]&0xC0 == 0x80 {
		cut--
	}
	return input[:cut]
}

// htmlBlockTags are the elements whose boundaries become a newline, so digits
// from neighbouring cells or paragraphs never merge into one run.
var htmlBlockTags = map[string]bool{
	"address": true, "article": true, "aside": true, "blockquote": true, "br": true,
	"caption": true, "center": true, "dd": true, "div": true, "dl": true, "dt": true, "fieldset": true,
	"figure": true, "footer": true, "form": true, "h1": true, "h2": true, "h3": true,
	"h4": true, "h5": true, "h6": true, "header": true, "hr": true, "li": true,
	"main": true, "nav": true, "ol": true, "p": true, "pre": true, "section": true,
	"span": true, "table": true, "tbody": true, "td": true, "tfoot": true, "th": true,
	"thead": true, "tr": true, "ul": true,
}

// htmlToText flattens HTML for code detection. bluemonday's StrictPolicy — used
// as the parser's text fallback — drops tags without inserting whitespace, so
// "<td>123456</td><td>10 分钟</td>" collapses into "12345610" and the real code
// is unrecoverable. Emitting a newline at every block boundary keeps the runs
// apart.
func htmlToText(input string) string {
	whole, _ := flattenHTML(input, false)
	return whole
}

// flattenHTML is htmlToText, with the elements marked as quoted history (quoteAttribute) on their own when apart is set.
func flattenHTML(input string, apart bool) (text, quoted string) {
	if input == "" {
		return "", ""
	}
	tokenizer := html.NewTokenizer(strings.NewReader(input))
	var own, history strings.Builder
	output := &own
	skipDepth := 0
	// quoting is the element of the quote the words stand in, and quoteDepth how many of its name are open in it.
	quoting, quoteDepth := "", 0
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			// Also of malformed markup: whatever was flattened so far still beats nothing.
			return own.String(), history.String()
		case html.TextToken:
			if skipDepth == 0 {
				output.Write(tokenizer.Text())
			}
		case html.StartTagToken:
			name, hasAttributes := tokenizer.TagName()
			tag := string(name)
			switch {
			case !apart:
			case quoting == tag:
				quoteDepth++
			case quoting == "" && hasAttributes:
				switch quoteMark(tokenizer) {
				case quoteWithin:
					quoting, quoteDepth = tag, 1
					// For splitQuotedLines, which reads on below a quote it has seen.
					own.WriteString("\n>\n")
					output = &history
				case quoteOnward:
					// No element has this name, so none ends it.
					quoting, output = quoteOnward, &history
				}
			}
			if tag == "script" || tag == "style" {
				skipDepth++
				continue
			}
			if htmlBlockTags[tag] {
				output.WriteByte('\n')
			}
		case html.EndTagToken:
			name, _ := tokenizer.TagName()
			tag := string(name)
			if quoting != "" && quoting == tag {
				if quoteDepth--; quoteDepth == 0 {
					quoting, output = "", &own
				}
			}
			if tag == "script" || tag == "style" {
				if skipDepth > 0 {
					skipDepth--
				}
				continue
			}
			if htmlBlockTags[tag] {
				output.WriteByte('\n')
			}
		case html.SelfClosingTagToken:
			name, _ := tokenizer.TagName()
			if htmlBlockTags[string(name)] {
				output.WriteByte('\n')
			}
		}
	}
}

// quoteMark is the quoteAttribute of the start tag the tokenizer stands at, or "".
func quoteMark(tokenizer *html.Tokenizer) string {
	for more := true; more; {
		var key, value []byte
		key, value, more = tokenizer.TagAttr()
		if string(key) == quoteAttribute {
			return string(value)
		}
	}
	return ""
}
