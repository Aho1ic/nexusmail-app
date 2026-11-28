package mobilebridge

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSearchMessagesJSONFindsMatchesOnTheServer(t *testing.T) {
	session := roleSession(t, true, false)
	validity := actionValidity(t, session)
	search := func(query string, limit int) []int64 {
		t.Helper()
		data, err := session.SearchMessagesJSON("INBOX", validity, query, limit)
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
	if got := search("nothing-like-this", 10); len(got) != 0 {
		t.Fatalf("unexpected matches: %v", got)
	}
	if _, err := session.SearchMessagesJSON("INBOX", validity+1, "verification", 10); err == nil {
		t.Fatal("a search in another epoch was answered")
	}
	for _, bad := range []struct {
		query string
		limit int
	}{{"", 10}, {"   ", 10}, {"a\r\nb", 10}, {strings.Repeat("x", 257), 10}, {"\xff", 10}, {"x", 0}, {"x", 501}} {
		if _, err := session.SearchMessagesJSON("INBOX", validity, bad.query, bad.limit); err == nil {
			t.Fatalf("accepted %q limit=%d", bad.query, bad.limit)
		}
	}
}
