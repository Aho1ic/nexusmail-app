package mobilebridge

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// pop3Stub is a minimal POP3 server over implicit TLS on loopback. It records the commands it receives.
type pop3Stub struct {
	listener net.Listener
	password string
	messages []string // raw messages, CRLF lines
	uidls    []string
	// block holds the commands named here until their channel is closed, to test cancellation.
	block   map[string]chan struct{}
	passErr string
	// refuse answers a command with an error, by its whole line ("TOP 2 0").
	refuse map[string]string
	noCAPA bool

	mu       sync.Mutex
	commands []string
}

func startPOP3Stub(t *testing.T, configure func(*pop3Stub)) (*ConnectConfig, *pop3Stub) {
	t.Helper()
	cert := loopbackCertificate(t)
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	stub := &pop3Stub{
		listener: tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}),
		password: "app-password",
		uidls:    []string{"u-1", "u-2", "u-3"},
		messages: []string{
			"From: Ann <ann@example.org>\r\nTo: me@example.org\r\nSubject: first\r\nMessage-ID: <one@example.org>\r\nDate: Mon, 14 Dec 2026 08:00:00 +0000\r\n\r\nbody one\r\n",
			"From: bob@example.org\r\nTo: me@example.org\r\nSubject: second\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\n\r\n.dot line\r\n--x--\r\n",
			"From: carol@example.org\r\nSubject: third\r\n\r\nthree\r\n",
		},
		block: map[string]chan struct{}{},
	}
	if configure != nil {
		configure(stub)
	}
	go stub.serve()
	t.Cleanup(func() { _ = stub.listener.Close() })
	return &ConnectConfig{
		Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "me@example.org", TLSMode: "implicit",
		RootCAPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})),
	}, stub
}

func (p *pop3Stub) recorded() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.commands...)
}

func (p *pop3Stub) serve() {
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			return
		}
		go p.session(conn)
	}
}

func (p *pop3Stub) session(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	write := func(lines ...string) {
		for _, line := range lines {
			_, _ = conn.Write([]byte(line + "\r\n"))
		}
	}
	write("+OK stub ready")
	deleted := map[int]bool{}
	user := ""
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		p.mu.Lock()
		p.commands = append(p.commands, line)
		p.mu.Unlock()
		verb, arg, _ := strings.Cut(line, " ")
		if wait, ok := p.block[verb]; ok {
			<-wait
		}
		if reply, ok := p.refuse[line]; ok {
			write(reply)
			continue
		}
		number, _ := strconv.Atoi(strings.Fields(arg + " x")[0])
		exists := number >= 1 && number <= len(p.messages) && !deleted[number]
		switch verb {
		case "CAPA":
			if p.noCAPA {
				write("-ERR unknown command")
				continue
			}
			write("+OK", "USER", "UIDL", "TOP", "LOGIN-DELAY 300", "EXPIRE NEVER", ".")
		case "USER":
			user = arg
			write("+OK")
		case "PASS":
			switch {
			case p.passErr != "":
				write(p.passErr)
			case user == "me@example.org" && arg == p.password:
				write("+OK")
			default:
				write("-ERR wrong password for " + user)
			}
		case "STAT":
			write("+OK " + strconv.Itoa(len(p.messages)-len(deleted)) + " 999")
		case "UIDL":
			if arg != "" {
				if !exists {
					write("-ERR no such message")
				} else {
					write("+OK " + arg + " " + p.uidls[number-1])
				}
				continue
			}
			write("+OK")
			for i := range p.messages {
				if !deleted[i+1] {
					write(strconv.Itoa(i+1) + " " + p.uidls[i])
				}
			}
			write(".")
		case "LIST":
			write("+OK")
			for i, message := range p.messages {
				if !deleted[i+1] {
					write(strconv.Itoa(i+1) + " " + strconv.Itoa(len(message)))
				}
			}
			write(".")
		case "TOP", "RETR":
			if !exists {
				write("-ERR no such message")
				continue
			}
			message := p.messages[number-1]
			if verb == "TOP" {
				header, _, _ := strings.Cut(message, "\r\n\r\n")
				message = header + "\r\n\r\n"
			}
			write("+OK")
			for _, l := range strings.Split(strings.TrimSuffix(message, "\r\n"), "\r\n") {
				if strings.HasPrefix(l, ".") {
					l = "." + l
				}
				write(l)
			}
			write(".")
		case "DELE":
			deleted[number] = true
			write("+OK")
		case "NOOP":
			write("+OK")
		case "QUIT":
			write("+OK bye")
			return
		default:
			write("-ERR unknown")
		}
	}
}

