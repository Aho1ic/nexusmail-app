package mail

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/net/html"
)

// A sign-in link ("magic link") is a one-time https link that signs the reader in or confirms their address: "Sign in
// to Example", "Verify your email". DetectSignInLink finds one so the app can offer it next to the codes it already
// offers. It is deliberately strict, because offering the wrong link is worse than offering none:
//
//   - the subject must be about signing in or verifying (signInSubject);
//   - the link must be https, and its own text must say so (signInAction), or be a bare "continue" / "click here"
//     button in such a message (genericAction);
//   - unsubscribe, settings, privacy and help links never count, and nothing counts in a message about deleting, closing or
//     cancelling something (undoes);
//   - two different candidate links make the message ambiguous, and none is offered.
const (
	maxSignInLinkBytes = 2048
	maxSignInScanBytes = 512 * 1024
	// maxLinksToHide bounds LinksToHide. A mail about ending something has one link that does it and one that takes it back,
	// and perhaps the same two again in its text.
	maxLinksToHide = 8
)

var (
	signInSubject = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`sign[\s-]?in`, `log[\s-]?in`, `magic\s*link`, `verify`, `verification`, `confirm`, `\bactivate`, `one[\s-]?time`,
		`登录`, `登入`, `登陆`, `验证`, `驗證`, `确认`, `確認`, `激活`, `啟用`,
		`ログイン`, `サインイン`, `認証`, `로그인`, `인증`, `확인`,
		`anmeld`, `bestätig`, `connexion`, `connecter`, `vérifi`, `confirmez`, `iniciar sesión`, `verifica`,
		`confirma`, `entrar`, `acesso`,
	}, `|`))
	signInAction = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`sign[\s-]?in`, `log[\s-]?in`, `magic\s*link`, `verify`, `confirm`, `\bactivate`,
		`登录`, `登入`, `登陆`, `验证`, `驗證`, `确认`, `確認`, `激活`, `啟用`,
		`ログイン`, `サインイン`, `認証`, `로그인`, `인증`, `확인`,
		`anmelden`, `bestätigen`, `se connecter`, `connexion`, `vérifier`, `confirmer`, `iniciar sesión`,
		`verificar`, `confirmar`, `entrar`,
	}, `|`))
	// setsPassword finds the words beside a link that sets a new password: whoever has it takes the account.
	setsPassword = regexp.MustCompile(`(?i)reset|password|passwort|zurücksetz|mot de passe|réinitialis|contraseña|restablec|senha|redefin|` +
		`重置|重设|重設|找回|密码|密碼|リセット|パスワード|재설정|비밀번호`)
	// newPassword finds a subject about setting a new password, asked for because the old one is forgotten.
	newPassword = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`(?:reset|forgot|recover|new|set|create|choose)\b.{0,30}\bpassword`, `password\b.{0,20}\b(?:reset|recovery|assistance)`,
		`passwort.{0,20}(?:zurücksetz|vergessen)|(?:neues|zurücksetz\S*).{0,20}passwort`,
		`(?:réinitialis|nouveau|oubli).{0,30}mot de passe|mot de passe.{0,20}oubli`,
		`(?:restablec|recuper|nueva|cambi).{0,30}contraseña|contraseña.{0,20}olvid`,
		`(?:redefin|recuper|nova|alter).{0,30}senha|senha.{0,20}esquec`,
		`(?:重置|重设|重設|找回|忘记|忘記|设置新|設定新|修改).{0,8}(?:密码|密碼)|(?:密码|密碼).{0,6}(?:重置|重设|重設|找回)`,
		`パスワード.{0,8}(?:リセット|再設定|再発行|お忘れ)`, `비밀번호.{0,6}(?:재설정|초기화|찾기)`,
	}, `|`))
	// isSetAlready finds one that only tells that it was done.
	isSetAlready  = regexp.MustCompile(`(?i)\b(?:was|were|has been|have been|successful(?:ly)?|changed|wurde|erfolgreich|ha sido|foi)\b|a été|已|成功|しました|완료|되었`)
	genericAction = regexp.MustCompile(`(?i)^\s*(` + strings.Join([]string{
		`continue`, `click here`, `open`, `go`, `here`, `get started`,
		`继续`, `繼續`, `点击此处`, `点击这里`, `點擊此處`, `立即前往`,
		`続ける`, `こちら`, `계속`, `여기`, `weiter`, `continuer`, `continuar`, `aquí`, `aqui`,
	}, `|`) + `)\s*[>→»›.!]*\s*$`)
	notSignIn = regexp.MustCompile(`(?i)unsubscribe|opt[\s-]?out|preferences|privacy|terms|help|support|faq|` +
		`退订|退訂|取消订阅|取消訂閱|隐私|隱私|帮助|幫助|配信停止|구독\s*취소|abmelden|désabonner|desuscrib|cancelar`)
	// undoes finds a message about ending something: closing an account, cancelling an order, leaving a list. Its button
	// says "Confirm" like the others and does what cannot be taken back, so nothing of such a message is offered. The words
	// stand at the start of one, so that "undeleted" and an address such as "/candelete" are not among them.
	undoes = regexp.MustCompile(`(?i)\b(?:delet(?:e|ed|es|ing|ion)|deactivat|disabl|cancel|terminat|remov(?:e|al|ing)\b|clos(?:e|ing|ure)\b(?:\s+(?:of\s+)?(?:your|my|the|this))?\s+account|account\s+clos|` +
		`unsubscri|opt[\s-]?out|lösch|kündig|deaktivier|stornier|abmeld|abbestell|supprim|suppression|désactiv|annul|résili|désabonn|désinscri|` +
		`elimin|borr(?:ar|ado)|desactiv|desuscri|dar(?:se)?\s+de\s+baja|exclu(?:ir|são)|desativ|encerr|descadastr)|` +
		`删除|刪除|注销|註銷|销户|銷戶|停用|撤销|撤銷|取消|退订|退訂|解绑|解綁|关闭(?:账|帐|您的账|您的帐|你的账|你的帐)|關閉(?:帳|您的帳|你的帳)|` +
		`削除|退会|解約|(?:登録|配信|購読)解除|キャンセル|配信停止|無効化|삭제|탈퇴|해지|취소|비활성|구독\s*취소`)
	plainURL = regexp.MustCompile(`https://[^\s<>"'）)\]]+`)
	// mixed finds letters beside digits, or a capital behind a small letter: a token has them, a word in an address mostly not.
	mixed = regexp.MustCompile(`[A-Za-z][0-9]|[0-9][A-Za-z]|[a-z][A-Z]`)
)

