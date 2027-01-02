package mail

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"
)

// Letters with history of several lines, as the programs write them. The words of the history are HISTORY, the person's own are OWN,
// and FOOTER is what a company's server puts at the end. The number is how many letters are quoted.
var foldedBodies = map[string]struct {
	body    string
	letters string
	// footer is whether FOOTER stays in sight.
	footer bool
}{
	"gmail": {`<div dir="ltr">OWN</div><br><div class="gmail_quote gmail_quote_container"><div dir="ltr" class="gmail_attr">On Tue, Dec 1, 2026 at 10:00 AM A &lt;<a href="mailto:a@example.com">a@example.com</a>&gt; HISTORY wrote:<br></div>` +
		`<blockquote class="gmail_quote" style="margin:0px 0px 0px 0.8ex"><div>HISTORY 1</div><div>HISTORY 2</div>` +
		`<div class="gmail_quote"><div class="gmail_attr">On Mon, Nov 30, 2026 at 9:00 AM B &lt;b@example.com&gt; HISTORY wrote:<br></div><blockquote class="gmail_quote">HISTORY 3</blockquote></div>` +
		`</blockquote></div><p>FOOTER</p>`, "2", true},
	"gmail in a language nobody here knows": {`<div>OWN</div><div class="gmail_quote"><div class="gmail_attr">Op di 1 dec 2026 om 10:00 HISTORY schreef A:<br></div>` +
		`<blockquote class="gmail_quote"><div>HISTORY 1</div><div>HISTORY 2</div></blockquote></div>`, "", true},
	"apple mail": {`<html><body>OWN<br><div><br><blockquote type="cite"><div>On Dec 1, 2026, at 10:00, A &lt;a@example.com&gt; HISTORY wrote:</div><br class="Apple-interchange-newline">` +
		`<div><p>HISTORY 1</p><p>HISTORY 2</p></div></blockquote></div>FOOTER</body></html>`, "1", true},
	"thunderbird":                           {`<p>OWN</p><div class="moz-cite-prefix">On 12/1/26 10:00, A HISTORY wrote:<br></div><blockquote type="cite" cite="mid:x@example.com"><p>HISTORY 1</p><p>HISTORY 2</p></blockquote>FOOTER`, "1", true},
	"a program that does not mark its line": {`<p>OWN</p><div><span>On 12/1/26 10:00, <b>A</b> HISTORY wrote:</span></div><blockquote type=cite><p>HISTORY 1</p><p>HISTORY 2</p></blockquote><div>FOOTER</div>`, "1", true},
	"a line that stands in nothing":         {`OWN<br><br>On 12/1/26 10:00, <a href="mailto:a@example.com">a@example.com</a> HISTORY wrote:<br><blockquote type=cite><p>HISTORY 1</p><p>HISTORY 2</p></blockquote>FOOTER`, "1", true},
	"chinese apple mail":                    {`OWN<br><div><blockquote type="cite"><div>2026年12月1日 上午10:00，A &lt;a@example.com&gt; HISTORY 写道：</div><div>HISTORY 1</div><div>HISTORY 2</div></blockquote></div>`, "1", true},
	"netease":                               {`<div>OWN</div><div>FOOTER</div><blockquote id="isReplyContent" style="PADDING-LEFT:1ex"><div>---- HISTORY 回复的原邮件 ----</div><table><tr><td>发件人</td><td>A HISTORY</td></tr><tr><td>日期</td><td>HISTORY</td></tr></table><div>HISTORY 1</div></blockquote>`, "1", true},
	"outlook on the web": {`<div>OWN</div><div id="appendonsend"></div><hr style="display:inline-block;width:98%"><div id="divRplyFwdMsg" dir="ltr"><font><b>From:</b> A HISTORY &lt;a@example.com&gt;<br><b>Sent:</b> Tuesday, December 1, 2026 HISTORY<br><b>To:</b> B<br><b>Subject:</b> x</font><div>&nbsp;</div></div>` +
		`<div>HISTORY 1<div><b>From:</b> B HISTORY<br><b>Sent:</b> Monday, November 30, 2026 HISTORY<br><b>To:</b> A<br><b>Cc:</b> C<br><b>Subject:</b> x</div><p>HISTORY 2</p></div><p>FOOTER</p>`, "2", false},
	"outlook, in a frame of its own": {`<div class="a"><div>OWN</div><div><div id="divRplyFwdMsg"><b>发件人:</b> A HISTORY<br><b>发送时间:</b> 2026年12月1日 HISTORY<br><b>收件人:</b> B<br><b>主题:</b> x</div></div><p>HISTORY 1</p></div><p>FOOTER</p>`, "1", true},
	"yahoo":                          {`<div>OWN</div><div id="yahoo_quoted_1234567" class="yahoo_quoted"><div>On Tuesday, December 1, 2026, A HISTORY wrote:</div><div>HISTORY 1</div><div>HISTORY 2</div></div><div>FOOTER</div>`, "1", true},
	"proton":                         {`<div>OWN</div><div class="protonmail_quote">-------- Original Message --------<br>On Tuesday, December 1st, A &lt;a@example.com&gt; HISTORY wrote:<br><blockquote class="protonmail_quote">HISTORY 1<br>HISTORY 2</blockquote></div><div>FOOTER</div>`, "1", true},
	"qq":                             {`<div>OWN</div><div><br></div><div style="font-size:12px;padding:2px 0">------------------&nbsp;原始邮件&nbsp;------------------</div><div style="font-size:12px;background:#efefef"><div><b>发件人:</b>&nbsp;"A HISTORY"&lt;a@example.com&gt;;</div><div><b>发送时间:</b>&nbsp;2026年12月1日 HISTORY</div></div><div><br></div>HISTORY 1<p>FOOTER</p>`, "1", false},
	"qq, all of it in one":           {`<div>OWN</div><div style="font-size:12px"><div>------------------&nbsp;原始邮件&nbsp;------------------</div><div><b>发件人:</b>&nbsp;"A HISTORY"&lt;a@example.com&gt;;</div></div><div>HISTORY 135790</div>`, "1", true},
	"text that became a page":        {`<p><font size="2">OWN<br><br>-----Original Message-----<br>From: A HISTORY<br>Sent: HISTORY<br><br>HISTORY 1<br></font></p>`, "1", true},
	"answered below the quote":       {`<div class="moz-cite-prefix">On 12/1/26 10:00, A HISTORY wrote:<br></div><blockquote type="cite"><p>HISTORY 1</p><p>HISTORY 2</p></blockquote><p>OWN</p>`, "1", true},
	"two quotes and nothing between": {`<div>OWN</div><blockquote type="cite"><p>HISTORY 1</p><p>HISTORY 2</p></blockquote><div><br></div><img src="https://a.example/o.gif" width="1" height="1"><blockquote type="cite"><p>HISTORY 3</p></blockquote><p>OWN</p>`, "", true},
	"in a cell":                      {`<table><tr><td>OWN</td></tr><tr><td><blockquote type="cite"><p>HISTORY 1</p><p>HISTORY 2</p><p>HISTORY 3</p></blockquote></td></tr><tr><td>FOOTER</td></tr></table>`, "", true},
	"elements without their ends":    {`<div>OWN<p>OWN<blockquote type=cite><p>HISTORY 1<p>HISTORY 2<ul><li>HISTORY 3<li>HISTORY 4</ul></blockquote><p>OWN`, "", true},
	"bold that goes too far":         {`<div>OWN</div><blockquote type="cite"><b><div>HISTORY 1</b></div><div>HISTORY 2</div><div>HISTORY 3</div></blockquote><div>OWN</div>`, "", true},
}

