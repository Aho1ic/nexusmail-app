package mobilebridge

import (
	"bufio"
	"crypto/tls"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
)

// neteaseIMAPServer answers like 163 and 126: it advertises ID (when told to), and refuses SELECT with "Unsafe Login"
// until the client has sent one. It is a raw server because go-imap's server does not implement ID. It records each
// command the client sent, by name, in order.
type neteaseIMAPServer struct {
	mu       sync.Mutex
	commands []string
	idLine   string
	// refusesLogin answers LOGIN as NetEase does for a wrong code, and for a mailbox whose IMAP is switched off.
	refusesLogin bool
}

func (s *neteaseIMAPServer) refuseLogin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusesLogin = true
}

func (s *neteaseIMAPServer) loginReply() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refusesLogin {
		return " NO LOGIN Login error or password error"
	}
	return " OK LOGIN completed"
}

func (s *neteaseIMAPServer) record(command, line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands = append(s.commands, command)
	if command == "ID" {
		s.idLine = line
	}
}

func (s *neteaseIMAPServer) seen() ([]string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...), s.idLine
}

func startNeteaseIMAPServer(t *testing.T, advertisesID, refusesID bool) (*ConnectConfig, *neteaseIMAPServer) {
	t.Helper()
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	server := &neteaseIMAPServer{}
	caps := "IMAP4rev1"
	if advertisesID {
		caps += " ID"
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { _ = listener.Close(); wg.Wait() })
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(conn net.Conn) {
				defer wg.Done()
				defer conn.Close()
				reader := bufio.NewReader(conn)
				write := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
				write("* OK [CAPABILITY " + caps + "] NetEase IMAP4rev1 Server ready")
				identified := false
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					fields := strings.Fields(strings.TrimSpace(line))
					if len(fields) < 2 {
						continue
					}
					tag, command := fields[0], strings.ToUpper(fields[1])
					server.record(command, line)
					switch command {
					case "CAPABILITY":
						write("* CAPABILITY " + caps)
						write(tag + " OK CAPABILITY completed")
					case "LOGIN":
						write(tag + server.loginReply())
					case "ID":
						if refusesID {
							write(tag + " NO ID not allowed")
							continue
						}
						identified = true
						write(`* ID ("name" "Coremail Imap" "vendor" "Mailtech")`)
						write(tag + " OK ID completed")
					case "SELECT", "EXAMINE":
						if !identified {
							write(tag + " NO SELECT Unsafe Login. Please contact kefu@188.com for help")
							continue
						}
						write("* 0 EXISTS")
						write("* OK [UIDVALIDITY 1] UIDs valid")
						write(tag + " OK [READ-WRITE] SELECT completed")
					case "LOGOUT":
						write("* BYE logging out")
						write(tag + " OK LOGOUT completed")
						return
					default:
						write(tag + " OK completed")
					}
				}
			}(conn)
		}
	}()
	return &ConnectConfig{
		Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "user@163.com", TLSMode: "implicit",
	}, server
}

// 163 and 126 refuse SELECT ("Unsafe Login") from a client that has not sent ID; the app's engine identifies itself
// right after login, before anything selects a mailbox.
func TestDialIdentifiesItselfToServersThatAskForID(t *testing.T) {
	config, server := startNeteaseIMAPServer(t, true, false)
	session, err := Dial(config, "authorization-code", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer session.Close()
	commands, idLine := server.seen()
	login, id := -1, -1
	for i, command := range commands {
		switch command {
		case "LOGIN":
			login = i
		case "ID":
			id = i
		}
	}
	if login < 0 || id < 0 || id < login {
		t.Fatalf("want LOGIN then ID, got %v", commands)
	}
	if !strings.Contains(idLine, `"name" "NexusMail"`) || !strings.Contains(idLine, `"vendor" "NexusMail"`) {
		t.Errorf("ID does not name the client: %q", idLine)
	}
	if strings.Contains(idLine, "authorization-code") || strings.Contains(idLine, "user@163.com") {
		t.Errorf("ID carries account data: %q", idLine)
	}
}

// ID is a courtesy: a server that does not advertise it is not sent one, and one that refuses it still signs in.
func TestDialSignsInWithoutIDWhereItIsNotOffered(t *testing.T) {
	config, server := startNeteaseIMAPServer(t, false, false)
	session, err := Dial(config, "authorization-code", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	session.Close()
	if commands, _ := server.seen(); slices.Contains(commands, "ID") {
		t.Errorf("ID sent to a server that does not offer it: %v", commands)
	}

	config, _ = startNeteaseIMAPServer(t, true, true)
	session, err = Dial(config, "authorization-code", nil)
	if err != nil {
		t.Fatalf("a refused ID failed the sign-in: %v", err)
	}
	session.Close()
}

// NetEase refuses a login without a response code; it is still a refused password, unlike the "Unsafe Login" it
// answers SELECT with, which no other password would change.
func TestNeteaseRefusalsAreToldApart(t *testing.T) {
	config, server := startNeteaseIMAPServer(t, true, true)
	session, err := Dial(config, "authorization-code", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer session.Close()
	_, err = session.SelectFolderJSON("INBOX")
	requireCode(t, err, CodeProtocol)

	server.refuseLogin()
	_, err = Dial(config, "authorization-code", nil)
	requireCode(t, err, CodeAuthFailed)
	if !strings.Contains(err.Error(), ": login: ") {
		t.Errorf("err = %v, want the login named", err)
	}
}
