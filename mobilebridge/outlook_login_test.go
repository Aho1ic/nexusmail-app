package mobilebridge

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
)

// This is a wire fixture, not an IMAP mailbox. Production Dial, TLS and beta.8
// client code interact with it; the fake peer decides one synthetic answer per
// connection from the scenario. It retains no SASL bytes.
const (
	wireAccepted = iota
	wireNotConnected
	wireBad11
	wireExpired
	wireLimit
	wireAuthFailed
)

type wireLine struct {
	attempt int
	label   string
}
type exchangeFixture struct {
	mu          sync.Mutex
	scenario    int
	next        int
	lines       []wireLine
	seenOK      chan int
	reply       func(int, bool) (goimap.StatusResponseType, goimap.ResponseCode, string)
	connections int
	// withoutIR leaves SASL-IR out of the advertised capabilities.
	withoutIR bool
}

func (f *exchangeFixture) caps() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.withoutIR {
		return "IMAP4rev1 AUTH=XOAUTH2"
	}
	return "IMAP4rev1 SASL-IR AUTH=XOAUTH2"
}

func (f *exchangeFixture) line(attempt int, label string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lines = append(f.lines, wireLine{attempt, label})
}
func (f *exchangeFixture) snapshot() []wireLine {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]wireLine(nil), f.lines...)
}

// answer scripts the reply to each login by its number, in place of the scenario. It runs on the connection's own
// goroutine, so it may also take its time.
func (f *exchangeFixture) answer(reply func(attempt int, inline bool) (goimap.StatusResponseType, goimap.ResponseCode, string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reply = reply
}

// attempts counts the logins the server was sent.
func (f *exchangeFixture) attempts() int {
	count := 0
	for _, line := range f.snapshot() {
		if strings.HasPrefix(line.label, "mode=") {
			count++
		}
	}
	return count
}

// waitForAttempts returns once the server has been sent this many logins.
func (f *exchangeFixture) waitForAttempts(t *testing.T, count int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); f.attempts() < count; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d logins arrived, want %d", f.attempts(), count)
		}
	}
}

// The response chosen by attempt and wire form, never by a secret string.
func (f *exchangeFixture) respond(attempt int, inline bool) (goimap.StatusResponseType, goimap.ResponseCode, string) {
	f.mu.Lock()
	reply := f.reply
	f.mu.Unlock()
	if reply != nil {
		return reply(attempt, inline)
	}
	if f.scenario == wireBad11 {
		if attempt == 1 {
			return goimap.StatusResponseTypeBad, "", "Command Argument Error. 11"
		}
		if !inline {
			// A continuation accepted by this fixture is already the fallback.
			return goimap.StatusResponseTypeOK, "", ""
		}
	}
	if f.scenario == wireAccepted && !inline {
		return goimap.StatusResponseTypeOK, "", ""
	}
	switch f.scenario {
	case wireAccepted, wireNotConnected:
		return goimap.StatusResponseTypeNo, "", "User is authenticated but not connected."
	case wireBad11:
		return goimap.StatusResponseTypeNo, "", "synthetic final rejection"
	case wireExpired:
		return goimap.StatusResponseTypeNo, goimap.ResponseCodeExpired, "User is authenticated but not connected."
	case wireLimit:
		return goimap.StatusResponseTypeNo, goimap.ResponseCodeLimit, "User is authenticated but not connected."
	default:
		return goimap.StatusResponseTypeNo, "", "synthetic authentication rejected"
	}
}