// folded reads a page as a browser does, and gives what stands in the one fold and outside it.
func folded(t *testing.T, name, page string) (inside, outside string) {
	t.Helper()
	root, err := html.Parse(strings.NewReader(page))
	if err != nil {
		t.Fatal(err)
	}
	folds := 0
	var walk func(node *html.Node, in *string)
	walk = func(node *html.Node, in *string) {
		if node.Type == html.TextNode {
			*in += node.Data + "\n"
		}
		if node.Data == "details" {
			folds++
			first := node.FirstChild
			if first == nil || first.Data != "summary" || first.FirstChild != nil {
				t.Errorf("%s: the fold has no empty title: %q", name, page)
			}
			in = &inside
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child, in)
		}
	}
	walk(root, &outside)
	if folds != 1 {
		t.Errorf("%s: %d folds in %q", name, folds, page)
	}
	return inside, outside
}

func TestHistoryIsFoldedAndNothingElse(t *testing.T) {
	for name, one := range foldedBodies {
		cleaned := DropTrackers(sanitizeHTML(one.body))
		page := FoldEarlier(cleaned, "Re: x")
		if page == cleaned {
			t.Errorf("%s: not folded: %q", name, cleaned)
			continue
		}
		inside, outside := folded(t, name, page)
		if strings.Contains(inside, "OWN") || !strings.Contains(outside, "OWN") || strings.Contains(outside, "HISTORY") || !strings.Contains(inside, "HISTORY") {
			t.Errorf("%s: %q in the fold, %q outside", name, inside, outside)
		}
		if strings.Contains(one.body, "FOOTER") && strings.Contains(outside, "FOOTER") != one.footer {
			t.Errorf("%s: the footer: %q", name, outside)
		}
		head := `<details data-nexusmail-earlier="` + one.letters + `"><summary></summary>`
		if strings.Count(page, head) != 1 {
			t.Errorf("%s: want %q in %q", name, head, page)
		}
		// Something is put in, and nothing written anew.
		if strings.Replace(strings.Replace(page, head, "", 1), "</details>", "", 1) != cleaned {
			t.Errorf("%s: the page itself changed: %q", name, page)
		}
		// Without a line that says who wrote when it is the subject that says it is a letter.
		if again := FoldEarlier(cleaned, "x"); again != page && one.letters != "" || again != cleaned && one.letters == "" {
			t.Errorf("%s: with another subject: %q", name, again)
		}
	}
}

