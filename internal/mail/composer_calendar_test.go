package mail

import (
	"encoding/base64"
	"net/mail"
	"strings"
	"testing"
)

const calendarReplyFixture = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//NexusMail//Invite Reply//EN\r\nMETHOD:REPLY\r\n" +
	"BEGIN:VEVENT\r\nUID:weekly-1@example.test\r\nDTSTAMP:20261221T134000Z\r\n" +
	"ATTENDEE;PARTSTAT=ACCEPTED:mailto:me@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func decodedCalendar(t *testing.T, node mimeNode) string {
	t.Helper()
	if node.mediaType != "text/calendar" || node.params["method"] != "REPLY" || !strings.EqualFold(node.params["charset"], "UTF-8") {
		t.Fatalf("the calendar part is %s %v", node.mediaType, node.params)
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(node.body, "\r\n", ""))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A meeting reply is the text and, after it, the calendar object calendars act on (RFC 6047 §2.4), byte for byte.
func TestComposeSendsACalendarReplyAfterTheText(t *testing.T) {
	tree := composeTree(t, Outgoing{
		MessageID: "<id@example.test>", From: mail.Address{Address: "me@example.test"}, To: []mail.Address{{Address: "org@example.test"}},
		Subject: "Accepted: Weekly", BodyText: "I'll be there.", CalendarReply: calendarReplyFixture,
	})
	if tree.mediaType != "multipart/alternative" || len(tree.children) != 2 || tree.children[0].mediaType != "text/plain" {
		t.Fatalf("unexpected shape: %+v", tree)
	}
	if got := decodedCalendar(t, tree.children[1]); got != calendarReplyFixture {
		t.Fatalf("the calendar changed on the way:\n%q", got)
	}
}

func TestComposeKeepsTheHTMLBetweenTheTextAndTheCalendar(t *testing.T) {
	input := htmlFixture()
	input.CalendarReply = calendarReplyFixture
	tree := composeTree(t, input)
	if tree.mediaType != "multipart/alternative" || len(tree.children) != 3 ||
		tree.children[0].mediaType != "text/plain" || tree.children[1].mediaType != "text/html" {
		t.Fatalf("unexpected shape: %+v", tree)
	}
	decodedCalendar(t, tree.children[2])
}

// A draft is read back by the author's other devices: it never carries a reply that could be acted on.
func TestComposeLeavesTheCalendarReplyOutOfADraft(t *testing.T) {
	tree := composeTree(t, Outgoing{
		MessageID: "<id@example.test>", From: mail.Address{Address: "me@example.test"}, Draft: true,
		BodyText: "I'll be there.", CalendarReply: calendarReplyFixture,
	})
	if tree.mediaType != "text/plain" {
		t.Fatalf("a draft carried %s", tree.mediaType)
	}
}