func TestProbePOP3ReportsCapabilitiesAndReadsNoMail(t *testing.T) {
	config, stub := startPOP3Stub(t, nil)
	raw, err := ProbePOP3(config, stub.password, NewCancelHandle())
	if err != nil {
		t.Fatal(err)
	}
	var caps pop3Capabilities
	if err := json.Unmarshal([]byte(raw), &caps); err != nil {
		t.Fatal(err)
	}
	if !caps.UIDL || !caps.TOP || caps.LoginDelay != 300 || caps.Expire != "NEVER" || caps.Messages != 3 {
		t.Fatalf("capabilities = %+v", caps)
	}
	for _, command := range stub.recorded() {
		if strings.HasPrefix(command, "RETR") || strings.HasPrefix(command, "TOP") || strings.HasPrefix(command, "DELE") {
			t.Fatalf("the probe read or deleted mail: %q", stub.recorded())
		}
	}
	if commands := stub.recorded(); commands[len(commands)-1] != "QUIT" {
		t.Fatalf("the probe did not log out: %q", commands)
	}
}

func TestDialPOP3ClassifiesLoginFailures(t *testing.T) {
	for _, tc := range []struct {
		passErr, code string
	}{
		{"", CodeAuthFailed},
		{"-ERR [IN-USE] locked by another session", CodeTemporary},
		{"-ERR [LOGIN-DELAY] too soon", CodeTemporary},
		{"-ERR [AUTH] bad", CodeAuthFailed},
	} {
		config, _ := startPOP3Stub(t, func(stub *pop3Stub) { stub.passErr = tc.passErr })
		_, err := DialPOP3(config, "not-the-password", nil)
		var bridge *BridgeError
		if !errors.As(err, &bridge) || bridge.Code != tc.code {
			t.Fatalf("%q: err = %v, want %s", tc.passErr, err, tc.code)
		}
		if strings.Contains(bridge.Message, "me@example.org") || strings.Contains(bridge.Message, "locked") {
			t.Fatalf("the message carries the server's words: %q", bridge.Message)
		}
	}
}

func TestDialPOP3RefusesOAuthAndBadConfig(t *testing.T) {
	for _, config := range []*ConnectConfig{
		nil,
		{Host: "pop.example.org", Port: 995, Username: "u", TLSMode: "none"},
		{Host: "pop.example.org", Port: 995, Username: "u", TLSMode: "implicit", AuthType: "oauth2"},
	} {
		var bridge *BridgeError
		if _, err := DialPOP3(config, "p", nil); !errors.As(err, &bridge) || bridge.Code != CodeInvalidArgument {
			t.Errorf("DialPOP3(%+v) = %v, want invalid_argument", config, err)
		}
	}
}

