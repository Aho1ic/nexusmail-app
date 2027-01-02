package mobilebridge

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// fetchScript answers the FETCH commands of a test's server: an error in place of the memory server's answer.
type fetchScript struct {
	fetches atomic.Int64
	refuse  func(uids goimap.UIDSet, header bool) error
}

type fetchScriptedSession struct {
	imapserver.Session
	script *fetchScript
}

func (s fetchScriptedSession) Fetch(w *imapserver.FetchWriter, numSet goimap.NumSet, options *goimap.FetchOptions) error {
	s.script.fetches.Add(1)
	if s.script.refuse != nil {
		uids, ok := numSet.(goimap.UIDSet)
		if !ok {
			// Nothing leaves this mailbox, so a message's place in it is its UID.
			places := numSet.(goimap.SeqSet)
			numbers, _ := places.Nums()
			for _, place := range numbers {
				uids.AddNum(goimap.UID(place))
			}
		}
		if err := s.script.refuse(uids, len(options.BodySection) > 0); err != nil {
			return err
		}
	}
	return s.Session.Fetch(w, numSet, options)
}

// letWaitsPass has every refused message asked for again by the next listing.
func letWaitsPass() {
	fetchTroubles.Lock()
	defer fetchTroubles.Unlock()
	for key, trouble := range fetchTroubles.known {
		trouble.again = time.Time{}
		fetchTroubles.known[key] = trouble
	}
}

func refusal(text string) error {
	return &goimap.Error{Type: goimap.StatusResponseTypeNo, Text: text}
}

// garbledDate makes the INTERNALDATE of every message from 1999 one no client can read.
type garbledDate struct{ net.Listener }

type garbledDateConn struct{ net.Conn }

func (l garbledDate) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return garbledDateConn{conn}, nil
}

func (c garbledDateConn) Write(p []byte) (int, error) {
	return c.Conn.Write(bytes.ReplaceAll(p, []byte("-Jan-1999"), []byte("-Xxx-1999")))
}

// scriptedMailbox is a server with count messages "message 1" to "message n"; the one numbered old arrived in 1999.
func scriptedMailbox(t *testing.T, script *fetchScript, count, old int) (dial func() *Session) {
	t.Helper()
	t.Cleanup(func() { clear(fetchTroubles.known) })
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	backend := imapmemserver.New()
	user := imapmemserver.NewUser("user", "secret")
	_ = user.Create("INBOX", nil)
	for n := 1; n <= count; n++ {
		at := time.Date(2026, 12, 1, 10, n, 0, 0, time.UTC)
		if n == old {
			at = time.Date(1999, 1, 3, 10, 0, 0, 0, time.UTC)
		}
		raw := fmt.Sprintf("From: a@example.test\r\nSubject: message %d\r\nMessage-Id: <%d@example.test>\r\n\r\nbody\r\n", n, n)
		if _, err := user.Append("INBOX", bytes.NewReader([]byte(raw)), &goimap.AppendOptions{Time: at}); err != nil {
			t.Fatal(err)
		}
	}
	backend.AddUser(user)
	return serveScripted(t, cert, goimap.CapSet{goimap.CapIMAP4rev1: {}}, func() imapserver.Session {
		return fetchScriptedSession{Session: backend.NewSession(), script: script}
	})
}

// serveScripted runs a server whose connections each get a session of their own, and returns what dials it.
func serveScripted(t *testing.T, cert tls.Certificate, caps goimap.CapSet, session func() imapserver.Session) (dial func() *Session) {
	t.Helper()
	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return session(), nil, nil
		},
		Caps: caps, InsecureAuth: true,
	})
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(garbledDate{listener}) }()
	t.Cleanup(func() { _ = server.Close(); _ = listener.Close() })
	return func() *Session {
		t.Helper()
		session, err := Dial(&ConnectConfig{Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "user", TLSMode: "implicit"}, "secret", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session
	}
}

// wantPage checks a listing against the messages first to last, with those in missing there but unavailable.
func wantPage(t *testing.T, encoded string, first, last int64, missing ...int64) {
	t.Helper()
	var rows []MessageInfo
	if err := json.Unmarshal([]byte(encoded), &rows); err != nil {
		t.Fatalf("%v: %s", err, encoded)
	}
	if int64(len(rows)) != last-first+1 {
		t.Fatalf("%d rows, want %d to %d: %s", len(rows), first, last, encoded)
	}
	for i, row := range rows {
		uid := first + int64(i)
		unavailable := false
		for _, one := range missing {
			unavailable = unavailable || one == uid
		}
		subject := fmt.Sprintf("message %d", uid)
		if unavailable {
			subject = ""
		}
		if row.UID != uid || row.Unavailable != unavailable || row.Subject != subject {
			t.Errorf("row %d = %+v, want UID %d, subject %q, unavailable %v", i, row, uid, subject, unavailable)
		}
	}
}