func startOutlookTransfer(t *testing.T, scenario int) (*ConnectConfig, *exchangeFixture) {
	t.Helper()
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	raw, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := tls.NewListener(raw, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	oldDial := directDial
	directDial = func(ctx context.Context, address string, timeout time.Duration) (net.Conn, error) {
		// Exercise the wire locally without a DNS lookup for the fixed public mail host.
		return (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", raw.Addr().String())
	}
	previous := tlsConfigFor
	oldTLS := previous("outlook.office365.com")
	tlsConfigFor = func(host string) *tls.Config {
		cfg := previous(host)
		cfg.RootCAs = oldTLS.RootCAs
		cfg.ServerName = "localhost"
		return cfg
	}
	f := &exchangeFixture{scenario: scenario, seenOK: make(chan int, 4)}
	served := make(chan struct{})
	go func() {
		defer close(served)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-served; directDial, tlsConfigFor = oldDial, previous })
	return &ConnectConfig{Host: "outlook.office365.com", Port: raw.Addr().(*net.TCPAddr).Port, Username: "user@example.invalid",
		TLSMode: "implicit", AuthType: "oauth2", Interactive: true}, f
}

func (f *exchangeFixture) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	write := func(s string) bool { _, err := c.Write([]byte(s)); return err == nil }
	if !write("* OK [CAPABILITY " + f.caps() + "] ready\r\n") {
		return
	}
	f.mu.Lock()
	f.next++
	n := f.next
	f.mu.Unlock()
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return
		}
		switch strings.ToUpper(fields[1]) {
		case "CAPABILITY":
			if !write("* CAPABILITY " + f.caps() + "\r\n" + fields[0] + " OK done\r\n") {
				return
			}
		case "ID", "NOOP":
			if !write(fields[0] + " OK done\r\n") {
				return
			}
		case "LIST":
			if !write("* LIST () \"/\" INBOX\r\n" + fields[0] + " OK done\r\n") {
				return
			}
		case "AUTHENTICATE":
			inline := len(fields) > 3
			wireText := "challenge/continuation"
			if inline {
				wireText = "initial/inline"
			} else if !write("+ \r\n") {
				return
			}
			if !inline {
				response, err := r.ReadString('\n')
				if err != nil {
					return
				}
				line = response
			}
			val := strings.TrimSpace(fields[len(fields)-1])
			if !inline {
				val = strings.TrimSpace(line)
			}
			raw, err := base64.StdEncoding.DecodeString(val)
			if err != nil || string(raw) != "user=user@example.invalid\x01auth=Bearer fixed-test-value\x01\x01" {
				f.line(n, "bad framing or payload")
				return
			}
			f.line(n, wireText)
			f.line(n, fmt.Sprintf("mode=%s", strings.FieldsFunc(wireText, func(r rune) bool { return r == '/' })[len(strings.FieldsFunc(wireText, func(r rune) bool { return r == '/' }))-1]))
			typ, code, text := f.respond(n, inline)
			if typ == goimap.StatusResponseTypeOK {
				f.line(n, "accepted")
				if !write(fields[0] + " OK [CAPABILITY IMAP4rev1 IDLE] accepted\r\n") {
					return
				}
				f.seenOK <- n
				continue
			}
			responseCode := ""
			if code != "" {
				responseCode = " [" + string(code) + "]"
			}
			f.line(n, "reply "+string(typ)+responseCode)
			write(fmt.Sprintf("%s %s%s %s\r\n", fields[0], typ, responseCode, text))
			return
		default:
			f.line(n, "unexpected command "+strings.ToUpper(fields[1]))
			return
		}
	}
}

var _ = context.Canceled

func fixtureTranscript(lines []wireLine) []string {
	out := []string{}
	for _, l := range lines {
		out = append(out, fmt.Sprintf("%d:%s", l.attempt, l.label))
	}
	return out
}
func labelsFor(lines []wireLine) []string {
	var out []string
	for _, l := range lines {
		if l.label != "mode=inline" && l.label != "mode=continuation" {
			out = append(out, fmt.Sprintf("%d:%s", l.attempt, l.label))
		}
	}
	return out
}

// A refused mailbox is asked for a second time only while the person waits (adding it, signing in again). In a sync
// that would double the logins just when Microsoft turns them away. A server that did not understand the first form
// gets the other one in both.
func TestBoundedOutlookExchangeRecords(t *testing.T) {
	scenarios := []struct {
		name        string
		code        int
		interactive bool
		expected    []string
	}{
		{"mailbox, person waiting", wireNotConnected, true, []string{"1:initial/inline", "1:reply NO", "2:challenge/continuation", "2:reply NO"}},
		{"mailbox, in a sync", wireNotConnected, false, []string{"1:initial/inline", "1:reply NO"}},
		{"bad11, person waiting", wireBad11, true, []string{"1:initial/inline", "1:reply BAD", "2:challenge/continuation", "2:accepted"}},
		{"bad11, in a sync", wireBad11, false, []string{"1:initial/inline", "1:reply BAD", "2:challenge/continuation", "2:accepted"}},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			cfg, fixture := startOutlookTransfer(t, sc.code)
			cfg.Interactive = sc.interactive
			session, err := Dial(cfg, "fixed-test-value", nil)
			if (err == nil) != (sc.code == wireBad11) {
				t.Fatalf("unexpected acceptance state: %v", err)
			}
			if session != nil {
				defer session.Close()
			}
			actual := labelsFor(fixture.snapshot())
			if strings.Join(actual, "|") != strings.Join(sc.expected, "|") {
				t.Fatalf("got %q; expected %q; error=%v", actual, sc.expected, err)
			}
		})
	}
}
func TestOutlookUnmatchedRejectionsDoNotReplay(t *testing.T) {
	scenarios := []struct {
		name  string
		code  int
		label string
	}{
		{"expired", wireExpired, "reply NO [EXPIRED]"}, {"limit", wireLimit, "reply NO [LIMIT]"},
		{"ordinary auth rejection", wireAuthFailed, "reply NO"},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			cfg, fixture := startOutlookTransfer(t, sc.code)
			_, err := Dial(cfg, "fixed-test-value", nil)
			if err == nil {
				t.Fatal("the scripted response is not an acceptance")
			}
			actual := labelsFor(fixture.snapshot())
			want := []string{"1:initial/inline", "1:" + sc.label}
			if strings.Join(actual, "|") != strings.Join(want, "|") {
				t.Fatalf("got %q; want %q; error=%v", actual, want, err)
			}
		})
	}
}