func TestAPageStaysAsItIsWhenInDoubt(t *testing.T) {
	long := `<p>HISTORY 1</p><p>HISTORY 2</p><p>HISTORY 3</p>`
	quote := `<blockquote type="cite">` + long + `</blockquote>`
	outlook := `<div id="divRplyFwdMsg"><b>From:</b> A &lt;a@example.com&gt;<br><b>Sent:</b> Monday, November 30, 2026</div>` + long
	for name, history := range map[string]string{"a quote": quote, "Outlook": outlook} {
		if cleaned := sanitizeHTML(`<p>OWN</p>` + history); FoldEarlier(cleaned, "Re: x") == cleaned {
			t.Errorf("%s is not folded, and nothing below shows anything", name)
		}
	}
	for name, body := range map[string]string{
		"an answer between the quotes":      `<p>OWN</p>` + quote + `<p>OWN</p>` + quote,
		"a picture between them":            `<p>OWN</p>` + quote + `<img src="https://a.example/b.png">` + quote,
		"nothing but a quote":               `<p>&nbsp;</p>` + quote + `<br>`,
		"only hidden words beside it":       `<div style="display:none">OWN</div>` + quote,
		"a short quote":                     `<p>OWN</p><div class="moz-cite-prefix">On 12/1/26, A wrote:</div><blockquote type="cite">HISTORY</blockquote>`,
		"a newsletter's pull quote":         `<p>OWN</p><blockquote>` + long + `</blockquote><p>OWN</p>`,
		"no quote":                          `<p>OWN</p>` + long,
		"what it says itself, below":        `<p>各位好，我的意见见下文。</p>` + outlook,
		"in red":                            `<p>OWN, see my comments in red.</p>` + outlook,
		"red letters":                       `<p>修改的地方已标红</p>` + quote,
		"said after the quote":              quote + `<p>Answers inline.</p>`,
		"a table nobody closed":             `<p>OWN</p><blockquote type="cite"><table><tr><td>` + long + `</blockquote><p>OWN</p>`,
		"a paragraph that ends":             `<p>OWN<br>-----Original Message-----<br>From: A<br>Sent: Monday<br></p>` + long,
		"only its header in an element":     `<div>OWN<br>-----Original Message-----<br>From: A<br>Sent: Monday<br>To: B</div><div>HISTORY</div>`,
		"a link round it all":               `<a href="https://a.example/">OWN` + quote + `</a>`,
		"bold that ends in the quote":       `<b>OWN<blockquote type="cite"><p>HISTORY 1</b></p><p>HISTORY 2</p><p>HISTORY 3</p></blockquote>`,
		"a passage it is about":             `<p>The clause says:</p>` + quote,
		"in Chinese":                        `<p>您的工单有新回复：</p>` + quote,
		"a header nobody here can read":     `<p>OWN</p><div id="divRplyFwdMsg"><b>Van:</b> A &lt;a@example.com&gt;<br><b>Verzonden:</b> maandag 30 november 2026<br><b>Onderwerp:</b> x</div>` + long,
		"OWN words behind Outlook's mark":   `<p>OWN</p><div id="appendonsend"></div><p>OWN</p>` + outlook,
		"answers in red":                    `<p>OWN</p>` + outlook + `<p><span style="color:red">Yes</span></p>`,
		"in red in 163's quote":             `<div>OWN</div><blockquote id="isReplyContent"><div>---- 回复的原邮件 ----</div>` + long + `<div style="color:rgb(255, 0, 0)">Yes</div></blockquote>`,
		"in Outlook's dark red":             `<p>OWN</p>` + outlook + `<p style="color:#C00000">Yes</p>`,
		"in an old element":                 `<p>OWN</p>` + outlook + `<font color="#ff0000">Yes</font>`,
		"marked yellow":                     `<p>OWN</p>` + outlook + `<p><span style="background:yellow">Yes</span></p>`,
		"the words of a rule in a letter":   `<p>OWN</p><p>The original message said more.</p>` + long,
		"the words of a rule in a sentence": `<p>- see the original message about this, which goes on for a while<b> and on</b></p>`,
	} {
		cleaned := sanitizeHTML(body)
		if page := FoldEarlier(cleaned, "Re: x"); page != cleaned {
			t.Errorf("%s: %q", name, page)
		}
	}
	// A passage may be pasted as a quotation into a letter that answers nothing.
	if cleaned := sanitizeHTML(`<p>OWN</p>` + quote); FoldEarlier(cleaned, "Contract") != cleaned {
		t.Error("a passage in a first letter is folded")
	}
	for _, subject := range []string{"Fwd: x", "转发：x", "[EXT] FW: x"} {
		if cleaned := sanitizeHTML(`<p>OWN</p>` + outlook); FoldEarlier(cleaned, subject) != cleaned {
			t.Errorf("mail passed on as %q is folded", subject)
		}
	}
	for name, body := range forwardBodies {
		if cleaned := sanitizeHTML(body); FoldEarlier(cleaned, "") != cleaned {
			t.Errorf("forwarded, %s: folded", name)
		}
	}
}

