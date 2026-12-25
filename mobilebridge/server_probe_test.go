package mobilebridge

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"math/big"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// namedCertificate is a self-signed certificate for the given names, trusted for the test.
func namedCertificate(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: names[0]},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true,
		DNSNames: names,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	trustLoopbackCertificate(t, certificate)
	return certificate
}

// greetingServer answers each connection with a greeting, over TLS from the start or after the protocol's STARTTLS.
func greetingServer(t *testing.T, certificate tls.Certificate, protocol, security, greeting string) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	config := &tls.Config{Certificates: []tls.Certificate{certificate}}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				if security == "tls" {
					secure := tls.Server(conn, config)
					_, _ = secure.Write([]byte(greeting + "\r\n"))
					_, _ = bufio.NewReader(secure).ReadString('\n')
					return
				}
				_, _ = conn.Write([]byte(greeting + "\r\n"))
				reader := bufio.NewReader(conn)
				line, _ := reader.ReadString('\n')
				switch {
				case strings.HasPrefix(line, "EHLO"):
					_, _ = conn.Write([]byte("250-localhost\r\n250 STARTTLS\r\n"))
					_, _ = reader.ReadString('\n')
					_, _ = conn.Write([]byte("220 go ahead\r\n"))
				case strings.HasPrefix(line, "a STARTTLS"):
					_, _ = conn.Write([]byte("a OK begin TLS\r\n"))
				case strings.HasPrefix(line, "STLS"):
					_, _ = conn.Write([]byte("+OK begin TLS\r\n"))
				default:
					return
				}
				secure := tls.Server(conn, config)
				_ = secure.Handshake()
				_, _ = bufio.NewReader(secure).ReadString('\n')
			}()
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

func probeServers(t *testing.T, requests ...serverProbeRequest) []serverProbeResult {
	t.Helper()
	previous := probeableHost
	probeableHost = func(host string) bool { return host == "localhost" || previous(host) }
	t.Cleanup(func() { probeableHost = previous })
	data, _ := json.Marshal(requests)
	raw, err := ProbeMailServersJSON(string(data), nil)
	if err != nil {
		t.Fatal(err)
	}
	var results []serverProbeResult
	if err := json.Unmarshal([]byte(raw), &results); err != nil {
		t.Fatal(err)
	}
	if len(results) != len(requests) {
		t.Fatalf("results = %d, want %d", len(results), len(requests))
	}
	return results
}

func TestProbeVerifiesTheCertificateAndTheGreeting(t *testing.T) {
	good := namedCertificate(t, "localhost")
	imaps := greetingServer(t, good, "imap", "tls", "* OK Coremail System IMap Server Ready(lab)")
	submission := greetingServer(t, good, "smtp", "starttls", "220-mail.lab ESMTP\r\n220 ready")
	pop3 := greetingServer(t, good, "pop3", "starttls", "+OK POP3 ready")
	results := probeServers(t,
		serverProbeRequest{Host: "localhost", Port: imaps, Protocol: "imap", Security: "tls"},
		serverProbeRequest{Host: "localhost", Port: submission, Protocol: "smtp", Security: "starttls"},
		serverProbeRequest{Host: "localhost", Port: pop3, Protocol: "pop3", Security: "starttls"},
	)
	for _, result := range results {
		if result.Status != "verified" {
			t.Errorf("%s %d = %s, want verified", result.Protocol, result.Port, result.Status)
		}
	}
	if !results[0].Coremail || results[1].Coremail {
		t.Errorf("coremail = %v, %v", results[0].Coremail, results[1].Coremail)
	}
}

func TestProbeReportsTheNamesOfACertificateForAnotherHost(t *testing.T) {
	other := namedCertificate(t, "imap.hosted.example", "*.hosted.example")
	port := greetingServer(t, other, "imap", "tls", "* OK ready")
	result := probeServers(t, serverProbeRequest{Host: "localhost", Port: port, Protocol: "imap", Security: "tls"})[0]
	if result.Status != "certificate" {
		t.Fatalf("status = %s", result.Status)
	}
	if strings.Join(result.Names, ",") != "imap.hosted.example,*.hosted.example" {
		t.Fatalf("names = %v", result.Names)
	}
}

func TestProbeTellsAnotherProtocolFromSilence(t *testing.T) {
	good := namedCertificate(t, "localhost")
	// An SMTP server on the port asked for IMAP.
	smtp := greetingServer(t, good, "smtp", "starttls", "220 ready")
	// A port nothing listens on.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	results := probeServers(t,
		serverProbeRequest{Host: "localhost", Port: smtp, Protocol: "imap", Security: "starttls"},
		serverProbeRequest{Host: "localhost", Port: closed, Protocol: "imap", Security: "tls"},
	)
	if results[0].Status != "wrong_protocol" || results[1].Status != "unreachable" {
		t.Fatalf("results = %+v", results)
	}
}

func TestProbeRefusesWhatIsNotAServer(t *testing.T) {
	for _, request := range []string{
		`[{"host":"1.2.3.4","port":993,"protocol":"imap","security":"tls"}]`,
		`[{"host":"imap.example.org","port":0,"protocol":"imap","security":"tls"}]`,
		`[{"host":"imap.example.org","port":993,"protocol":"http","security":"tls"}]`,
		`[{"host":"imap.example.org","port":993,"protocol":"imap","security":"none"}]`,
		`{"host":"imap.example.org"}`,
	} {
		if _, err := ProbeMailServersJSON(request, nil); err == nil {
			t.Errorf("accepted %s", request)
		}
	}
	many := make([]serverProbeRequest, serverProbeMax+1)
	for i := range many {
		many[i] = serverProbeRequest{Host: "imap" + strconv.Itoa(i) + ".example.org", Port: 993, Protocol: "imap", Security: "tls"}
	}
	data, _ := json.Marshal(many)
	if _, err := ProbeMailServersJSON(string(data), nil); err == nil {
		t.Error("accepted too many servers")
	}
}
