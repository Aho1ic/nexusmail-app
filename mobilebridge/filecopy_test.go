package mobilebridge

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const copiedText = "From: a@example.com\r\nMessage-ID: <c@example.com>\r\nSubject: copied\r\nDate: Tue, 03 Nov 2026 09:30:00 +0000\r\n\r\nbody"

func copiedMail(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mail.eml")
	if err := os.WriteFile(path, []byte(copiedText), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The copy has the original's marks and time and a line that says what it is, and nothing was opened on the way: some servers then take
// nothing. The folders are asked for once.
func TestAppendMessageKeepsMarksAndTime(t *testing.T) {
	mailbox, path := startWatchedMailbox(t), copiedMail(t)
	at := time.Date(2026, 11, 3, 9, 30, 0, 0, time.UTC)
	mailbox.asked()
	for _, received := range []int64{at.Add(time.Hour).UnixMilli(), 0} {
		if end, err := mailbox.AppendMessage("Other", path, `["\\Seen","\\Flagged"]`, received, nil); end != "ok" || err != nil {
			t.Fatalf("append: %q, %v", end, err)
		}
	}
	if asked := mailbox.asked(); strings.Contains(asked, "SELECT") || strings.Contains(asked, "EXAMINE") || strings.Count(asked, "APPEND") != 2 ||
		strings.Count(asked, "LIST") != 1 {
		t.Errorf("it asked %s", asked)
	}
	raw, err := mailbox.ListMessagesJSON("Other", 5)
	if err != nil {
		t.Fatal(err)
	}
	var rows []MessageInfo
	if err := json.Unmarshal([]byte(raw), &rows); err != nil || len(rows) != 2 {
		t.Fatalf("the copies: %s", raw)
	}
	// Of an unknown time the mail's own.
	if rows[0].DateMs != at.Add(time.Hour).UnixMilli() || rows[1].DateMs != at.UnixMilli() {
		t.Errorf("the times: %s", raw)
	}
	if rows[0].Subject != "copied" || !rows[0].IsRead || !rows[0].IsStarred || !rows[0].IsCopied || rows[0].MessageID != "<c@example.com>" {
		t.Errorf("the copy: %s", raw)
	}
}

func TestAppendMessageRefusesWhatItCannotDo(t *testing.T) {
	mailbox, path := startWatchedMailbox(t), copiedMail(t)
	for _, test := range []struct{ mailbox, path, flags string }{
		{"Other", "mail.eml", "[]"},
		{"Other", path + "x", "[]"},
		{"Other", path, `["\\Deleted"]`},
		{"", path, "[]"},
	} {
		if end, err := mailbox.AppendMessage(test.mailbox, test.path, test.flags, 1, nil); end != "" || codeOf(err) != CodeInvalidArgument {
			t.Errorf("AppendMessage(%q, %q, %s) = %q, %v", test.mailbox, test.path, test.flags, end, err)
		}
	}
	if end, err := mailbox.AppendMessage("Nowhere", path, "[]", 1, nil); end != "no_folder" || err != nil {
		t.Errorf("a missing folder: %q, %v", end, err)
	}
}

// What the server says is told in fixed words: whether the same mail would meet it again, whether the next one would, and whether the
// mail may be there after all.
func TestAppendMessageTellsTheEndsApart(t *testing.T) {
	path := copiedMail(t)
	for name, test := range map[string]struct {
		server *filingServer
		flags  string
		end    string
		filed  int
	}{
		"refused":                         {&filingServer{refuseAll: true}, "[]", "refused", 0},
		"lost":                            {&filingServer{dropAfter: 1}, "[]", "lost", 1},
		"full by its code":                {&filingServer{answers: []string{"NO [OVERQUOTA] DO_NOT_EXPOSE"}}, "[]", "full", 0},
		"full in words":                   {&filingServer{answers: []string{"NO Mailbox quota exceeded"}}, "[]", "full", 0},
		"too big, also as a BAD":          {&filingServer{answers: []string{"BAD [TOOBIG] no"}}, "[]", "too_big", 0},
		"busy":                            {&filingServer{answers: []string{"NO [UNAVAILABLE] later"}}, "[]", "busy", 0},
		"busy in words":                   {&filingServer{answers: []string{"NO System busy!"}}, "[]", "busy", 0},
		"the folder went":                 {&filingServer{answers: []string{"NO [TRYCREATE] no"}}, "[]", "no_folder", 0},
		"refused for a mark it knows not": {&filingServer{answers: []string{"NO bad flag", ""}}, `["\\Seen","$MDNSent"]`, "ok", 1},
		"refused with every mark":         {&filingServer{answers: []string{"NO no", "NO no"}}, `["$MDNSent"]`, "refused", 0},
	} {
		t.Run(name, func(t *testing.T) {
			session, err := Dial(test.server.config(t), "secret", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			end, err := session.AppendMessage("Sent Messages", path, test.flags, 1, nil)
			if err != nil || end != test.end {
				t.Errorf("%q, %v; want %s", end, err, test.end)
			}
			test.server.mu.Lock()
			defer test.server.mu.Unlock()
			if len(test.server.filed) != test.filed {
				t.Fatalf("%d were filed", len(test.server.filed))
			}
			if test.filed > 0 && test.server.filed[0] != "X-NexusMail-Copy: 1\r\n"+copiedText {
				t.Errorf("it filed %q", test.server.filed[0])
			}
			if name == "refused for a mark it knows not" && (len(test.server.heads) != 2 || strings.Contains(test.server.heads[1], "MDNSent")) {
				t.Errorf("it asked %q", test.server.heads)
			}
		})
	}
}

// A copy of a copy says so once.
func TestAppendMessageMarksACopyOnce(t *testing.T) {
	server, path := &filingServer{}, filepath.Join(t.TempDir(), "mail.eml")
	if err := os.WriteFile(path, []byte("X-NexusMail-Copy: 1\r\n"+copiedText), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := Dial(server.config(t), "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if end, err := session.AppendMessage("Sent Messages", path, "[]", 1, nil); end != "ok" || err != nil {
		t.Fatalf("%q, %v", end, err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if strings.Count(server.filed[0], "X-NexusMail-Copy") != 1 {
		t.Errorf("it filed %q", server.filed[0])
	}
}

// quietConn is a line whose other end takes everything and says nothing.
type quietConn struct {
	net.Conn
	readBy time.Time
}

func (c *quietConn) Write(p []byte) (int, error)        { return len(p), nil }
func (c *quietConn) SetWriteDeadline(_ time.Time) error { return nil }
func (c *quietConn) SetReadDeadline(t time.Time) error  { c.readBy = t; return nil }

// While a large mail goes out nothing comes in: that is no silence to give the line up for.
func TestUploadKeepsTheLineAlive(t *testing.T) {
	line := &quietConn{}
	guard := newStallGuard(line, time.Minute)
	before := time.Now()
	if _, err := guard.Write([]byte("part of a mail")); err != nil {
		t.Fatal(err)
	}
	if line.readBy.Before(before.Add(59 * time.Second)) {
		t.Fatalf("the waiting read ends at %v", line.readBy)
	}
	guard.cancelled.Store(true)
	line.readBy = time.Time{}
	if _, err := guard.Write([]byte("x")); err == nil || !line.readBy.IsZero() {
		t.Fatal("a cancelled line was armed again")
	}
}