// What was red or marked in an older letter says nothing of this one, and neither do links, empty elements, tables and the blue of Outlook.
func TestColoursOfTheHistoryDoNotKeepItOpen(t *testing.T) {
	head := func(day int) string {
		return fmt.Sprintf(`<div><b>From:</b> A &lt;a@example.com&gt;<br><b>Sent:</b> December %d, 2026<br><b>Subject:</b> x</div>`, day)
	}
	page := FoldEarlier(sanitizeHTML(`<p>OWN</p><div id="divRplyFwdMsg">`+head(2)+`</div><p style="color:#1F497D">HISTORY</p><p><a href="https://a.example/" style="color:red">HISTORY</a></p>`+
		`<p><span style="color:red"></span><span style="background:white;color:#333">HISTORY</span></p><table><tr><td style="background:#ffeb3b">HISTORY</td></tr></table>`+
		head(1)+`<p style="color:red">HISTORY</p><span style="background:yellow">HISTORY</span>`), "Re: x")
	if inside, _ := folded(t, "colours", page); strings.Count(inside, "HISTORY") != 6 || !strings.Contains(page, earlierAttribute+`="2"`) {
		t.Errorf("%q", page)
	}
}

// answeredBelow are the ways of saying that the answers stand in the quote. ReaderDocumentTests has the same.
var answeredBelow = []string{
	"Please see my responses below", "See my notes below", "My thoughts below", "Comments below.", "Responses in purple", "Answers highlighted in yellow",
	"I have answered in your mail", "Answers in the text.", "Replied inline.", "My changes are marked", "I put it in between.",
	"逐条回复如下：", "回复如下，请查收。", "请看下面我的回复。", "答复见原文。", "已在原文中批注。", "黄色部分是我的意见。", "请看以下邮件里我的批注。", "在邮件里回复了。", "詳見下文", "已標紅",
	"下記の通りです。", "赤字で回答しました。", "아래에 답변드렸습니다.", "Antworten siehe unten", "Meine Antworten in Rot.", "Voir mes réponses ci-dessous", "Réponses en bleu",
	"Mis respuestas abajo", "Respondí en rojo", "Respostas abaixo", "Risposte in rosso",
}

