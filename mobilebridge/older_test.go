package mobilebridge

import (
	"encoding/json"
	"testing"
)

func TestListMessagesBeforeJSONPagesBackWithinOneEpoch(t *testing.T) {
	session := roleSession(t, true, false)
	validity := actionValidity(t, session)
	page := func(before int64, limit int) []int64 {
		t.Helper()
		data, err := session.ListMessagesBeforeJSON("INBOX", validity, before, limit)
		if err != nil {
			t.Fatal(err)
		}
		var rows []MessageInfo
		if err := json.Unmarshal([]byte(data), &rows); err != nil {
			t.Fatal(err)
		}
		var uids []int64
		for _, row := range rows {
			uids = append(uids, row.UID)
		}
		return uids
	}
	if got := page(3, 10); len(got) != 2 {
		t.Fatalf("before 3: %v", got)
	}
	if got := page(3, 1); len(got) != 1 || got[0] != 2 {
		t.Fatalf("the newest older UID should come first in a short page: %v", got)
	}
	if got := page(2, 10); len(got) != 1 || got[0] != 1 {
		t.Fatalf("before 2: %v", got)
	}
	if got := page(1, 10); len(got) != 0 {
		t.Fatalf("nothing is older than UID 1: %v", got)
	}
	if _, err := session.ListMessagesBeforeJSON("INBOX", validity+1, 3, 10); err == nil {
		t.Fatal("a page from another epoch was returned")
	}
	for _, bad := range []struct {
		before int64
		limit  int
	}{{0, 10}, {-1, 10}, {3, 0}, {3, 501}, {4294967296, 10}} {
		if _, err := session.ListMessagesBeforeJSON("INBOX", validity, bad.before, bad.limit); err == nil {
			t.Fatalf("accepted before=%d limit=%d", bad.before, bad.limit)
		}
	}
}

func TestAttachmentHintReadsOnlyTheTopLevelType(t *testing.T) {
	cases := map[string]bool{
		"Content-Type: multipart/mixed; boundary=\"b\"\r\n\r\n":   true,
		"Content-Type: Multipart/Mixed;\r\n boundary=b\r\n\r\n":   true,
		"Content-Type: multipart/alternative; boundary=b\r\n\r\n": false,
		"Content-Type: text/plain; charset=utf-8\r\n\r\n":         false,
		"\r\n":                             false,
		"":                                 false,
		"Content-Type: not a type\r\n\r\n": false,
	}
	for header, want := range cases {
		if got := attachmentHint([]byte(header)); got != want {
			t.Errorf("%q: got %v", header, got)
		}
	}
}