func TestPOP3ListHeadersRetrieveAndDelete(t *testing.T) {
	config, stub := startPOP3Stub(t, nil)
	session, err := DialPOP3(config, stub.password, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	raw, err := session.ListJSON(nil)
	if err != nil {
		t.Fatal(err)
	}
	var listed []struct {
		N    int    `json:"n"`
		UIDL string `json:"uidl"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal([]byte(raw), &listed); err != nil || len(listed) != 3 || listed[1].UIDL != "u-2" {
		t.Fatalf("list = %s, %v", raw, err)
	}

	// The second item names number 3 with message 2's UIDL: it is left out, not shown under the wrong UID.
	raw, err = session.HeadersJSON(`[{"n":1,"uidl":"u-1","uid":1000000001,"size":42},{"n":3,"uidl":"u-2","uid":7},{"n":2,"uidl":"u-2","uid":1000000002}]`, nil)
	if err != nil {
		t.Fatal(err)
	}
	var infos []MessageInfo
	if err := json.Unmarshal([]byte(raw), &infos); err != nil || len(infos) != 2 {
		t.Fatalf("headers = %s, %v", raw, err)
	}
	first, second := infos[0], infos[1]
	if first.UID != 1000000001 || first.Subject != "first" || first.From != "Ann <ann@example.org>" ||
		first.MessageID != "<one@example.org>" || first.SizeBytes != 42 || first.DateMs == 0 || len(first.To) != 1 {
		t.Fatalf("first = %+v", first)
	}
	if second.UID != 1000000002 || !second.HasAttachments {
		t.Fatalf("second = %+v", second)
	}

	destination := filepath.Join(t.TempDir(), "raw", "1000000002.eml")
	written, err := session.RetrieveToFile(2, "u-2", destination, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(destination)
	if err != nil || string(data) != stub.messages[1] || written != int64(len(data)) {
		t.Fatalf("file = %q (%d), %v", data, written, err)
	}
	if info, _ := os.Stat(destination); info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v", info.Mode().Perm())
	}
	if _, err := session.RetrieveToFile(1, "u-2", filepath.Join(t.TempDir(), "x.eml"), nil); bridgeCode(err) != CodeMismatch {
		t.Fatalf("retrieve under a shifted number: %v", err)
	}

	raw, err = session.DeleteJSON(`[{"n":1,"uidl":"u-1"},{"n":3,"uidl":"u-9"}]`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if raw != `{"marked":["u-1"],"missing":["u-9"]}` {
		t.Fatalf("delete = %s", raw)
	}
	if err := session.Quit(nil); err != nil {
		t.Fatal(err)
	}
	commands := stub.recorded()
	joined := strings.Join(commands, "\n")
	if strings.Contains(joined, "DELE 3") || !strings.Contains(joined, "UIDL 1\nDELE 1") || commands[len(commands)-1] != "QUIT" {
		t.Fatalf("commands = %q, want UIDL 1, DELE 1, no DELE 3, and QUIT last", commands)
	}
	if _, err := session.ListJSON(nil); bridgeCode(err) != CodeNetwork {
		t.Fatalf("a quit session still answered: %v", err)
	}
}

// A header without a usable Date takes the time its last server received it; the Received line on top is that server's.
// The app goes by that time to know a mail again that it had over IMAP, so it is given beside the Date.
func TestPOP3HeadersFallBackToTheReceivedDate(t *testing.T) {
	received := "Received: from mx.example.org by pop.example.org\r\n\twith ESMTP id 1; Tue, 22 Dec 2026 10:00:00 +0800 (CST)\r\n" +
		"Received: from printer by mx.example.org; Mon, 21 Dec 2026 09:00:00 +0800\r\n"
	rest := "From: printer@example.org\r\nSubject: scan\r\n"
	config, stub := startPOP3Stub(t, func(stub *pop3Stub) {
		stub.uidls = []string{"u-1", "u-2", "u-3", "u-4", "u-5"}
		stub.messages = []string{
			received + rest + "\r\nx\r\n",
			received + rest + "Date: 2026-12-22 10:00:00\r\n\r\nx\r\n",
			received + rest + "Date: Mon, 14 Dec 2026 08:00:00 +0000\r\n\r\nx\r\n",
			rest + "\r\nx\r\n",
			rest + "Date: Mon, 14 Dec 2026 08:00:00 +0000\r\n\r\nx\r\n",
		}
	})
	session, err := DialPOP3(config, stub.password, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	raw, err := session.HeadersJSON(`[{"n":1,"uidl":"u-1"},{"n":2,"uidl":"u-2"},{"n":3,"uidl":"u-3"},{"n":4,"uidl":"u-4"},{"n":5,"uidl":"u-5"}]`, nil)
	if err != nil {
		t.Fatal(err)
	}
	var infos []MessageInfo
	if err := json.Unmarshal([]byte(raw), &infos); err != nil || len(infos) != 5 {
		t.Fatalf("headers = %s, %v", raw, err)
	}
	arrived := time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC).UnixMilli()
	written := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC).UnixMilli()
	for i, want := range []struct{ date, arrived int64 }{{arrived, arrived}, {arrived, arrived}, {written, arrived}, {0, 0}, {written, written}} {
		if infos[i].DateMs != want.date || infos[i].ArrivedMs != want.arrived {
			t.Errorf("message %d: DateMs = %d, ArrivedMs = %d, want %v", i+1, infos[i].DateMs, infos[i].ArrivedMs, want)
		}
	}
}

// One message the server will not give, or not delete, stands in the way of no other.
func TestPOP3RefusedMessageStandsAlone(t *testing.T) {
	for _, noCAPA := range []bool{false, true} {
		config, stub := startPOP3Stub(t, func(stub *pop3Stub) {
			stub.noCAPA = noCAPA
			stub.refuse = map[string]string{
				"TOP 2 0": "-ERR message is damaged", "RETR 2": "-ERR message is damaged", "DELE 1": "-ERR [SYS/PERM] read-only", "DELE 2": "-ERR [SYS/TEMP] later",
			}
		})
		session, err := DialPOP3(config, stub.password, nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := session.HeadersJSON(`[{"n":1,"uidl":"u-1","uid":11},{"n":2,"uidl":"u-2","uid":12,"size":7},{"n":3,"uidl":"u-3","uid":13}]`, nil)
		if err != nil {
			t.Fatal(err)
		}
		var infos []MessageInfo
		if err := json.Unmarshal([]byte(raw), &infos); err != nil || len(infos) != 3 {
			t.Fatalf("headers = %s, %v", raw, err)
		}
		if refused := infos[1]; refused.UID != 12 || refused.SizeBytes != 7 || refused.Subject+refused.From+refused.MessageID != "" || infos[2].Subject != "third" {
			t.Fatalf("headers = %+v", infos)
		}
		if _, err := session.RetrieveToFile(2, "u-2", filepath.Join(t.TempDir(), "x.eml"), nil); bridgeCode(err) != CodeRefused {
			t.Fatalf("retrieve = %v", err)
		}
		raw, err = session.DeleteJSON(`[{"n":1,"uidl":"u-1"},{"n":2,"uidl":"u-2"},{"n":3,"uidl":"u-3"}]`, nil)
		if err != nil || raw != `{"marked":["u-3"],"missing":[]}` {
			t.Fatalf("delete = %s, %v", raw, err)
		}
		if err := session.Quit(nil); err != nil {
			t.Fatal(err)
		}
	}
}

// A server without CAPA that refuses the first TOP may not have the command at all.
func TestPOP3WithoutTopIsUnsupported(t *testing.T) {
	config, stub := startPOP3Stub(t, func(stub *pop3Stub) {
		stub.noCAPA = true
		stub.refuse = map[string]string{"TOP 1 0": "-ERR unknown command"}
	})
	session, err := DialPOP3(config, stub.password, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if _, err := session.HeadersJSON(`[{"n":1,"uidl":"u-1","uid":11}]`, nil); bridgeCode(err) != CodeUnsupported {
		t.Fatalf("headers = %v", err)
	}
}

func TestPOP3CloseDeletesNothing(t *testing.T) {
	config, stub := startPOP3Stub(t, nil)
	session, err := DialPOP3(config, stub.password, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.DeleteJSON(`[{"n":1,"uidl":"u-1"}]`, nil); err != nil {
		t.Fatal(err)
	}
	_ = session.Close()
	_ = session.Close()
	time.Sleep(50 * time.Millisecond)
	for _, command := range stub.recorded() {
		if command == "QUIT" {
			t.Fatal("Close sent QUIT, which commits the deletion")
		}
	}
}

func TestPOP3CancelInterruptsCommand(t *testing.T) {
	release := make(chan struct{})
	config, stub := startPOP3Stub(t, func(stub *pop3Stub) { stub.block["LIST"] = release })
	t.Cleanup(func() { close(release) })
	session, err := DialPOP3(config, stub.password, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	handle := NewCancelHandle()
	done := make(chan error, 1)
	go func() {
		_, err := session.ListJSON(handle)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	handle.Cancel()
	select {
	case err := <-done:
		if bridgeCode(err) != CodeCanceled {
			t.Fatalf("err = %v, want canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelling the handle did not end the command")
	}
}

func TestPOP3RejectsMalformedItems(t *testing.T) {
	config, stub := startPOP3Stub(t, nil)
	session, err := DialPOP3(config, stub.password, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for _, items := range []string{`nope`, `[{"n":0,"uidl":"u-1"}]`, `[{"n":1,"uidl":""}]`} {
		if _, err := session.DeleteJSON(items, nil); bridgeCode(err) != CodeInvalidArgument {
			t.Errorf("DeleteJSON(%s) = %v", items, err)
		}
	}
	if _, err := session.RetrieveToFile(1, "u-1", "relative.eml", nil); bridgeCode(err) != CodeInvalidArgument {
		t.Errorf("relative destination accepted: %v", err)
	}
}

func bridgeCode(err error) string {
	var bridge *BridgeError
	if errors.As(err, &bridge) {
		return bridge.Code
	}
	return ""
}