func TestALetterThatPointsIntoTheQuoteStaysAsItIs(t *testing.T) {
	history := `<p>One</p><p>Two</p><p>Three</p>`
	outlook := `<div id="divRplyFwdMsg"><b>From:</b> A &lt;a@example.com&gt;<br><b>Sent:</b> Monday, November 30, 2026</div>` + history
	quote := `<div class="moz-cite-prefix">On 12/1/26 10:00, A wrote:</div><blockquote type="cite">` + history + `</blockquote>`
	for _, words := range answeredBelow {
		for _, page := range []string{`<p>Hi,</p><p>` + words + `</p>` + outlook, `<div>` + words + `<br>Thanks</div>` + quote, quote + `<p>` + words + `</p>`} {
			if cleaned := sanitizeHTML(page); FoldEarlier(cleaned, "Re: x") != cleaned {
				t.Errorf("%q is folded in %q", words, page)
			}
		}
	}
	// What letters and their footers say every day.
	for _, words := range []string{
		"Monday works for me.", "Please reply within two days.", "It is intended only for the person named above. Any views in this message are those of the author.",
		"周一可以，谢谢。", "以上，谢谢。", "附件是上次说的那份，请看一下。", "Danke, passt so.", "Merci, c'est noté.", "Gracias, de acuerdo.", "Obrigado, combinado.", "承知しました。",
	} {
		for _, history := range []string{outlook, quote} {
			if cleaned := sanitizeHTML(`<p>` + words + `</p>` + history); FoldEarlier(cleaned, "Re: x") == cleaned {
				t.Errorf("%q is not folded above %q", words, history)
			}
		}
	}
}

// The line above a quote is taken along only as a whole.
func TestWordsBesideTheLineAboveAQuoteStay(t *testing.T) {
	cleaned := sanitizeHTML(`<div>OWN</div><div>OWN too <div>On 12/1/26 10:00, A wrote:</div></div><blockquote type="cite"><p>HISTORY 1</p><p>HISTORY 2</p><p>HISTORY 3</p></blockquote>`)
	inside, outside := folded(t, "a line in the letter", FoldEarlier(cleaned, "Re: x"))
	if strings.Contains(inside, "OWN") || strings.Count(outside, "OWN") != 2 {
		t.Errorf("%q in the fold, %q outside", inside, outside)
	}
}

