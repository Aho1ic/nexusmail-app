package mobilebridge

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// filingServer speaks just enough IMAP to be told where a copy may be refused or the connection lost, which the library's own server
// cannot be: it takes a message before it says no.
type filingServer struct {
	// refuseOpened answers APPEND with NO once a mailbox was opened on the connection, before it takes the message.
	refuseOpened bool
	// refuseAll does so always, dropAfter ends the connection once the message is in, for as many as it says.
	refuseAll bool
	dropAfter int
	// dropLook ends the connection when a mailbox is opened.
	dropLook bool
	// answers is what it says to each APPEND once it has the message, in turn: "" takes it.
	answers []string
	// heads are the lines the appends came with.
	heads []string

	mu     sync.Mutex
	filed  []string
	logins int
}

var literal = regexp.MustCompile(`\{(\d+)\}$`)

func (s *filingServer) config(t *testing.T) *ConnectConfig {
	t.Helper()
	cert := loopbackCertificate(t)
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return &ConnectConfig{Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "sender@example.test", TLSMode: "implicit",
		RootCAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))}
}

func (s *filingServer) serve(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	say := func(format string, values ...any) { fmt.Fprintf(conn, format+"\r\n", values...) }
	say("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] ready")
	opened := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		tag, rest, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		verb := strings.ToUpper(rest)
		switch {
		case strings.HasPrefix(verb, "CAPABILITY"):
			say("* CAPABILITY IMAP4rev1 AUTH=PLAIN")
		case strings.HasPrefix(verb, "LOGIN"), strings.HasPrefix(verb, "AUTHENTICATE"):
			if strings.HasPrefix(verb, "AUTHENTICATE") && len(strings.Fields(rest)) == 2 {
				say("+ ")
				if _, err := reader.ReadString('\n'); err != nil {
					return
				}
			}
			s.mu.Lock()
			s.logins++
			s.mu.Unlock()
		case strings.HasPrefix(verb, "LIST"):
			say(`* LIST () "/" "INBOX"`)
			say(`* LIST () "/" "Sent Messages"`)
		case strings.HasPrefix(verb, "EXAMINE"), strings.HasPrefix(verb, "SELECT"):
			if s.dropLook {
				return
			}
			opened = true
			s.mu.Lock()
			say("* %d EXISTS", len(s.filed))
			s.mu.Unlock()
			say("* OK [UIDVALIDITY 7] ok")
		case strings.HasPrefix(verb, "UID SEARCH"):
			s.mu.Lock()
			uids := ""
			for i := range s.filed {
				uids += " " + strconv.Itoa(i+1)
			}
			s.mu.Unlock()
			say("* SEARCH%s", uids)
		case strings.HasPrefix(verb, "UID FETCH"):
			s.mu.Lock()
			for i, message := range s.filed {
				head, _, _ := strings.Cut(message, "\r\n\r\n")
				head += "\r\n\r\n"
				say("* %d FETCH (UID %d FLAGS (\\Seen) BODY[HEADER] {%d}\r\n%s)", i+1, i+1, len(head), head)
			}
			s.mu.Unlock()
		case strings.HasPrefix(verb, "APPEND"):
			s.mu.Lock()
			refuses := s.refuseAll || s.refuseOpened && opened
			s.mu.Unlock()
			if refuses {
				say("%s NO [READ-ONLY] DO_NOT_EXPOSE", tag)
				continue
			}
			size, _ := strconv.Atoi(literal.FindStringSubmatch(rest)[1])
			say("+ go on")
			message := make([]byte, size)
			if _, err := io.ReadFull(reader, message); err != nil {
				return
			}
			if _, err := reader.ReadString('\n'); err != nil {
				return
			}
			s.mu.Lock()
			s.heads = append(s.heads, rest)
			if len(s.answers) > 0 {
				answer := s.answers[0]
				s.answers = s.answers[1:]
				if answer != "" {
					s.mu.Unlock()
					say("%s %s", tag, answer)
					continue
				}
			}
			s.filed = append(s.filed, string(message))
			lost := s.dropAfter > 0
			s.dropAfter--
			s.mu.Unlock()
			if lost {
				return
			}
		case strings.HasPrefix(verb, "LOGOUT"):
			return
		}
		say("%s OK done", tag)
	}
}