// A server without SASL-IR is answered in the continuation form from the
// start, so a refusal there is final: no second connection, no inline label.
func TestOutlookContinuationFirstRefusalIsFinal(t *testing.T) {
	for _, sc := range []struct {
		name  string
		code  int
		label string
	}{
		{"mailbox", wireNotConnected, "reply NO"},
		{"bad11", wireBad11, "reply BAD"},
	} {
		t.Run(sc.name, func(t *testing.T) {
			cfg, fixture := startOutlookTransfer(t, sc.code)
			fixture.mu.Lock()
			fixture.withoutIR = true
			fixture.mu.Unlock()
			_, err := Dial(cfg, "fixed-test-value", nil)
			if err == nil {
				t.Fatal("the scripted response is not an acceptance")
			}
			if strings.Contains(err.Error(), "first=inline") {
				t.Fatalf("a continuation-first refusal is labelled inline: %v", err)
			}
			got := labelsFor(fixture.snapshot())
			want := []string{"1:challenge/continuation", "1:" + sc.label}
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Fatalf("got %q; want %q; error=%v", got, want, err)
			}
		})
	}
}

func TestOutlookContinuationAcceptedReachesExistingAuthHandling(t *testing.T) {
	cfg, fixture := startOutlookTransfer(t, wireAccepted)
	session, err := Dial(cfg, "fixed-test-value", nil)
	if err != nil {
		t.Fatalf("a continuation accepted by the fixture: %v", err)
	}
	defer session.Close()
	seen := labelsFor(fixture.snapshot())
	want := []string{"1:initial/inline", "1:reply NO", "2:challenge/continuation", "2:accepted"}
	if strings.Join(seen, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q; want %q", seen, want)
	}
}

func TestOutlookInlineAndContinuationLimitsAndBad11Shapes(t *testing.T) {
	response := func(code goimap.ResponseCode, text string) *goimap.Error {
		return &goimap.Error{Type: goimap.StatusResponseTypeNo, Code: code, Text: text}
	}
	for _, tc := range []struct {
		name  string
		reply *goimap.Error
		kind  string
	}{
		{"a connection limit without a retry hint must stay throttling", response(goimap.ResponseCodeLimit, "User is authenticated but not connected."), "limited"},
		{"throttle text without a code must not be treated as the mailbox class", response("", "Too many connections. User is authenticated but not connected."), "limited"},
		{"expired precedes the mailbox phrase", response(goimap.ResponseCodeExpired, "User is authenticated but not connected."), "expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, fixture := startOutlookTransfer(t, wireLimit)
			fixture.answer(func(int, bool) (goimap.StatusResponseType, goimap.ResponseCode, string) {
				return tc.reply.Type, tc.reply.Code, tc.reply.Text
			})
			session, err := Dial(cfg, "fixed-test-value", nil)
			if err == nil {
				if session != nil {
					_ = session.Close()
				}
				t.Fatal("a login refusal was accepted")
			}
			actual := labelsFor(fixture.snapshot())
			if len(actual) != 2 || actual[0] != "1:initial/inline" || !strings.HasPrefix(actual[1], "1:reply NO") {
				t.Fatalf("got %q; want one inline attempt; %v", actual, err)
			}
			kind, _ := outlookResult(tc.reply)
			if !strings.HasPrefix(kind, tc.kind) {
				t.Fatalf("classification %q does not start with %q", kind, tc.kind)
			}
		})
	}
}