func TestEveryLetterIsCountedOnce(t *testing.T) {
	line := func(day int) string {
		return fmt.Sprintf("On Dec %d, 2026, at 10:00, A &lt;a@example.com&gt; wrote:", day)
	}
	nested := ""
	for day := 1; day <= 6; day++ {
		nested = `<div class="gmail_quote"><div class="gmail_attr">` + line(day) + `</div><blockquote class="gmail_quote"><p>HISTORY</p>` + nested + `</blockquote></div>`
	}
	header := func(day int) string {
		return fmt.Sprintf(`<div id="divRplyFwdMsg"><b>From:</b> A<br><b>Date:</b> December %d, 2026<br><b>Subject:</b> x</div><p>HISTORY</p>`, day)
	}
	const dutch = `<div><b>Van:</b> A &lt;a@example.com&gt;<br><b>Verzonden:</b> dinsdag 1 december 2026 10:00<br><b>Aan:</b> B<br><b>Onderwerp:</b> x</div><p>HISTORY</p>`
	const trip = `<p>From: Shanghai<br>To: Paris<br>Date: 30 December%s</p>`
	const finnish = `<div class="gmail_quote"><div class="gmail_attr">A kirjoitti:</div><blockquote class="gmail_quote"><p>HISTORY</p><p>HISTORY</p>%s</blockquote></div>`
	for name, one := range map[string]struct{ want, body string }{
		"Gmail, one in the other":             {"6", nested},
		"Outlook, one below the other":        {"4", header(1) + header(2) + header(3) + header(4)},
		"a signature":                         {"1", header(1) + `<p>Ann<br>Tel: 021 5555 0100<br>Mobile: 139 0000 0000<br>E-mail: a@example.com<br>Address: Shanghai</p>`},
		"an itinerary":                        {"1", header(1) + fmt.Sprintf(trip, "") + fmt.Sprintf(trip, "")},
		"an itinerary with a year":            {"", header(1) + fmt.Sprintf(trip, " 2026")},
		"a header in between nobody can read": {"", header(1) + dutch + header(2)},
		"one at the end":                      {"", header(1) + dutch},
		"a line nobody can read":              {"", `<div class="gmail_quote"><div class="gmail_attr">` + line(1) + `</div><blockquote class="gmail_quote"><p>HISTORY</p>` + fmt.Sprintf(finnish, "") + `</blockquote></div>`},
		"such a line round Outlook's header":  {"", fmt.Sprintf(finnish, header(1))},
		"such a line in Yahoo's":              {"", `<div class="yahoo_quoted"><div>A kirjoitti:</div><p>HISTORY</p>` + header(1) + `</div>`},
		"and round two":                       {"", `<div class="gmail_quote"><div class="gmail_attr">` + line(1) + `</div><blockquote class="gmail_quote"><p>HISTORY</p>` + fmt.Sprintf(finnish, header(1)+header(2)) + `</blockquote></div>`},
		"a quote somebody answered inside":    {"2", `<div class="gmail_quote"><div class="gmail_attr">` + line(1) + `</div><blockquote class="gmail_quote"><div class="gmail_attr">` + line(2) + `</div><blockquote class="gmail_quote">HISTORY</blockquote><p>HISTORY</p><blockquote class="gmail_quote">HISTORY</blockquote></blockquote></div>`},
	} {
		if page := FoldEarlier(sanitizeHTML(`<p>OWN</p>`+one.body), "Re: x"); !strings.Contains(page, earlierAttribute+`="`+one.want+`"`) {
			t.Errorf("%s: want %q in %q", name, one.want, page)
		}
	}
}

func TestASenderCannotWriteTheFold(t *testing.T) {
	if cleaned := sanitizeHTML(`<details data-nexusmail-earlier="99"><summary>x</summary>words</details>`); strings.Contains(cleaned, earlierAttribute) {
		t.Errorf("%q", cleaned)
	}
}