// One message the server refuses used to fail the page it stood in, on every sync, and no new mail came.
func TestAMessageTheServerRefusesDoesNotHoldUpItsPage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags error
	}{{"its header", nil}, {"all of it", refusal("Internal error occurred")}} {
		t.Run(tc.name, func(t *testing.T) {
			script := &fetchScript{refuse: func(uids goimap.UIDSet, header bool) error {
				switch {
				case !uids.Contains(13):
					return nil
				case header:
					return refusal("Some messages could not be FETCHed (Failure)")
				}
				return tc.flags
			}}
			session := scriptedMailbox(t, script, 20, 0)()
			listed, err := session.ListMessagesJSON("INBOX", 50)
			if err != nil {
				t.Fatal(err)
			}
			wantPage(t, listed, 1, 20, 13)
			// Known by now, it costs a command or two and not the search by halves, and none before its time has come.
			for _, most := range []int64{1, 4} {
				before := script.fetches.Load()
				if listed, err = session.ListMessagesJSON("INBOX", 50); err != nil {
					t.Fatal(err)
				}
				wantPage(t, listed, 1, 20, 13)
				if spent := script.fetches.Load() - before; spent > most {
					t.Errorf("another listing took %d fetches, not %d", spent, most)
				}
				letWaitsPass()
			}
			// Asked for by number it is there, and what is not there still is not.
			if listed, err = session.FetchHeadersJSON("INBOX", "[13,14,99]"); err != nil {
				t.Fatal(err)
			}
			wantPage(t, listed, 13, 14, 13)
			// It comes back when the server thinks better of it.
			script.refuse = nil
			letWaitsPass()
			if listed, err = session.ListMessagesJSON("INBOX", 50); err != nil {
				t.Fatal(err)
			}
			wantPage(t, listed, 1, 20)
		})
	}
}

// One the server never hands over costs a few commands and then none, also while it stands in the newest page. Asked for
// by its number, as the app does with what it wrote down and with "重新同步", it still comes once the server can read it.
func TestAMessageRefusedForGoodIsLeftAloneInTheEnd(t *testing.T) {
	script := &fetchScript{refuse: func(uids goimap.UIDSet, header bool) error {
		if header && uids.Contains(13) {
			return refusal("[SERVERBUG] Internal error occurred")
		}
		return nil
	}}
	session := scriptedMailbox(t, script, 20, 0)()
	list := func(missing ...int64) (spent int64) {
		t.Helper()
		before := script.fetches.Load()
		listed, err := session.ListMessagesJSON("INBOX", 50)
		if err != nil {
			t.Fatal(err)
		}
		wantPage(t, listed, 1, 20, missing...)
		letWaitsPass()
		return script.fetches.Load() - before
	}
	asked := 0
	for range 30 {
		if list(13) > 1 {
			asked++
		}
	}
	if want := 1 + len(refusalWaits); asked != want {
		t.Errorf("it was asked for %d times, want %d", asked, want)
	}
	script.refuse = nil
	if spent := list(13); spent != 1 {
		t.Errorf("a settled message costs %d fetches", spent)
	}
	listed, err := session.FetchHeadersJSON("INBOX", "[13]")
	if err != nil {
		t.Fatal(err)
	}
	wantPage(t, listed, 13, 13)
	list()
}

// A server that can read no mail for a moment goes on answering for the flags, out of its index. That says nothing about
// one message: the page fails as a whole, and nothing is taken for settled.
func TestAServerThatCanReadNoMailPassesNothingBy(t *testing.T) {
	script := &fetchScript{refuse: func(_ goimap.UIDSet, header bool) error {
		if header {
			return refusal("[SERVERBUG] Internal error occurred")
		}
		return nil
	}}
	session := scriptedMailbox(t, script, 20, 0)()
	if listed, err := session.ListMessagesJSON("INBOX", 50); err == nil {
		t.Errorf("listed %s", listed)
	}
	if spent := script.fetches.Load(); spent > 10 {
		t.Errorf("%d fetches", spent)
	}
	script.refuse = nil
	listed, err := session.ListMessagesJSON("INBOX", 50)
	if err != nil {
		t.Fatal(err)
	}
	wantPage(t, listed, 1, 20)
}