// DetectSignInLink returns the message's one sign-in link, or "" when it has none or more than one.
func DetectSignInLink(subject, text, htmlBody string) string {
	if links := signInLinks(subject, text, htmlBody, false, false); len(links) == 1 {
		return links[0]
	}
	return "" // none, or two different ones: ambiguous
}

// DetectPasswordLink returns the message's one link that sets a new password, or "" when it has none or more than one. The subject must
// be about a new password (newPassword), which one that only tells of a change ("Your password was changed") is not: nobody asked for
// its link. The app names it and the domain it goes to, and nothing opens it but the person's tap. It stays among LinksToHide.
func DetectPasswordLink(subject, text, htmlBody string) string {
	if !newPassword.MatchString(subject) || isSetAlready.MatchString(subject) || undoes.MatchString(subject) {
		return ""
	}
	var candidates []linkCandidate
	if strings.TrimSpace(htmlBody) != "" {
		candidates = linksInHTML(truncateUTF8(htmlBody, maxSignInScanBytes))
	} else {
		candidates = linksInText(truncateUTF8(text, maxSignInScanBytes))
	}
	if links := pickLinks(candidates, false, false, setsPassword); len(links) == 1 {
		return links[0]
	}
	return ""
}

// LinksToHide returns the links that sign in, confirm or set a password and that DetectSignInLink leaves out: those that end
// something (undoes), and those that sign in or confirm where there are several, or where the text beside the page has an
// address of its own. Such a link takes one tap too, and by whoever has it, so it must not leave the device with the text. That
// there are two is no reason to let both go, nor is the way the text is laid out (looseLinksInText), nor a subject that speaks of
// something else ("Welcome to Example"). They are for that alone: nothing may offer them to anyone.
func LinksToHide(subject, text, htmlBody string) []string {
	aboutSigningIn := signInSubject.MatchString(subject) || setsPassword.MatchString(subject)
	loose := looseLinksInText(truncateUTF8(text, maxSignInScanBytes), aboutSigningIn)
	links := signInLinks(subject, text, htmlBody, true, true)
	offered := DetectSignInLink(subject, text, htmlBody)
	for _, link := range append(signInLinks(subject, text, htmlBody, false, true), loose...) {
		if len(links) < maxLinksToHide && link != offered && !slices.Contains(links, link) {
			links = append(links, link)
		}
	}
	return links
}