// What reads a page for its words sees no difference: codes, what the writer wrote, the text for a search.
func TestAFoldChangesNothingForWhoReadsTheWords(t *testing.T) {
	for name, one := range foldedBodies {
		cleaned := sanitizeHTML(strings.Replace(one.body, "HISTORY 1", "Your verification code is 135790", 1))
		page := FoldEarlier(cleaned, "Re: x")
		lines := func(text string) []string {
			return slices.DeleteFunc(strings.Split(text, "\n"), func(line string) bool { return strings.TrimSpace(line) == "" })
		}
		if !slices.Equal(lines(htmlToText(page)), lines(htmlToText(cleaned))) || !slices.Equal(lines(ownText(page)), lines(ownText(cleaned))) {
			t.Errorf("%s: other words in %q", name, page)
		}
		before, _ := DetectOTP("Re: x", "", cleaned)
		if after, _ := DetectOTP("Re: x", "", page); after != before {
			t.Errorf("%s: code %q, was %q", name, after, before)
		}
	}
}

// The letters of the reader's corpus quote nothing, and stand as they are.
func TestLettersWithoutHistoryAreNotFolded(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("..", "..", "tests", "fixtures", "mail", "native-reader", "*.eml"))
	if len(files) == 0 {
		t.Fatal("no letters to look at")
	}
	for _, file := range files {
		raw, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := Parse(raw)
		_ = raw.Close()
		if err != nil || parsed.HTML == "" {
			continue
		}
		if page := FoldEarlier(parsed.HTML, parsed.Subject); page != parsed.HTML {
			t.Errorf("%s is folded", filepath.Base(file))
		}
	}
}

func TestFoldEarlierIsLinear(t *testing.T) {
	// As the cleaner leaves them, which takes longer than this on its own.
	const mark = ` data-nexusmail-quote="reply"`
	quote := `<blockquote` + mark + `><p>HISTORY</p></blockquote>`
	for name, body := range map[string]string{
		"quotes beside each other":   strings.Repeat(quote, 100_000),
		"quotes in each other":       strings.Repeat(`<div><div`+mark+`>On 12/1/26, A wrote:</div><blockquote`+mark+`>`, 100_000),
		"lines above quotes":         strings.Repeat(`<div>On 12/1/26, A wrote:</div>`+quote, 50_000),
		"rules":                      strings.Repeat(`<div>-----Original Message-----</div><p>HISTORY</p>`, 100_000),
		"one line of many pieces":    quote + strings.Repeat(`<b>HISTORY</b>`, 100_000),
		"headers":                    strings.Repeat(`<div>From: A</div>`, 100_000) + `<div>-----Original Message-----</div><p>x</p><p>x</p>`,
		"headers in a quote":         `<div>-----Original Message-----</div>` + strings.Repeat(`<div>From: A</div>`, 100_000),
		"words that nearly point":    strings.Repeat(`<p>answer comment</p>`, 4_000) + `<div>-----Original Message-----</div><p>x</p><p>x</p>`,
		"nested in nothing":          strings.Repeat(`<div>`, 100_000) + quote,
		"end tags that end nothing":  quote + strings.Repeat(`<b><div></b>`, 50_000),
		"empty lines before a quote": strings.Repeat(`<br>`, 200_000) + strings.Repeat(quote, 1000),
	} {
		cleaned := "<p>OWN</p>" + body
		// The best of three: a computer busy with something else is slow once, what grows with the square is slow each time.
		best := time.Duration(math.MaxInt64)
		for try := 0; try < 3 && best >= tooSlow; try++ {
			start := time.Now()
			FoldEarlier(cleaned, "Re: x")
			best = min(best, time.Since(start))
		}
		if best >= tooSlow {
			t.Errorf("%s: took %v for %d bytes", name, best, len(cleaned))
		}
	}
}