// A hit whose header is refused may be the mail that was looked for: it is not left out as if there were none.
func TestAFoundMessageTheServerRefusesIsNotTakenForAbsent(t *testing.T) {
	script := &fetchScript{refuse: func(uids goimap.UIDSet, header bool) error {
		if header && uids.Contains(13) {
			return refusal("[SERVERBUG] Internal error occurred")
		}
		return nil
	}}
	session := scriptedMailbox(t, script, 20, 0)()
	validity := actionValidity(t, session)
	found, err := session.FindMessagesJSON("INBOX", validity, `["<13@example.test>","<elsewhere@example.test>"]`)
	if err != nil {
		t.Fatal(err)
	}
	wantPage(t, found, 13, 13, 13)
	if found, err = session.FindMessagesJSON("INBOX", validity, `["<14@example.test>"]`); err != nil {
		t.Fatal(err)
	}
	wantPage(t, found, 14, 14)
}

// Damage in a server's storage takes several messages side by side, and the ones next to a refused one were all that was
// asked about to see whether the server answers at all.
func TestSeveralRefusedMessagesDoNotHoldUpTheirPage(t *testing.T) {
	for _, tc := range []struct{ first, last goimap.UID }{{12, 14}, {1, 10}, {11, 20}, {1, 19}, {2, 20}} {
		t.Run(fmt.Sprintf("%d to %d", tc.first, tc.last), func(t *testing.T) {
			script := &fetchScript{refuse: func(uids goimap.UIDSet, _ bool) error {
				for uid := tc.first; uid <= tc.last; uid++ {
					if uids.Contains(uid) {
						return refusal("Internal error occurred")
					}
				}
				return nil
			}}
			session := scriptedMailbox(t, script, 20, 0)()
			var missing []int64
			for uid := tc.first; uid <= tc.last; uid++ {
				missing = append(missing, int64(uid))
			}
			for range 2 {
				listed, err := session.ListMessagesJSON("INBOX", 50)
				if err != nil {
					t.Fatal(err)
				}
				wantPage(t, listed, 1, 20, missing...)
			}
		})
	}
}

// With nothing else in the mailbox to ask about, the only message is still passed by.
func TestTheOnlyMessageMayBeRefused(t *testing.T) {
	script := &fetchScript{refuse: func(uids goimap.UIDSet, _ bool) error {
		if uids.Contains(1) {
			return refusal("Internal error occurred")
		}
		return nil
	}}
	listed, err := scriptedMailbox(t, script, 1, 0)().ListMessagesJSON("INBOX", 50)
	if err != nil {
		t.Fatal(err)
	}
	wantPage(t, listed, 1, 1, 1)
}

// A server that refuses everything for now says nothing about one message.
func TestAThrottleMarksNoMessage(t *testing.T) {
	for text, most := range map[string]int64{"System busy!": 1, "Please slow down": 20} {
		script := &fetchScript{refuse: func(goimap.UIDSet, bool) error { return refusal(text) }}
		session := scriptedMailbox(t, script, 20, 0)()
		if listed, err := session.ListMessagesJSON("INBOX", 50); err == nil {
			t.Errorf("%s: %s", text, listed)
		}
		if spent := script.fetches.Load(); spent > most {
			t.Errorf("%s: %d fetches", text, spent)
		}
		script.refuse = nil
		listed, err := session.ListMessagesJSON("INBOX", 50)
		if err != nil {
			t.Fatal(err)
		}
		wantPage(t, listed, 1, 20)
	}
}

// An answer the client cannot read costs the connection and does not say which message it was about. Three connections
// later the mailbox moves on without it.
func TestAMessageThatCannotBeReadIsPassedByAfterThreeTries(t *testing.T) {
	script := &fetchScript{}
	dial := scriptedMailbox(t, script, 12, 5)
	for try := 1; try <= 3; try++ {
		if listed, err := dial().ListMessagesJSON("INBOX", 50); err == nil {
			t.Fatalf("try %d listed %s", try, listed)
		} else if code, _, _ := strings.Cut(err.Error(), ":"); code == CodeAuthFailed || code == CodeInvalidArgument {
			t.Fatalf("try %d: %v", try, err)
		}
	}
	session := dial()
	listed, err := session.ListMessagesJSON("INBOX", 50)
	if err != nil {
		t.Fatal(err)
	}
	wantPage(t, listed, 1, 12, 5)
	before := script.fetches.Load()
	if listed, err = session.ListMessagesJSON("INBOX", 50); err != nil {
		t.Fatal(err)
	}
	wantPage(t, listed, 1, 12, 5)
	if spent := script.fetches.Load() - before; spent != 1 {
		t.Errorf("a settled message costs %d fetches", spent)
	}
}
