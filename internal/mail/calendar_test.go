package mail

import (
	"encoding/base64"
	"strings"
	"testing"
)

const calendarFixture = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:review-1@example.com\r\n" +
	"DTSTART:20261223T060000Z\r\nDTEND:20261223T070000Z\r\nSUMMARY:Quarterly review\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestParseKeepsTheInvitationAlternative(t *testing.T) {
	raw := strings.Join([]string{
		"From: Ann <ann@example.com>",
		"Subject: Invitation: Quarterly review",
		"MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="b"`,
		"",
		"--b",
		`Content-Type: text/plain; charset="utf-8"`,
		"",
		"You are invited.",
		"--b",
		`Content-Type: text/calendar; charset="utf-8"; method=REQUEST`,
		"",
		strings.TrimSuffix(calendarFixture, "\r\n"),
		"--b--",
		"",
	}, "\r\n")
	parsed, err := Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(parsed.Calendar, "SUMMARY:Quarterly review") || !strings.HasPrefix(parsed.Calendar, "BEGIN:VCALENDAR") {
		t.Fatalf("calendar = %q", parsed.Calendar)
	}
	// The calendar never stands in for the body.
	if parsed.Text != "You are invited." {
		t.Fatalf("text = %q", parsed.Text)
	}
}

func TestParseReadsAnICSAttachmentAndKeepsTheFirst(t *testing.T) {
	second := strings.Replace(calendarFixture, "Quarterly review", "Second", 1)
	raw := strings.Join([]string{
		"From: Ann <ann@example.com>",
		"Subject: Invitation",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="m"`,
		"",
		"--m",
		`Content-Type: text/plain; charset="utf-8"`,
		"",
		"See the invite.",
		"--m",
		`Content-Type: application/octet-stream; name="invite.ics"`,
		`Content-Disposition: attachment; filename="invite.ics"`,
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString([]byte(calendarFixture)),
		"--m",
		`Content-Type: application/ics; name="again.ics"`,
		"",
		strings.TrimSuffix(second, "\r\n"),
		"--m--",
		"",
	}, "\r\n")
	parsed, err := Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(parsed.Calendar, "Quarterly review") || strings.Contains(parsed.Calendar, "Second") {
		t.Fatalf("calendar = %q", parsed.Calendar)
	}
	if parsed.Text != "See the invite." {
		t.Fatalf("text = %q", parsed.Text)
	}
}

func TestParseIgnoresCalendarPartsThatAreNotCalendarsOrTooLarge(t *testing.T) {
	build := func(body string) string {
		return strings.Join([]string{
			"From: Ann <ann@example.com>",
			"MIME-Version: 1.0",
			`Content-Type: multipart/mixed; boundary="m"`,
			"",
			"--m",
			`Content-Type: text/plain`,
			"",
			"Body",
			"--m",
			`Content-Type: text/calendar`,
			"",
			body,
			"--m--",
			"",
		}, "\r\n")
	}
	for name, body := range map[string]string{
		"not a calendar": "hello",
		"too large":      "BEGIN:VCALENDAR\r\n" + strings.Repeat("X-PAD:"+strings.Repeat("a", 70)+"\r\n", maxCalendarBytes/70),
	} {
		parsed, err := Parse(strings.NewReader(build(body)))
		if err != nil {
			t.Fatal(name, err)
		}
		if parsed.Calendar != "" {
			t.Fatalf("%s: calendar kept (%d bytes)", name, len(parsed.Calendar))
		}
		if parsed.Text != "Body" {
			t.Fatalf("%s: text = %q", name, parsed.Text)
		}
	}
}

func TestParseKeepsAMessageThatIsOnlyACalendar(t *testing.T) {
	raw := "From: Ann <ann@example.com>\r\nSubject: Meeting\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: text/calendar; method=REQUEST; name=\"meeting.ics\"\r\n\r\n" + calendarFixture
	parsed, err := Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(parsed.Calendar, "UID:review-1@example.com") {
		t.Fatalf("calendar = %q", parsed.Calendar)
	}
	if parsed.Text != "" || parsed.HTML != "" {
		t.Fatalf("the calendar became the body: %q %q", parsed.Text, parsed.HTML)
	}
}

// A line may be folded in the middle of a character, and a byte-order mark may come first.
func TestParseJoinsTheLinesOfACalendarBeforeItReadsCharacters(t *testing.T) {
	title := "关于召开季度经营分析会议的通知"
	for name, fold := range map[string]string{
		"CRLF and a space": "\r\n ", "CRLF and a tab": "\r\n\t", "LF alone": "\n ", "two carriage returns": "\r\r\n ",
	} {
		folded := "\ufeff" + strings.Replace(calendarFixture, "Quarterly review", title[:10]+fold+title[10:], 1)
		raw := "From: Ann <ann@example.com>\r\nMIME-Version: 1.0\r\nContent-Type: text/calendar; charset=utf-8\r\n" +
			"Content-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString([]byte(folded)) + "\r\n"
		parsed, err := Parse(strings.NewReader(raw))
		if err != nil {
			t.Fatal(name, err)
		}
		if parsed.Calendar != strings.Replace(calendarFixture, "Quarterly review", title, 1) {
			t.Fatalf("%s: calendar = %q", name, parsed.Calendar)
		}
	}
}
