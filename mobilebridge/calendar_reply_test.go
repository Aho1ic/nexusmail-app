package mobilebridge

import (
	"bytes"
	"encoding/json"
	"mime"
	stdmail "net/mail"
	"strings"
	"testing"
)

const calendarReplyFixture = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//NexusMail//Invite Reply//EN\r\nMETHOD:REPLY\r\n" +
	"BEGIN:VEVENT\r\nUID:weekly-1@example.test\r\nDTSTAMP:20261221T134000Z\r\n" +
	"ATTENDEE;PARTSTAT=ACCEPTED;CN=张三:mailto:me@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestASubmissionCarriesTheCalendarReply(t *testing.T) {
	message := outgoingFixture()
	message.CalendarReply = calendarReplyFixture
	raw, _, _, err := composeSubmission("me@example.test", message, false)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := stdmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if mediaType, _, _ := mime.ParseMediaType(parsed.Header.Get("Content-Type")); mediaType != "multipart/alternative" {
		t.Fatalf("Content-Type = %q", parsed.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(raw), "Content-Type: text/calendar; charset=UTF-8; method=REPLY") {
		t.Fatalf("no calendar reply part:\n%s", raw)
	}
}

// Only a calendar reply as the app writes it gets through: nothing else can ride in the part.
func TestASubmissionRefusesACalendarPartThatIsNotAReply(t *testing.T) {
	bad := map[string]string{
		"a request":         strings.Replace(calendarReplyFixture, "METHOD:REPLY", "METHOD:REQUEST", 1),
		"bare line feeds":   strings.ReplaceAll(calendarReplyFixture, "\r\n", "\n"),
		"a stray CR":        strings.Replace(calendarReplyFixture, "UID:", "UID:\r", 1),
		"a NUL":             strings.Replace(calendarReplyFixture, "UID:", "UID:\x00", 1),
		"two calendars":     calendarReplyFixture + calendarReplyFixture,
		"no calendar":       "Hello\r\nMETHOD:REPLY\r\n",
		"not UTF-8":         strings.Replace(calendarReplyFixture, "张三", "\xff", 1),
		"too long":          strings.Replace(calendarReplyFixture, "UID:", "X-PAD:"+strings.Repeat("a", 70<<10)+"\r\nUID:", 1),
		"text after it":     calendarReplyFixture + "Bcc: x@y.test\r\n",
		"missing final end": strings.TrimSuffix(calendarReplyFixture, "END:VCALENDAR\r\n"),
	}
	for name, ics := range bad {
		message := outgoingFixture()
		message.CalendarReply = ics
		if _, _, _, err := composeSubmission("me@example.test", message, false); err == nil {
			t.Errorf("%s passed validation", name)
		}
	}
}

// Graph and EWS send the document composeSubmission writes, so they carry the reply too.
func TestGraphAndEWSCarryTheCalendarReply(t *testing.T) {
	message := outgoingFixture()
	message.CalendarReply = calendarReplyFixture
	data, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	encoded := string(data)
	raw, err := ComposeGraphMIME("me@example.test", encoded)
	if err != nil || !bytes.Contains(raw, []byte("method=REPLY")) {
		t.Fatalf("Graph MIME: %v", err)
	}
	ews, err := ComposeEWSMessage("me@example.test", encoded)
	if err != nil || ews == "" {
		t.Fatalf("EWS: %v", err)
	}
}
