package mail

import (
	"reflect"
	"testing"
	"time"
)

// The message that blocked a QQ inbox: a government notice whose Message-ID
// has a quoted local part. QQ put it into ENVELOPE unescaped; read from the raw
// header it is just text between angle brackets.
func TestParseHeaderKeepsQuotedLocalPartMessageID(t *testing.T) {
	raw := "Date: Tue, 11 Nov 2026 01:22:03 +0000 (GMT)\r\n" +
		"Subject: =?UTF-8?B?5aSH5qGI6YCa55+l?=\r\n" +
		"From: =?UTF-8?B?5bel5L+h6YOo?= <zwfw-info@miit.gov.cn>\r\n" +
		"To: owner@qq.com\r\n" +
		"Message-Id: <1154821451.4034924.1794360125928.JavaMail.\"zwfw-info@miit.gov.cn\"@jszt-idc07>\r\n" +
		"\r\n"
	header := ParseHeader([]byte(raw))
	if want := `1154821451.4034924.1794360125928.JavaMail."zwfw-info@miit.gov.cn"@jszt-idc07`; header.MessageID != want {
		t.Fatalf("MessageID = %q, want %q", header.MessageID, want)
	}
	if header.Subject != "备案通知" {
		t.Errorf("Subject = %q", header.Subject)
	}
	if len(header.From) != 1 || header.From[0].Address != "zwfw-info@miit.gov.cn" || header.From[0].Name != "工信部" {
		t.Errorf("From = %+v", header.From)
	}
	if len(header.To) != 1 || header.To[0].Address != "owner@qq.com" {
		t.Errorf("To = %+v", header.To)
	}
	if want := time.Date(2026, 11, 11, 1, 22, 3, 0, time.UTC); !header.Date.Equal(want) {
		t.Errorf("Date = %v, want %v", header.Date, want)
	}
}

func TestParseHeaderMatchesEnvelopeShapes(t *testing.T) {
	raw := "Subject: a long subject\r\n that was folded\r\n" +
		"From: \"Doe, Jane\" <jane@example.com>\r\n" +
		"Reply-To: replies@example.com\r\n" +
		"Cc: a@example.com, B <b@example.com>\r\n" +
		"In-Reply-To: <one@example.com> <two@example.com>\r\n" +
		"Message-Id: <plain@example.com>\r\n" +
		"\r\n"
	header := ParseHeader([]byte(raw))
	if header.Subject != "a long subject that was folded" {
		t.Errorf("Subject = %q", header.Subject)
	}
	if len(header.From) != 1 || header.From[0].Name != "Doe, Jane" || header.From[0].Address != "jane@example.com" {
		t.Errorf("From = %+v", header.From)
	}
	if len(header.ReplyTo) != 1 || len(header.CC) != 2 || header.CC[1].Name != "B" {
		t.Errorf("ReplyTo = %+v, CC = %+v", header.ReplyTo, header.CC)
	}
	if header.MessageID != "plain@example.com" {
		t.Errorf("MessageID = %q", header.MessageID)
	}
	if !reflect.DeepEqual(header.InReplyTo, []string{"one@example.com", "two@example.com"}) {
		t.Errorf("InReplyTo = %v", header.InReplyTo)
	}
	if !header.Date.IsZero() {
		t.Errorf("Date = %v, want zero for a missing header", header.Date)
	}
}

// One malformed entry must not cost the message its sender.
func TestParseHeaderRecoversMalformedAddresses(t *testing.T) {
	raw := "From: Shop Team <shop@example.com>>\r\n" +
		"To: ok@example.com, broken <<x@example.com>\r\n" +
		"\r\n"
	header := ParseHeader([]byte(raw))
	if len(header.From) != 1 || header.From[0].Address != "shop@example.com" || header.From[0].Name != "Shop Team" {
		t.Errorf("From = %+v", header.From)
	}
	if len(header.To) != 2 || header.To[0].Address != "ok@example.com" || header.To[1].Address != "x@example.com" {
		t.Errorf("To = %+v", header.To)
	}
}

func TestParseHeaderToleratesMissingTerminator(t *testing.T) {
	header := ParseHeader([]byte("Subject: hi\r\nMessage-Id: <x@y>"))
	if header.Subject != "hi" || header.MessageID != "x@y" {
		t.Fatalf("got %+v", header)
	}
	if empty := ParseHeader(nil); empty.Subject != "" || empty.From != nil {
		t.Fatalf("empty header parsed as %+v", empty)
	}
}

func TestParseHeaderMarksListAndMachineMail(t *testing.T) {
	cases := map[string]bool{
		"From: a@example.test\r\nSubject: hi\r\n\r\n":                               false,
		"From: a@example.test\r\nList-Unsubscribe: <mailto:u@example.test>\r\n\r\n": true,
		"From: a@example.test\r\nList-Id: <news.example.test>\r\n\r\n":              true,
		"From: a@example.test\r\nPrecedence: Bulk\r\n\r\n":                          true,
		"From: a@example.test\r\nAuto-Submitted: auto-replied\r\n\r\n":              true,
		"From: a@example.test\r\nAuto-Submitted: no\r\n\r\n":                        false,
		"From: a@example.test\r\nPrecedence: first-class\r\n\r\n":                   false,
	}
	for raw, want := range cases {
		if got := ParseHeader([]byte(raw)).Bulk; got != want {
			t.Errorf("Bulk(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestParseHeaderMarksAutomaticReplies(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"Subject: Re: plan\r\nIn-Reply-To: <a@example.test>\r\n\r\n", false},
		{"Auto-Submitted: auto-replied\r\n\r\n", true},
		{"Auto-Submitted: Auto-Replied (vacation)\r\n\r\n", true},
		{"Auto-Submitted: auto-replied; owner-email=\"a@example.test\"\r\n\r\n", true},
		{"Auto-Submitted: auto-generated\r\nIn-Reply-To: <a@example.test>\r\n\r\n", false},
		{"Auto-Submitted: no\r\nIn-Reply-To: <a@example.test>\r\n\r\n", false},
		{"X-Autoreply: yes\r\n\r\n", true},
		{"X-Autorespond: Away\r\n\r\n", true},
		{"X-Autoreply-From: a@example.test\r\n\r\n", true},
		{"Precedence: auto_reply\r\n\r\n", true},
		{"List-Id: <dev.example.test>\r\nPrecedence: list\r\nIn-Reply-To: <a@example.test>\r\n\r\n", false},
		{"List-Unsubscribe: <mailto:u@example.test>\r\nIn-Reply-To: <a@example.test>\r\n\r\n", false},
	}
	for _, c := range cases {
		if got := ParseHeader([]byte(c.raw)).AutoReply; got != c.want {
			t.Errorf("AutoReply(%q) = %v, want %v", c.raw, got, c.want)
		}
	}
}
