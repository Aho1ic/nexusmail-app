//go:build sqlite_fts5

package sqlite

import (
	"context"
	"strings"
	"testing"

	"nexusmail/internal/ports"
)

// ftsPrefix is the one function that turns a user-supplied search string into an
// FTS5 expression, so it is the boundary where a hostile query would either inject
// syntax or crash the query planner. Both are prevented the same way: everything is
// wrapped as a single quoted phrase, with any embedded quote doubled. These cases
// pin that, because the quoting is easy to mistake for redundant and dropping it
// turns every punctuation character in a search box into a query error.
func TestFTSPrefixQuotesEverything(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		input string
		want  string
	}{
		{"bare word gets the prefix wildcard", "nexus", `"nexus"*`},
		{"surrounding space is trimmed", "  nexus  ", `"nexus"*`},
		{"multiple words stay one phrase", "nexus mail", `"nexus mail"*`},
		{"empty input is an empty phrase", "", `""`},
		{"whitespace-only input is an empty phrase", "   ", `""`},
		// The wildcard is withheld once the value carries something FTS5 would read
		// as syntax, because "foo("* is not a valid expression even quoted.
		{"a quote is doubled, not escaped", `say "hi"`, `"say ""hi"""`},
		{"an unbalanced quote is still closed", `unbalanced"`, `"unbalanced"""`},
		{"a bare paren does not become a group", "foo(bar", `"foo(bar"`},
		{"a colon does not become a column filter", "subject:urgent", `"subject:urgent"`},
		{"an asterisk is not a second wildcard", "nexus*", `"nexus*"`},
		{"AND is a literal, not an operator", "foo AND bar", `"foo AND bar"`},
		{"OR is a literal, not an operator", "foo OR bar", `"foo OR bar"`},
		{"NOT is a literal, not an operator", "foo NOT bar", `"foo NOT bar"`},
		// Lowercase operators were never FTS5 syntax, so they keep the wildcard.
		{"lowercase and is an ordinary word", "foo and bar", `"foo and bar"*`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := ftsPrefix(testCase.input); got != testCase.want {
				t.Errorf("ftsPrefix(%q) = %q, want %q", testCase.input, got, testCase.want)
			}
		})
	}
}

// escapeLike guards the short-query path, which uses LIKE instead of the FTS index.
// Without the escaping a user searching for "50%" matches every message, and one
// searching for "a_b" matches "axb" — the wildcards belong to LIKE, not to the user.
func TestEscapeLikeNeutralisesWildcards(t *testing.T) {
	for _, testCase := range []struct {
		input string
		want  string
	}{
		{"plain", "plain"},
		{"50%", `50\%`},
		{"a_b", `a\_b`},
		// The backslash has to be doubled first, or escaping the wildcards would
		// itself produce an escape sequence the user did not type.
		{`back\slash`, `back\\slash`},
		{`\%`, `\\\%`},
		{"%_%", `\%\_\%`},
	} {
		if got := escapeLike(testCase.input); got != testCase.want {
			t.Errorf("escapeLike(%q) = %q, want %q", testCase.input, got, testCase.want)
		}
	}
}

// TestSearchSurvivesHostileQueries runs the strings through the real query, because
// ftsPrefix returning a well-formed expression is only half the claim: the other
// half is that SQLite accepts it. An FTS5 syntax error surfaces as a failed query,
// which the transport layer reports as a 500 — a search box that 500s on an
// apostrophe is the failure this protects against.
func TestSearchSurvivesHostileQueries(t *testing.T) {
	store := openTestStore(t)
	account, mailbox := seedAccountMailbox(t, store)
	ctx := context.Background()

	seedMessage(t, store, account.ID, mailbox.ID, 1, "Quarterly report", "incoming", false, 1700000000)
	seedMessage(t, store, account.ID, mailbox.ID, 2, `He said "hello" loudly`, "incoming", false, 1700000100)

	for _, query := range []string{
		`"`, `""`, `"""`, `(`, `)`, `()`, `*`, `**`, `:`, `^`, `-`, `+`,
		"AND", "OR", "NOT", "NEAR", " AND ", "foo AND", "AND bar",
		"NEAR(foo bar)", "subject:urgent", "col:*", `"unclosed`,
		"a'b", "a\\b", "50%", "a_b", "%_%", `\`, `\\`,
		"报告", "报", "  ", "\t\n",
		strings.Repeat("a", 300), strings.Repeat(`"`, 40), strings.Repeat("a ", 200),
	} {
		// Both branches matter: the FTS path and, for queries under three runes, the
		// LIKE path. The rune count decides which one runs, so the short strings here
		// are not redundant with the long ones. UnreadTotal rides along on the page
		// and runs its own predicate, so this covers that query too.
		if _, err := store.ListMessages(ctx, ports.MessageFilter{AccountID: &account.ID, Query: query, Limit: 10}); err != nil {
			t.Errorf("ListMessages with query %q failed: %v", query, err)
		}
	}
}