// signInLinks finds the links that end something, or those that do not. Those to hide are looked for in the text beside the
// page as well (besidePage): the text is what goes out, and its addresses can be others than the page's, which often count its
// clicks.
func signInLinks(subject, text, htmlBody string, ending, besidePage bool) []string {
	ends := undoes.MatchString(subject)
	if !signInSubject.MatchString(subject) || ends && !ending {
		return nil
	}
	var candidates []linkCandidate
	isPage := strings.TrimSpace(htmlBody) != ""
	if isPage {
		candidates = linksInHTML(truncateUTF8(htmlBody, maxSignInScanBytes))
	}
	if !isPage || besidePage {
		candidates = append(candidates, linksInText(truncateUTF8(text, maxSignInScanBytes))...)
	}
	return pickSignInLinks(candidates, ends, ending)
}

type linkCandidate struct {
	href, text string
}

func linksInHTML(body string) []linkCandidate {
	var anchors []linkCandidate
	tokenizer := html.NewTokenizer(strings.NewReader(body))
	var current *linkCandidate
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			return anchors
		case html.StartTagToken:
			name, hasAttr := tokenizer.TagName()
			if string(name) != "a" {
				continue
			}
			current = &linkCandidate{}
			for hasAttr {
				var key, value []byte
				key, value, hasAttr = tokenizer.TagAttr()
				if strings.EqualFold(string(key), "href") {
					current.href = strings.TrimSpace(string(value))
				}
			}
		case html.TextToken:
			if current != nil && len(current.text) < 200 {
				current.text += string(tokenizer.Text())
			}
		case html.EndTagToken:
			if name, _ := tokenizer.TagName(); string(name) == "a" && current != nil {
				anchors = append(anchors, *current)
				current = nil
			}
		}
	}
}

// linksInText reads a plain-text body: an https URL on a line, or right after a line, that says what it is for.
func linksInText(text string) []linkCandidate {
	var candidates []linkCandidate
	lines := strings.Split(text, "\n")
	for index, line := range lines {
		above := ""
		if index > 0 {
			above = lines[index-1]
		}
		for _, match := range plainURL.FindAllString(line, -1) {
			// pickSignInLinks takes none with this much around it, and a copy of a long line for each link in it adds up to
			// gigabytes.
			if len(above)+len(line)-len(match) > 1024 {
				continue
			}
			context := above + " " + strings.Replace(line, match, "", 1)
			candidates = append(candidates, linkCandidate{href: strings.TrimRight(match, ".,;:!?"), text: context})
		}
	}
	return candidates
}

