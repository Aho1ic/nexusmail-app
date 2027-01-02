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

// quotaSession is a session with a server that answers GETQUOTAROOT with these lines, and records the commands it was sent.
func quotaSession(t *testing.T, caps string, answer ...string) (*Session, func() []string) {
	t.Helper()
	cert := loopbackCertificate(t)
	trustLoopbackCertificate(t, cert)
	listener, err := tls.Listen("tcp", "localhost:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var commands []string
	var wg sync.WaitGroup
	t.Cleanup(func() { _ = listener.Close(); wg.Wait() })
	wg.Add(1)
	go func() {
		defer wg.Done()
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		write := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
		write("* OK [CAPABILITY " + caps + "] ready")
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			tag, command := fields[0], strings.ToUpper(fields[1])
			mu.Lock()
			commands = append(commands, command)
			mu.Unlock()
			switch command {
			case "CAPABILITY":
				write("* CAPABILITY " + caps)
				write(tag + " OK done")
			case "GETQUOTAROOT":
				for _, line := range answer {
					if line == "NO" {
						tag += " NO"
						continue
					}
					write(line)
				}
				if !strings.HasSuffix(tag, " NO") {
					tag += " OK"
				}
				write(tag + " done")
			case "LOGOUT":
				write("* BYE")
				write(tag + " OK done")
				return
			default:
				write(tag + " OK done")
			}
		}
	}()
	session, err := Dial(&ConnectConfig{Host: "localhost", Port: listener.Addr().(*net.TCPAddr).Port, Username: "user", TLSMode: "implicit"}, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(commands)
	}
}

func TestQuotaJSON(t *testing.T) {
	for name, test := range map[string]struct {
		answer []string
		want   string
	}{
		"bytes, though the server counts in units of 1024": {
			[]string{`* QUOTAROOT INBOX ""`, `* QUOTA "" (STORAGE 4823449 5242880)`}, `{"used":4939211776,"limit":5368709120}`,
		},
		"the fuller of two": {
			[]string{`* QUOTAROOT INBOX user org`, `* QUOTA user (STORAGE 10 100 MESSAGE 5 10)`, `* QUOTA org (STORAGE 90 100)`}, `{"used":92160,"limit":102400}`,
		},
		"no root, no limit":        {[]string{`* QUOTAROOT INBOX`}, `{}`},
		"messages are not counted": {[]string{`* QUOTAROOT INBOX ""`, `* QUOTA "" (MESSAGE 5 10)`}, `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			session, _ := quotaSession(t, "IMAP4rev1 QUOTA", test.answer...)
			got, err := session.QuotaJSON()
			if err != nil || got != test.want {
				t.Fatalf("got %s, %v, want %s", got, err, test.want)
			}
		})
	}
}

func TestQuotaIsNotAskedForWhereItIsNotOffered(t *testing.T) {
	session, commands := quotaSession(t, "IMAP4rev1")
	if got, err := session.QuotaJSON(); err != nil || got != "{}" {
		t.Fatalf("got %s, %v", got, err)
	}
	if slices.Contains(commands(), "GETQUOTAROOT") {
		t.Fatal("the server was asked all the same")
	}
}

func TestARefusedQuotaIsAnError(t *testing.T) {
	session, _ := quotaSession(t, "IMAP4rev1 QUOTA", "NO")
	if got, err := session.QuotaJSON(); err == nil {
		t.Fatalf("got %s, want an error", got)
	}
}