// The words of a search may stand in different fields, as they may on the phone. A phrase in quotes stays one.
func TestSearchFindsEachWordWhereverItStands(t *testing.T) {
	store := openTestStore(t)
	account, mailbox := seedAccountMailbox(t, store)
	ctx := context.Background()
	for uid, one := range []struct{ sender, subject string }{
		{"张三 <zhang@example.com>", "十二月的发票"},
		{"张三 <zhang@example.com>", "周末聚餐"},
		{"李四 <li@example.com>", "发票抬头"},
		{"Ann Lee <ann@example.com>", "Quarterly report for the board"},
	} {
		seedMessage(t, store, account.ID, mailbox.ID, uint32(uid+1), one.subject, "incoming", false, 1700000000+int64(uid))
		if err := store.db.Exec("UPDATE messages SET sender = ? WHERE subject = ?", one.sender, one.subject).Error; err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]string{
		"张三 发票":                    "十二月的发票",
		"发票　张三":                    "十二月的发票",
		"发票":                       "发票抬头|十二月的发票",
		"ann report":               "Quarterly report for the board",
		"board quarter":            "Quarterly report for the board",
		`"quarterly report" ann`:   "Quarterly report for the board",
		`"report quarterly"`:       "",
		"report 张三":                "",
		"quarterly report of year": "",
	} {
		page, err := store.ListMessages(ctx, ports.MessageFilter{AccountID: &account.ID, Query: query, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		var subjects []string
		for _, item := range page.Items {
			subjects = append(subjects, item.Subject)
		}
		if got := strings.Join(subjects, "|"); got != want || page.UnreadTotal != len(subjects) {
			t.Errorf("%q found %q (%d unread), want %q", query, got, page.UnreadTotal, want)
		}
	}
}

// The name of a file is often all somebody remembers of a message. It is found like a word of the text, and beside one.
func TestSearchFindsTheNamesOfAttachedFiles(t *testing.T) {
	store := openTestStore(t)
	account, mailbox := seedAccountMailbox(t, store)
	ctx := context.Background()
	for uid, one := range []struct{ subject, filename, contentType, disposition string }{
		{"合同请查收", "2027年房屋租赁合同_终稿.pdf", "application/pdf", "attachment"},
		{"Numbers", "Budget_Q3-final.xlsx", "application/octet-stream", "attachment"},
		// Apple Mail shows a document in the text and calls it inline.
		{"From a Mac", "itinerary.pdf", "application/pdf", "inline"},
		{"Newsletter", "image001.png", "image/png", "inline"},
		{"A photo", "image002.png", "image/png", "attachment"},
		{"Nothing attached", "", "", ""},
		{"The budget, once more", "", "", ""},
	} {
		id := seedMessage(t, store, account.ID, mailbox.ID, uint32(uid+1), one.subject, "incoming", false, 1700000000+int64(uid))
		if one.filename == "" {
			continue
		}
		if err := store.db.Exec("UPDATE messages SET has_attachments = 1 WHERE id = ?", id).Error; err != nil {
			t.Fatal(err)
		}
		if err := store.db.Exec("INSERT INTO attachments (message_id, part_id, filename, content_type, disposition, created_at, updated_at) VALUES (?, '2', ?, ?, ?, 1, 1)",
			id, one.filename, one.contentType, one.disposition).Error; err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]string{
		"租赁合同":           "合同请查收",
		"终稿":             "合同请查收",
		"q3":             "Numbers",
		"budget":         "The budget, once more|Numbers",
		"final.xlsx":     "Numbers",
		"numbers budget": "Numbers",
		"查收 租赁":          "合同请查收",
		"合同 xlsx":        "",
		"itinerary":      "From a Mac",
		"image":          "A photo",
		"image001":       "",
		"2027年房屋租赁合同_终稿": "合同请查收",
		// The characters a file name is full of are the person's text, not patterns.
		"Budget%final": "",
		"Budget_Q3-":   "Numbers",
		`"final.xlsx"`: "Numbers",
	} {
		page, err := store.ListMessages(ctx, ports.MessageFilter{AccountID: &account.ID, Query: query, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		var subjects []string
		for _, item := range page.Items {
			subjects = append(subjects, item.Subject)
		}
		if got := strings.Join(subjects, "|"); got != want || page.UnreadTotal != len(subjects) {
			t.Errorf("%q found %q (%d unread), want %q", query, got, page.UnreadTotal, want)
		}
	}
	// Marking what was found as read means the same mail.
	ids, err := store.UnreadMessageIDs(ctx, ports.MessageFilter{AccountID: &account.ID, Query: "budget"}, 10)
	if err != nil || len(ids) != 2 {
		t.Errorf("mark read reaches %v (%v), want the two that are shown", ids, err)
	}
}

// TestSearchMatchesWhatItQuotes is the positive half. The tests above establish that
// nothing crashes, which a function returning a constant would also satisfy; these
// establish that the quoting still finds mail. The apostrophe and quote cases are the
// point: they are ordinary in real subjects and each one is a character that would
// break an unparameterised query.
func TestSearchMatchesWhatItQuotes(t *testing.T) {
	store := openTestStore(t)
	account, mailbox := seedAccountMailbox(t, store)
	ctx := context.Background()

	seedMessage(t, store, account.ID, mailbox.ID, 1, "Quarterly report", "incoming", false, 1700000000)
	seedMessage(t, store, account.ID, mailbox.ID, 2, `He said "hello" loudly`, "incoming", false, 1700000100)
	seedMessage(t, store, account.ID, mailbox.ID, 3, "Bob's invoice", "incoming", false, 1700000200)
	seedMessage(t, store, account.ID, mailbox.ID, 4, "季度报告已发布", "incoming", false, 1700000300)

	for _, testCase := range []struct {
		query string
		want  string
	}{
		{"Quarter", "Quarterly report"},   // prefix, via the FTS wildcard
		{"Quarterly", "Quarterly report"}, // whole token
		{`"hello"`, `He said "hello" loudly`},
		{"hello", `He said "hello" loudly`},
		{"Bob's", "Bob's invoice"},
		{"invoice", "Bob's invoice"},
		{"报告", "季度报告已发布"}, // two runes, so this exercises the LIKE branch
	} {
		page, err := store.ListMessages(ctx, ports.MessageFilter{AccountID: &account.ID, Query: testCase.query, Limit: 10})
		if err != nil {
			t.Errorf("ListMessages with query %q failed: %v", testCase.query, err)
			continue
		}
		var found bool
		for _, item := range page.Items {
			if item.Subject == testCase.want {
				found = true
			}
		}
		if !found {
			subjects := make([]string, 0, len(page.Items))
			for _, item := range page.Items {
				subjects = append(subjects, item.Subject)
			}
			t.Errorf("query %q did not find %q, got %v", testCase.query, testCase.want, subjects)
		}
	}

	// A query that matches nothing must come back empty rather than matching
	// everything, which is what a dropped predicate would do.
	page, err := store.ListMessages(ctx, ports.MessageFilter{AccountID: &account.ID, Query: "zzzznotpresent", Limit: 10})
	if err != nil {
		t.Fatalf("ListMessages with an unmatched query failed: %v", err)
	}
	if len(page.Items) != 0 {
		t.Errorf("an unmatched query returned %d messages, want 0", len(page.Items))
	}
}

// TestSearchFindsCJKSubstrings covers text written without spaces. unicode61 makes
// one token of a whole run of Chinese characters, so the FTS branch — taken from
// three runes up — matched a CJK query only when it was the run's leading prefix:
// "季度报" found "季度报告已发布", "报告已" and "已发布" found nothing, and neither
// did "验证码" inside "您的验证码是123456". Three characters is the usual length of a
// Chinese search term, so this was most CJK searches.
//
// The page is held at one row so the substring branch is also walked through the
// keyset cursor, and the unread total rides on every page.
func TestSearchFindsCJKSubstrings(t *testing.T) {
	store := openTestStore(t)
	account, mailbox := seedAccountMailbox(t, store)
	ctx := context.Background()
	seedMessage(t, store, account.ID, mailbox.ID, 1, "季度报告已发布", "incoming", false, 1700000000)
	seedMessage(t, store, account.ID, mailbox.ID, 2, "您的验证码是123456", "incoming", false, 1700000100)
	seedMessage(t, store, account.ID, mailbox.ID, 3, "年度报告已发布", "incoming", false, 1700000200)
	seedMessage(t, store, account.ID, mailbox.ID, 4, "50%报告已_发布", "incoming", true, 1700000300)

	for _, testCase := range []struct {
		query string
		want  []string
	}{
		{"季度报", []string{"季度报告已发布"}},
		{"报告已发布", []string{"年度报告已发布", "季度报告已发布"}},
		{"已发布", []string{"年度报告已发布", "季度报告已发布"}},
		{"验证码", []string{"您的验证码是123456"}},
		{"验证码是123", []string{"您的验证码是123456"}},
		// LIKE wildcards in a CJK query are the user's text, not patterns.
		{"%报告已", []string{"50%报告已_发布"}},
		{"报告已_", []string{"50%报告已_发布"}},
	} {
		var got []string
		filter := ports.MessageFilter{AccountID: &account.ID, Query: testCase.query, Limit: 1}
		unread := -1
		for page := 0; page < 10; page++ {
			result, err := store.ListMessages(ctx, filter)
			if err != nil {
				t.Fatalf("query %q: %v", testCase.query, err)
			}
			if unread == -1 {
				unread = result.UnreadTotal
			}
			for _, item := range result.Items {
				got = append(got, item.Subject)
			}
			if result.NextCursor == "" {
				break
			}
			filter.Cursor = result.NextCursor
		}
		if strings.Join(got, "|") != strings.Join(testCase.want, "|") {
			t.Errorf("query %q found %v, want %v", testCase.query, got, testCase.want)
		}
		wantUnread := 0
		for _, subject := range testCase.want {
			if subject != "50%报告已_发布" {
				wantUnread++
			}
		}
		if unread != wantUnread {
			t.Errorf("query %q unread_total = %d, want %d", testCase.query, unread, wantUnread)
		}
	}
}