func shortenOutlookLogins(t *testing.T, turn, login time.Duration) {
	t.Helper()
	previousTurn, previousLogin := outlookTurnLimit, dialTimeout
	outlookTurnLimit, dialTimeout = turn, login
	t.Cleanup(func() { outlookTurnLimit, dialTimeout = previousTurn, previousLogin })
}

// One login at a time goes to Microsoft. While a mailbox gets no answer, the next one waits for its turn; that wait
// used to run on its own clock, so the one hanging mailbox made the healthy ones fail with it.
func TestWaitingForTheSlotDoesNotUseUpTheLogin(t *testing.T) {
	shortenOutlookLogins(t, 500*time.Millisecond, 900*time.Millisecond)
	cfg, fixture := startOutlookTransfer(t, wireAccepted)
	hanging := make(chan struct{})
	defer close(hanging)
	fixture.answer(func(attempt int, _ bool) (goimap.StatusResponseType, goimap.ResponseCode, string) {
		if attempt == 1 {
			<-hanging
		}
		// Later than what the wait leaves of a login's time, well within a whole one.
		time.Sleep(500 * time.Millisecond)
		return goimap.StatusResponseTypeOK, "", ""
	})
	first := make(chan error, 1)
	started := time.Now()
	go func() {
		_, err := Dial(cfg, "fixed-test-value", nil)
		first <- err
	}()
	fixture.waitForAttempts(t, 1)
	session, err := Dial(cfg, "fixed-test-value", nil)
	if err != nil {
		t.Fatalf("the login behind the hanging one: %v", err)
	}
	defer session.Close()
	if waited := time.Since(started); waited < outlookTurnLimit {
		t.Fatalf("the second login did not wait for its turn (%v)", waited)
	}
	// The first kept the whole of its own time as well: handing over its turn did not end it.
	err = <-first
	requireCode(t, err, CodeTimeout)
	if err.Error() != "timeout: login: operation timed out" {
		t.Errorf("err = %v", err)
	}
	if took := time.Since(started); took < dialTimeout {
		t.Errorf("the hanging login was cut after %v", took)
	}
}

// Behind a slow proxy a login may take longer than its turn. It is not cut for that.
func TestASlowLoginOutlivesItsTurn(t *testing.T) {
	shortenOutlookLogins(t, 100*time.Millisecond, 5*time.Second)
	cfg, fixture := startOutlookTransfer(t, wireAccepted)
	fixture.answer(func(int, bool) (goimap.StatusResponseType, goimap.ResponseCode, string) {
		time.Sleep(400 * time.Millisecond)
		return goimap.StatusResponseTypeOK, "", ""
	})
	session, err := Dial(cfg, "fixed-test-value", nil)
	if err != nil {
		t.Fatalf("a login longer than its turn: %v", err)
	}
	session.Close()
}

// The person's own login goes before those of the syncs; one that is given up leaves the queue; a turn ends once,
// however it ends.
func TestOutlookTurnsGoToThePersonFirst(t *testing.T) {
	shortenOutlookLogins(t, time.Minute, time.Minute)
	endFirst, err := waitForOutlookLogin(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	waiting := func() int {
		outlookLogins.Lock()
		defer outlookLogins.Unlock()
		return len(outlookLogins.waiting)
	}
	order := make(chan string, 2)
	var done sync.WaitGroup
	queue := func(name string, interactive bool) {
		before := waiting()
		done.Add(1)
		go func() {
			defer done.Done()
			end, err := waitForOutlookLogin(context.Background(), interactive)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				return
			}
			order <- name
			end()
			end()
		}()
		for waiting() == before {
			time.Sleep(time.Millisecond)
		}
	}
	queue("sync", false)
	gone, giveUp := context.WithCancel(context.Background())
	given := make(chan error, 1)
	go func() {
		_, err := waitForOutlookLogin(gone, true)
		given <- err
	}()
	for waiting() < 2 {
		time.Sleep(time.Millisecond)
	}
	giveUp()
	if err := <-given; err != context.Canceled {
		t.Fatalf("given up: %v", err)
	}
	queue("person", true)
	endFirst()
	done.Wait()
	if first, second := <-order, <-order; first != "person" || second != "sync" {
		t.Fatalf("order = %s, %s", first, second)
	}
	outlookLogins.Lock()
	defer outlookLogins.Unlock()
	if outlookLogins.busy || len(outlookLogins.waiting) != 0 {
		t.Fatal("the queue is not empty after the last login")
	}
}
