package mobilebridge

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

func TestSearchMessagesJSONFindsMatchesOnTheServer(t *testing.T) {
	session := roleSession(t, true, false)
	validity := actionValidity(t, session)
	search := func(query string, limit int) []int64 {
		t.Helper()
		data, err := session.SearchMessagesJSON("INBOX", validity, asked(searchRequest{Words: query}), limit)
		if err != nil {
			t.Fatal(err)
		}
		var rows []MessageInfo
		if err := json.Unmarshal([]byte(data), &rows); err != nil {
			t.Fatal(err)
		}
		var uids []int64
		for _, row := range rows {
			uids = append(uids, int64(row.UID))
		}
		return uids
	}
	if got := search("verification", 10); len(got) != 2 {
		t.Fatalf("matches: %v", got)
	}
	if got := search("verification", 1); len(got) != 1 || got[0] != 2 {
		t.Fatalf("the newest match should be kept: %v", got)
	}
	// The words of a search are looked for each by itself, as on the device; a quoted phrase stays together.
	if got := search("778899 example", 10); len(got) != 2 {
		t.Fatalf("two words from two places: %v", got)
	}
	if got := search(`"778899 example"`, 10); len(got) != 0 {
		t.Fatalf("a phrase that stands nowhere: %v", got)
	}
	if got := search("verification nothing-like-this", 10); len(got) != 0 {
		t.Fatalf("one of two words is missing: %v", got)
	}
	if got := search("nothing-like-this", 10); len(got) != 0 {
		t.Fatalf("unexpected matches: %v", got)
	}
	if _, err := session.SearchMessagesJSON("INBOX", validity+1, asked(searchRequest{Words: "verification"}), 10); err == nil {
		t.Fatal("a search in another epoch was answered")
	}
	for _, bad := range []struct {
		query string
		limit int
	}{{"", 10}, {"   ", 10}, {"a\r\nb", 10}, {strings.Repeat("x", 257), 10}, {"x", 0}, {"x", 501}} {
		for _, request := range []searchRequest{{Words: bad.query}, {Person: bad.query}} {
			if _, err := session.SearchMessagesJSON("INBOX", validity, asked(request), bad.limit); err == nil {
				t.Fatalf("accepted %+v limit=%d", request, bad.limit)
			}
		}
	}
	for _, bad := range []string{
		"", "verification", "[]", `{"words":1}`, `{}`, `{"unread":true}`, `{"after":"2025-11-01"}`, `{"words":"x","after":"1.11.2025"}`,
		`{"words":"x","before":"2025-11-31"}`, "{\"words\":\"a\\nb\"}",
	} {
		if _, err := session.SearchMessagesJSON("INBOX", validity, bad, 10); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func asked(request searchRequest) string {
	data, _ := json.Marshal(request)
	return string(data)
}

// Each condition by itself and all of them together, against a server that heeds them: who, when, and whether it was read.
func TestSearchMessagesJSONHeedsEveryCondition(t *testing.T) {
	backend, user := imapmemserver.New(), imapmemserver.NewUser("user", "secret")
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	for _, mail := range []struct {
		from, to, cc, subject string
		day                   time.Time
		seen                  bool
	}{
		{"Ann <ann@example.test>", "me@example.test", "", "contract one", time.Date(2025, 10, 20, 12, 0, 0, 0, time.UTC), true},
		{"Ann <ann@example.test>", "me@example.test", "", "contract two", time.Date(2025, 11, 3, 12, 0, 0, 0, time.UTC), false},
		{"me@example.test", "Ann <ann@example.test>", "", "lunch", time.Date(2025, 11, 9, 12, 0, 0, 0, time.UTC), true},
		{"Joann <joann@other.test>", "me@example.test", "", "contract, says ann", time.Date(2025, 11, 10, 12, 0, 0, 0, time.UTC), false},
		{"Bo <bo@example.test>", "me@example.test", "", "合同", time.Date(2025, 12, 1, 12, 0, 0, 0, time.UTC), false},
		{"me@example.test", "Bo <bo@example.test>", "Cy <cy@example.test>, Ann <ann@example.test>", "minutes", time.Date(2025, 9, 1, 12, 0, 0, 0, time.UTC), true},
	} {
		raw := fmt.Sprintf("From: %s\r\nTo: %s\r\nCc: %s\r\nSubject: %s\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nwords\r\n", mail.from, mail.to, mail.cc, mail.subject)
		options := &goimap.AppendOptions{Time: mail.day}
		if mail.seen {
			options.Flags = []goimap.Flag{goimap.FlagSeen}
		}
		if _, err := user.Append("INBOX", strings.NewReader(raw), options); err != nil {
			t.Fatal(err)
		}
	}
	backend.AddUser(user)
	session := memorySession(t, backend)
	validity := actionValidity(t, session)
	for _, one := range []struct {
		name    string
		request searchRequest
		want    []int64
	}{
		{"words", searchRequest{Words: "contract"}, []int64{1, 2, 4}},
		{"words of another script", searchRequest{Words: "合同"}, []int64{5}},
		{"a person, from, to or copied", searchRequest{Person: "ann@example.test"}, []int64{1, 2, 3, 6}},
		{"a person and words", searchRequest{Person: "ann@example.test", Words: "contract"}, []int64{1, 2}},
		{"after", searchRequest{Words: "words", After: "2025-11-10"}, []int64{3, 4, 5}},
		{"before", searchRequest{Words: "words", Before: "2025-11-08"}, []int64{1, 2, 3, 6}},
		{"unread", searchRequest{Words: "words", Unread: true}, []int64{2, 4, 5}},
		{"all that is unread since a day", searchRequest{Unread: true, After: "2025-11-10"}, []int64{4, 5}},
		{"all together", searchRequest{Words: "contract", Person: "ann@example.test", After: "2025-11-01", Before: "2025-12-01", Unread: true}, []int64{2}},
		{"blanks round them", searchRequest{Words: "  contract ", Person: " joann@other.test "}, []int64{4}},
	} {
		data, err := session.SearchMessagesJSON("INBOX", validity, asked(one.request), 10)
		if err != nil {
			t.Fatalf("%s: %v", one.name, err)
		}
		var rows []MessageInfo
		if err := json.Unmarshal([]byte(data), &rows); err != nil {
			t.Fatal(err)
		}
		uids := []int64{}
		for _, row := range rows {
			uids = append(uids, row.UID)
		}
		slices.Sort(uids)
		if !slices.Equal(uids, one.want) {
			t.Errorf("%s: %v, want %v", one.name, uids, one.want)
		}
	}
}

// The largest come back, not the newest, whatever the order they arrived in; and a size by itself is something to ask for.
func TestSearchMessagesJSONFindsTheLargest(t *testing.T) {
	backend, user := imapmemserver.New(), imapmemserver.NewUser("user", "secret")
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{1_000, 40_000, 2_000, 9_000, 1_200} {
		raw := "From: a@example.test\r\nTo: me@example.test\r\nSubject: files\r\n\r\n" + strings.Repeat("x", size) + "\r\n"
		if _, err := user.Append("INBOX", strings.NewReader(raw), &goimap.AppendOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	backend.AddUser(user)
	session := memorySession(t, backend)
	validity := actionValidity(t, session)
	for _, one := range []struct {
		limit int
		want  []int64
	}{{1, []int64{2}}, {2, []int64{2, 4}}, {10, []int64{2, 3, 4}}} {
		data, err := session.SearchMessagesJSON("INBOX", validity, asked(searchRequest{Larger: 1_500}), one.limit)
		if err != nil {
			t.Fatal(err)
		}
		var rows []MessageInfo
		if err := json.Unmarshal([]byte(data), &rows); err != nil {
			t.Fatal(err)
		}
		uids := []int64{}
		for _, row := range rows {
			uids = append(uids, row.UID)
			if row.SizeBytes <= 1_500 {
				t.Errorf("message %d says it has %d bytes", row.UID, row.SizeBytes)
			}
		}
		slices.Sort(uids)
		if !slices.Equal(uids, one.want) {
			t.Errorf("the largest %d: %v, want %v", one.limit, uids, one.want)
		}
	}
	if data, err := session.SearchMessagesJSON("INBOX", validity, asked(searchRequest{Larger: 1 << 30}), 5); err != nil || data != "[]" {
		t.Errorf("nothing is that large: %s, %v", data, err)
	}
}

func memorySession(t *testing.T, backend *imapmemserver.Server) *Session {
	t.Helper()
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return backend.NewSession(), nil, nil
		},
		Caps: goimap.CapSet{goimap.CapIMAP4rev1: {}}, InsecureAuth: true,
	})
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); _ = listener.Close() })
	session, err := Dial(&ConnectConfig{Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "user", TLSMode: "implicit"}, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestListFlaggedJSONReturnsOnlyStarredMail(t *testing.T) {
	session := roleSession(t, true, false)
	validity := actionValidity(t, session)
	flagged := func(limit int) []int64 {
		t.Helper()
		data, err := session.ListFlaggedJSON("INBOX", validity, limit)
		if err != nil {
			t.Fatal(err)
		}
		var rows []MessageInfo
		if err := json.Unmarshal([]byte(data), &rows); err != nil {
			t.Fatal(err)
		}
		var uids []int64
		for _, row := range rows {
			uids = append(uids, int64(row.UID))
		}
		return uids
	}
	if got := flagged(10); len(got) != 0 {
		t.Fatalf("nothing is starred yet: %v", got)
	}
	if err := session.SetFlagged("INBOX", validity, "[1]", true, nil); err != nil {
		t.Fatal(err)
	}
	if got := flagged(10); len(got) != 1 || got[0] != 1 {
		t.Fatalf("starred: %v", got)
	}
	if err := session.SetFlagged("INBOX", validity, "[2]", true, nil); err != nil {
		t.Fatal(err)
	}
	if got := flagged(1); len(got) != 1 || got[0] != 2 {
		t.Fatalf("the newest star should be kept: %v", got)
	}
	if _, err := session.ListFlaggedJSON("INBOX", validity+1, 10); err == nil {
		t.Fatal("another epoch was answered")
	}
	for _, limit := range []int{0, 501} {
		if _, err := session.ListFlaggedJSON("INBOX", validity, limit); err == nil {
			t.Fatalf("accepted limit=%d", limit)
		}
	}
}

// A message is found by its exact Message-ID however far it is from the newest page, and on a server whose header
// search finds nothing, among the newest.
func TestFindMessageJSONFindsOneMessageByItsID(t *testing.T) {
	ids := []string{"<old@example.test>", "<xold@example.test>"}
	for i := 0; i < findMessageLimit; i++ {
		ids = append(ids, fmt.Sprintf("<n%d@example.test>", i))
	}
	for _, headerSearch := range []bool{true, false} {
		cfg, _ := sentCopyServerSearching(t, true, headerSearch, ids, sentCopySent)
		session, err := Dial(cfg, "secret", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		data, err := session.SelectFolderJSON("Sent")
		if err != nil {
			t.Fatal(err)
		}
		var state struct {
			UIDValidity int64 `json:"uidvalidity"`
		}
		if err := json.Unmarshal([]byte(data), &state); err != nil {
			t.Fatal(err)
		}
		find := func(id string) []int64 {
			t.Helper()
			data, err := session.FindMessageJSON("Sent", state.UIDValidity, id)
			if err != nil {
				t.Fatal(err)
			}
			var rows []MessageInfo
			if err := json.Unmarshal([]byte(data), &rows); err != nil || rows == nil {
				t.Fatalf("%s (%v)", data, err)
			}
			uids := []int64{}
			for _, row := range rows {
				uids = append(uids, row.UID)
			}
			return uids
		}
		old := 0
		if headerSearch {
			old = 1
		}
		if got := find("<old@example.test>"); len(got) != old || (old == 1 && got[0] != 1) {
			t.Fatalf("headerSearch=%v: the old message = %v", headerSearch, got)
		}
		if got := find("n49@example.test"); len(got) != 1 || got[0] != int64(len(ids)) {
			t.Fatalf("headerSearch=%v: the newest message = %v", headerSearch, got)
		}
		if got := find("<none@example.test>"); len(got) != 0 {
			t.Fatalf("headerSearch=%v: found %v", headerSearch, got)
		}
		if _, err := session.FindMessageJSON("Sent", state.UIDValidity+1, "<old@example.test>"); err == nil {
			t.Fatal("another epoch was answered")
		}
		for _, bad := range []string{"", "<>", "a\r\nb", "\xff", strings.Repeat("x", maxMessageIDBytes+1)} {
			if _, err := session.FindMessageJSON("Sent", state.UIDValidity, bad); err == nil {
				t.Fatalf("accepted %q", bad)
			}
		}
	}
}

// Several messages are asked for together: the ones the mailbox has come back, however old, and those it does not have cost
// nothing more. The newest messages are not read for them.
func TestFindMessagesJSONAsksForAllOfThemTogether(t *testing.T) {
	ids := []string{"<old@example.test>", "<xold@example.test>"}
	for i := range findMessageLimit {
		ids = append(ids, fmt.Sprintf("<n%d@example.test>", i))
	}
	cfg, _ := sentCopyServerSearching(t, true, true, ids, sentCopySent)
	session, err := Dial(cfg, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	data, err := session.SelectFolderJSON("Sent")
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		UIDValidity int64 `json:"uidvalidity"`
	}
	if err := json.Unmarshal([]byte(data), &state); err != nil {
		t.Fatal(err)
	}
	find := func(ids ...string) []int64 {
		t.Helper()
		asked, err := json.Marshal(ids)
		if err != nil {
			t.Fatal(err)
		}
		data, err := session.FindMessagesJSON("Sent", state.UIDValidity, string(asked))
		if err != nil {
			t.Fatal(err)
		}
		var rows []MessageInfo
		if err := json.Unmarshal([]byte(data), &rows); err != nil || rows == nil {
			t.Fatalf("%s (%v)", data, err)
		}
		uids := []int64{}
		for _, row := range rows {
			uids = append(uids, row.UID)
		}
		slices.Sort(uids)
		return uids
	}
	// More than one search takes, most of them elsewhere, and one that cannot be asked for.
	asked := []string{"<old@example.test>", "n49@example.test", "<old@example.test>", "a\r\nb", ""}
	for i := range 60 {
		asked = append(asked, fmt.Sprintf("<elsewhere%d@example.test>", i))
	}
	if got := find(append(asked, "<n7@example.test>")...); !slices.Equal(got, []int64{1, 10, 52}) {
		t.Fatalf("found %v", got)
	}
	if got := find("<none@example.test>", "<nor@example.test>"); len(got) != 0 {
		t.Fatalf("found %v", got)
	}
	if got := find(); len(got) != 0 {
		t.Fatalf("found %v", got)
	}
	for _, bad := range []string{"", "{}", "[1]", `["` + strings.Repeat(`a","`, maxFoundTogether) + `b"]`} {
		if _, err := session.FindMessagesJSON("Sent", state.UIDValidity, bad); err == nil {
			t.Fatalf("accepted %.40q", bad)
		}
	}
	if _, err := session.FindMessagesJSON("Sent", state.UIDValidity+1, `["<old@example.test>"]`); err == nil {
		t.Fatal("another epoch was answered")
	}
}

// One search names no more than fits into a command line, and nests no deeper than it must.
func TestAnyMessageIDIsAShallowTree(t *testing.T) {
	var ids []string
	for i := range maxSearchedTogether {
		ids = append(ids, fmt.Sprintf("n%d@example.test", i))
	}
	var walk func(criteria goimap.SearchCriteria) (named []string, depth int)
	walk = func(criteria goimap.SearchCriteria) ([]string, int) {
		if len(criteria.Header) == 1 {
			return []string{criteria.Header[0].Value}, 1
		}
		left, a := walk(criteria.Or[0][0])
		right, b := walk(criteria.Or[0][1])
		return append(left, right...), max(a, b) + 1
	}
	if named, depth := walk(anyMessageID(ids)); !slices.Equal(named, ids) || depth > 6 {
		t.Fatalf("%d deep: %v", depth, named)
	}
}
