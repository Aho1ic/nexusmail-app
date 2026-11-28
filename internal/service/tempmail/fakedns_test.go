//go:build sqlite_fts5

package tempmail

import (
	"net"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// serveDNS answers MX and A queries from the given tables over UDP on loopback and
// returns its address. A name in neither table is NXDOMAIN, which is what the
// verifier counts as a hard failure.
func serveDNS(t *testing.T, mx map[string][]string, a map[string][]string) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			var parser dnsmessage.Parser
			header, err := parser.Start(buf[:n])
			if err != nil {
				continue
			}
			question, err := parser.Question()
			if err != nil {
				continue
			}
			name := strings.TrimSuffix(strings.ToLower(question.Name.String()), ".")
			_, knownMX := mx[name]
			_, knownA := a[name]
			rcode := dnsmessage.RCodeSuccess
			if !knownMX && !knownA {
				rcode = dnsmessage.RCodeNameError
			}
			builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
				ID: header.ID, Response: true, Authoritative: true, RecursionAvailable: true, RCode: rcode,
			})
			_ = builder.StartQuestions()
			_ = builder.Question(question)
			_ = builder.StartAnswers()
			answer := dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: 60}
			switch question.Type {
			case dnsmessage.TypeMX:
				for _, host := range mx[name] {
					_ = builder.MXResource(answer, dnsmessage.MXResource{Pref: 10, MX: dnsmessage.MustNewName(host + ".")})
				}
			case dnsmessage.TypeA:
				for _, ip := range a[name] {
					var v4 [4]byte
					copy(v4[:], net.ParseIP(ip).To4())
					_ = builder.AResource(answer, dnsmessage.AResource{A: v4})
				}
			}
			reply, err := builder.Finish()
			if err != nil {
				continue
			}
			_, _ = conn.WriteTo(reply, from)
		}
	}()
	return conn.LocalAddr().String()
}