// A server that takes nothing into a mailbox it has opened read-only gets the copy over another connection; what became of each try is
// told, and nothing the server said.
func TestACopyIsFiledWhereALookCostsTheWriting(t *testing.T) {
	for name, test := range map[string]struct {
		server *filingServer
		filing string
		logins int
	}{
		"as it should":                    {&filingServer{}, "", 1},
		"refused after the look":          {&filingServer{refuseOpened: true}, "refused-no-read-only,ok", 2},
		"no look possible":                {&filingServer{dropLook: true}, "look,ok", 2},
		"filed, and the answer was lost":  {&filingServer{dropAfter: 1}, "lost,there", 2},
		"filed where a look costs, twice": {&filingServer{refuseOpened: true, dropAfter: 1}, "refused-no-read-only,lost,there", 3},
	} {
		t.Run(name, func(t *testing.T) {
			server := test.server
			result, encoded := submitFixture(t, submissionSMTP(t, &submissionSMTPBackend{}, "implicit"), server.config(t), false, outgoingFixture(), nil)
			if result.Outcome != "sent" || result.SentArchiveFailed || result.Stage != "" || result.Filing != test.filing {
				t.Fatalf("%s", encoded)
			}
			server.mu.Lock()
			defer server.mu.Unlock()
			if len(server.filed) != 1 || server.logins != test.logins {
				t.Fatalf("%d copies over %d connections, want 1 over %d", len(server.filed), server.logins, test.logins)
			}
		})
	}
}

func TestARefusedCopyIsToldAndCanBeFiledLater(t *testing.T) {
	server := &filingServer{refuseAll: true}
	config := server.config(t)
	backend := &submissionSMTPBackend{}
	result, encoded := submitFixture(t, submissionSMTP(t, backend, "implicit"), config, false, outgoingFixture(), nil)
	if result.Outcome != "sent" || !result.SentArchiveFailed || result.Stage != "sent-archive" || result.Filing != "refused-no-read-only,refused-no-read-only" {
		t.Fatalf("%s", encoded)
	}
	if strings.Contains(encoded, "DO_NOT_EXPOSE") {
		t.Fatal("what the server said leaked")
	}
	message, err := json.Marshal(outgoingFixture())
	if err != nil {
		t.Fatal(err)
	}
	sent := time.Date(2026, 12, 30, 3, 13, 42, 0, time.UTC)
	file := func() (filed struct {
		Filed  bool
		Filing string
	}) {
		answer, err := FileSent(config, "secret", string(message), sent.UnixMilli(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(answer), &filed); err != nil {
			t.Fatal(err)
		}
		return filed
	}
	if got := file(); got.Filed || got.Filing == "" {
		t.Fatalf("%+v", got)
	}
	server.mu.Lock()
	server.refuseAll, server.refuseOpened = false, true
	server.mu.Unlock()
	if got := file(); !got.Filed || got.Filing != "refused-no-read-only,ok" {
		t.Fatalf("%+v", got)
	}
	// Again finds it there, and leaves it at one.
	if got := file(); !got.Filed || got.Filing != "" {
		t.Fatalf("%+v", got)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.filed) != 1 {
		t.Fatalf("%d copies", len(server.filed))
	}
	copy := server.filed[0]
	if !strings.HasPrefix(copy, "Bcc: <private-bcc@example.test>\r\n") || !strings.Contains(copy, "Message-ID: <stable-id@example.test>\r\n") {
		t.Fatalf("not the copy of what was sent:\n%s", copy)
	}
	if want := "Date: " + sent.Local().Format(time.RFC1123Z) + "\r\n"; !strings.Contains(copy, want) {
		t.Fatalf("dated otherwise than %q:\n%s", want, copy)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.recipients) != 3 {
		t.Fatalf("filing sent something: %v", backend.recipients)
	}
}
