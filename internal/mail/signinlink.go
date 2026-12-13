package mail

import (
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/net/html"
)

// A sign-in link ("magic link") is a one-time https link that signs the reader in or confirms their address: "Sign in
// to Example", "Verify your email". DetectSignInLink finds one so the app can offer it next to the codes it already
// offers. It is deliberately strict, because offering the wrong link is worse than offering none:
//
//   - the subject must be about signing in or verifying (signInSubject);
//   - the link must be https, and its own text must say so (signInAction), or be a bare "continue" / "click here"
//     button in such a message (genericAction);
//   - unsubscribe, settings, privacy and help links never count;
//   - two different candidate links make the message ambiguous, and none is offered.
const (
	maxSignInLinkBytes = 2048
	maxSignInScanBytes = 512 * 1024
)

var (
	signInSubject = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`sign[\s-]?in`, `log[\s-]?in`, `magic\s*link`, `verify`, `verification`, `confirm`, `activate`, `one[\s-]?time`,
		`登录`, `登入`, `登陆`, `验证`, `驗證`, `确认`, `確認`, `激活`, `啟用`,
		`ログイン`, `サインイン`, `認証`, `로그인`, `인증`, `확인`,
		`anmeld`, `bestätig`, `connexion`, `connecter`, `vérifi`, `confirmez`, `iniciar sesión`, `verifica`,
		`confirma`, `entrar`, `acesso`,
	}, `|`))
	signInAction = regexp.MustCompile(`(?i)` + strings.Join([]string{
		`sign[\s-]?in`, `log[\s-]?in`, `magic\s*link`, `verify`, `confirm`, `activate`,
		`登录`, `登入`, `登陆`, `验证`, `驗證`, `确认`, `確認`, `激活`, `啟用`,
		`ログイン`, `サインイン`, `認証`, `로그인`, `인증`, `확인`,
		`anmelden`, `bestätigen`, `se connecter`, `connexion`, `vérifier`, `confirmer`, `iniciar sesión`,
		`verificar`, `confirmar`, `entrar`,
	}, `|`))
	genericAction = regexp.MustCompile(`(?i)^\s*(` + strings.Join([]string{
		`continue`, `click here`, `open`, `go`, `here`, `get started`,
		`继续`, `繼續`, `点击此处`, `点击这里`, `點擊此處`, `立即前往`,
		`続ける`, `こちら`, `계속`, `여기`, `weiter`, `continuer`, `continuar`, `aquí`, `aqui`,
	}, `|`) + `)\s*[>→»›.!]*\s*$`)
	notSignIn = regexp.MustCompile(`(?i)unsubscribe|opt[\s-]?out|preferences|privacy|terms|help|support|faq|` +
		`退订|退訂|取消订阅|取消訂閱|隐私|隱私|帮助|幫助|配信停止|구독\s*취소|abmelden|désabonner|desuscrib|cancelar`)
	plainURL = regexp.MustCompile(`https://[^\s<>"'）)\]]+`)
)

// DetectSignInLink returns the message's one sign-in link, or "" when it has none or more than one.
func DetectSignInLink(subject, text, htmlBody string) string {
	if !signInSubject.MatchString(subject) {
		return ""
	}
	if strings.TrimSpace(htmlBody) != "" {
		return signInLinkFromHTML(truncateUTF8(htmlBody, maxSignInScanBytes))
	}
	return signInLinkFromText(truncateUTF8(text, maxSignInScanBytes))
}

type linkCandidate struct {
	href, text string
}

func signInLinkFromHTML(body string) string {
	var anchors []linkCandidate
	tokenizer := html.NewTokenizer(strings.NewReader(body))
	var current *linkCandidate
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			return pickSignInLink(anchors)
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

// signInLinkFromText reads a plain-text body: an https URL on a line, or right after a line, that says what it is for.
func signInLinkFromText(text string) string {
	var candidates []linkCandidate
	lines := strings.Split(text, "\n")
	for index, line := range lines {
		for _, match := range plainURL.FindAllString(line, -1) {
			context := strings.Replace(line, match, "", 1)
			if index > 0 {
				context = lines[index-1] + " " + context
			}
			candidates = append(candidates, linkCandidate{href: strings.TrimRight(match, ".,;:!?"), text: context})
		}
	}
	return pickSignInLink(candidates)
}

func pickSignInLink(candidates []linkCandidate) string {
	found := ""
	for _, candidate := range candidates {
		text := strings.Join(strings.Fields(candidate.text), " ")
		if text == "" || len(text) > 160 {
			continue
		}
		if !signInAction.MatchString(text) && !genericAction.MatchString(text) {
			continue
		}
		link, ok := usableSignInLink(candidate.href)
		if !ok || notSignIn.MatchString(text) || notSignIn.MatchString(link) {
			continue
		}
		if found != "" && found != link {
			return "" // two different links: ambiguous
		}
		found = link
	}
	return found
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