// looseLinksInText is linksInText for hiding alone. A link that is missed there leaves the device, so the words may stand above
// an empty line or below the link, in a long sentence, or beside "Need help?". In a message about signing in, confirming or a
// new password (aboutSigningIn) the words are enough, and so is an address that holds a token; in any other it takes both. The
// rest are pages, and an AI tool can do nothing with one it does not see: "Order confirmation" and "Login page is broken (#12)"
// are about confirming and signing in as well. The links are as the text has them, "&amp;" and all, or they would not be found
// in it.
func looseLinksInText(text string, aboutSigningIn bool) []string {
	var named, tokens []string
	add := func(link string, to *[]string) {
		if len(*to) < maxLinksToHide && !slices.Contains(*to, link) {
			*to = append(*to, link)
		}
	}
	says := func(words string) bool {
		// "Unsubscribe" stands at the foot of most mail that is about something else.
		return signInAction.MatchString(words) || setsPassword.MatchString(words) || aboutSigningIn && undoes.MatchString(words)
	}
	lines := strings.Split(text, "\n")
	saysNothing := func(i int) bool {
		return i >= 0 && i < len(lines) && !strings.ContainsFunc(lines[i], unicode.IsLetter)
	}
	for i, line := range lines {
		links := plainURL.FindAllString(line, -1)
		if links == nil {
			continue
		}
		above, below := i-1, i+1
		for saysNothing(above) {
			above--
		}
		for saysNothing(below) {
			below++
		}
		// A line further each way, when the sentence goes on over the end of one.
		if above > 0 && !saysNothing(above-1) {
			above--
		}
		if below < len(lines)-1 && !saysNothing(below+1) {
			below++
		}
		around := plainURL.ReplaceAllString(strings.Join(lines[max(above, 0):min(below+1, len(lines))], " "), " ")
		saidAround := says(around)
		for _, link := range links {
			link = strings.TrimRight(link, ".,;:!?")
			if _, ok := usableSignInLink(link); !ok {
				continue
			}
			isNamed := !notSignIn.MatchString(link) && (saidAround || says(linkWords(link)))
			if isNamed && aboutSigningIn {
				add(link, &named)
			} else if (isNamed || aboutSigningIn) && holdsToken(link) {
				add(link, &tokens)
			}
		}
	}
	return append(named, tokens...)
}

// holdsToken reports whether the address has something behind its host that looks made up by a machine ("/l/8f3kQ2Lm").
func holdsToken(link string) bool {
	parsed, err := url.Parse(link)
	if err != nil {
		return false
	}
	parts := strings.FieldsFunc(strings.TrimPrefix(link, "https://"+parsed.Host), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	return slices.ContainsFunc(parts, func(part string) bool { return len(part) >= 6 && mixed.MatchString(part) })
}

// pickSignInLinks returns the links among the candidates that do not end something or, with ending set, those that do, each
// once. ends says that the message is about ending something, whatever the link's own words are.
func pickSignInLinks(candidates []linkCandidate, ends, ending bool) []string {
	return pickLinks(candidates, ends, ending, nil)
}

// pickLinks is pickSignInLinks where the words in also will do as well as those for signing in, nil for none.
func pickLinks(candidates []linkCandidate, ends, ending bool, also *regexp.Regexp) []string {
	var found []string
	for _, candidate := range candidates {
		text := strings.Join(strings.Fields(candidate.text), " ")
		if text == "" || len(text) > 160 {
			continue
		}
		saysSo := undoes.MatchString(text)
		if !signInAction.MatchString(text) && !genericAction.MatchString(text) && !(ending && saysSo) && !(also != nil && also.MatchString(text)) {
			continue
		}
		link, ok := usableSignInLink(candidate.href)
		if !ok || notSignIn.MatchString(text) || notSignIn.MatchString(link) || ending != (ends || saysSo || undoes.MatchString(linkWords(link))) {
			continue
		}
		if !slices.Contains(found, link) {
			found = append(found, link)
		}
		if len(found) == maxLinksToHide {
			break
		}
	}
	return found
}

// linkWords is the path of a link with its words apart, for the words that say what it does: "/account/confirm-deletion".
// Its query holds other addresses and tokens, whose letters say nothing.
func linkWords(link string) string {
	parsed, err := url.Parse(link)
	if err != nil {
		return ""
	}
	return strings.NewReplacer("/", " ", "-", " ", "_", " ", ".", " ").Replace(parsed.Path)
}

func usableSignInLink(raw string) (string, bool) {
	raw = html.UnescapeString(strings.TrimSpace(raw))
	if len(raw) > maxSignInLinkBytes {
		return "", false
	}
	parsed, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" || parsed.User != nil {
		return "", false
	}
	return raw, true
}
