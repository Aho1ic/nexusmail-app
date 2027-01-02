package diagnostics

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// cover stands where something was taken out.
const cover = "•••"

var (
	mailAddress = regexp.MustCompile(`[^\s<>"'(),;:=\[\]]+@[^\s<>"'(),;:=\[\]]+`)
	// What follows the words a secret is written after.
	namedSecret = regexp.MustCompile(`(?i)((?:pass(?:word|wd|phrase)?|secret|token|credential|authorization|api[_-]?key|授权码|密码)["']?\s*[:=]\s*["']?(?:bearer\s+|basic\s+)?)[^\s"',;]+`)
	// A web address keeps its host. What follows names a chat, a webhook or a person.
	webPath = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)(?:[^\s/@"']*@)?([^\s/?#"']+)[^\s"']*`)
	longRun = regexp.MustCompile(`[A-Za-z0-9+/_=.~-]{20,}`)
	digit   = regexp.MustCompile(`[0-9]`)
	letter  = regexp.MustCompile(`[A-Za-z]`)
	hostish = regexp.MustCompile(`^[A-Za-z0-9-]{1,40}(?:\.[A-Za-z0-9-]{1,40})+\.?$`)
)

// hider takes out of a text what must not leave the server: the strings it was given, and whatever looks like a mail
// address, a secret, or a path of somebody's.
type hider struct{ known *regexp.Regexp }

func newHider(private []string) hider {
	var alternatives []string
	slices.SortFunc(private, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, text := range slices.Compact(private) {
		if len([]rune(strings.TrimSpace(text))) >= 3 {
			alternatives = append(alternatives, regexp.QuoteMeta(strings.TrimSpace(text)))
		}
	}
	if len(alternatives) == 0 {
		return hider{}
	}
	return hider{known: regexp.MustCompile(`(?i)` + strings.Join(alternatives, "|"))}
}

func (h hider) hide(text string) string {
	text = strings.Join(strings.Fields(strings.ToValidUTF8(text, "?")), " ")
	text = webPath.ReplaceAllString(text, "$1$2/…")
	text = namedSecret.ReplaceAllString(text, "${1}"+cover)
	text = mailAddress.ReplaceAllString(text, cover)
	if h.known != nil {
		text = h.known.ReplaceAllString(text, cover)
	}
	// A long run of letters and digits is a token or an id of somebody's. Names of machines and of the program's own kinds of
	// failure are long too, and say what is wrong.
	text = longRun.ReplaceAllStringFunc(text, func(run string) string {
		if !digit.MatchString(run) || !letter.MatchString(run) || hostish.MatchString(run) {
			return run
		}
		return cover
	})
	if runes := []rune(text); len(runes) > maxLine {
		text = string(runes[:maxLine]) + "…"
	}
	return text
}
