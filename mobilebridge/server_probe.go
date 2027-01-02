package mobilebridge

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"nexusmail/internal/mailcore/smtpclient"
)

// serverProbeRequest is one candidate server the app's discovery wants checked.
type serverProbeRequest struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Protocol string `json:"protocol"` // imap, smtp or pop3
	Security string `json:"security"` // tls (implicit) or starttls
}

// serverProbeResult is what one check found. Status is one of:
//   - verified: it greets as the protocol over TLS, with a certificate valid for its name;
//   - certificate: TLS works but the certificate is not valid for the name (Names lists the ones it is for, when
//     that is the problem) or not trusted;
//   - outdated: verified, but only over TLS older than 1.2, which a real connection refuses;
//   - wrong_protocol: something answered, but not this protocol (or it would not start TLS);
//   - unreachable: no connection, or no answer in time.
type serverProbeResult struct {
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Protocol string   `json:"protocol"`
	Security string   `json:"security"`
	Status   string   `json:"status"`
	Names    []string `json:"names,omitempty"`
	// Coremail is set when the greeting names Coremail, the server many Chinese schools and companies run.
	Coremail bool `json:"coremail,omitempty"`
}

const (
	serverProbeTimeout  = 8 * time.Second
	serverProbeDial     = 3 * time.Second
	serverProbeMaxLines = 64
	serverProbeMax      = 24
)

// ProbeMailServersJSON checks candidate mail servers for the app's discovery, all at once: it connects (through the
// app's proxy when one is set), starts TLS, checks the certificate against the host name, and reads the greeting. It
// never logs in and sends nothing but the commands that start TLS (and EHLO for SMTP). The certificate is checked by
// hand rather than left to the handshake, so that a certificate for other names can be reported with those names: a
// domain's `imap.` alias for a hosted service, say, whose real name the app then tries. Nothing is sent over a
// connection whose certificate failed. The request is a JSON list of serverProbeRequest; the answer lists a result
// for each, in order. The servers' own text is never returned.
func ProbeMailServersJSON(requestJSON string, handle *CancelHandle) (string, error) {
	var requests []serverProbeRequest
	if err := json.Unmarshal([]byte(requestJSON), &requests); err != nil {
		return "", newError(CodeInvalidArgument, "probe request is not a list of servers")
	}
	if len(requests) > serverProbeMax {
		return "", newError(CodeInvalidArgument, "too many servers to probe")
	}
	for i := range requests {
		request := &requests[i]
		request.Host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(request.Host), "."))
		if len(request.Host) > 253 || !probeableHost(request.Host) || request.Port < 1 || request.Port > 65535 ||
			(request.Protocol != "imap" && request.Protocol != "smtp" && request.Protocol != "pop3") ||
			(request.Security != "tls" && request.Security != "starttls") {
			return "", newError(CodeInvalidArgument, "not a server to probe")
		}
	}
	base := context.Background()
	if handle != nil {
		base = handle.ctx
	}
	ctx, cancel := context.WithTimeout(base, serverProbeTimeout)
	defer cancel()
	results := make([]serverProbeResult, len(requests))
	var group sync.WaitGroup
	for i, request := range requests {
		group.Add(1)
		go func() {
			defer group.Done()
			results[i] = probeOneServer(ctx, request)
		}()
	}
	group.Wait()
	data, err := json.Marshal(results)
	if err != nil {
		return "", newError(CodeInternal, "encode probe results")
	}
	return string(data), nil
}

// probeableHost says whether a name may be probed: a domain name, never an address or a bare name (tests let
// "localhost" through).
var probeableHost = func(host string) bool { return mailDomainPattern.MatchString(host) }

func probeOneServer(ctx context.Context, request serverProbeRequest) serverProbeResult {
	result := serverProbeResult{Host: request.Host, Port: request.Port, Protocol: request.Protocol, Security: request.Security, Status: "unreachable"}
	raw, err := mailDial(ctx, net.JoinHostPort(request.Host, strconv.Itoa(request.Port)), serverProbeDial)
	if err != nil {
		return result
	}
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	_ = raw.SetDeadline(time.Now().Add(serverProbeTimeout))

	if request.Security == "starttls" {
		reader := bufio.NewReader(raw)
		greeting, ok := readProbeGreeting(reader, request.Protocol)
		if !ok {
			result.Status = wrongOrSilent(ctx)
			return result
		}
		result.Coremail = mentionsCoremail(greeting)
		if !probeStartTLS(raw, reader, request.Protocol) {
			result.Status = wrongOrSilent(ctx)
			return result
		}
	}

	config := tlsConfigFor(request.Host)
	roots := config.RootCAs
	var state *tls.ConnectionState
	config.MinVersion = tls.VersionTLS10
	// Checked below by hand, with the same roots and name, so the names a mismatched certificate is for can be told.
	config.InsecureSkipVerify = true
	config.VerifyConnection = func(cs tls.ConnectionState) error {
		state = &cs
		return nil
	}
	secure := tls.Client(raw, config)
	if err := secure.HandshakeContext(ctx); err != nil {
		var header tls.RecordHeaderError
		if errors.As(err, &header) {
			result.Status = "wrong_protocol"
		} else {
			result.Status = wrongOrSilent(ctx)
		}
		return result
	}
	if state == nil || len(state.PeerCertificates) == 0 {
		result.Status = "certificate"
		return result
	}
	leaf := state.PeerCertificates[0]
	intermediates := x509.NewCertPool()
	for _, certificate := range state.PeerCertificates[1:] {
		intermediates.AddCert(certificate)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: request.Host, Roots: roots, Intermediates: intermediates}); err != nil {
		result.Status = "certificate"
		var hostname x509.HostnameError
		if errors.As(err, &hostname) {
			for _, name := range leaf.DNSNames {
				name = strings.ToLower(name)
				if len(result.Names) < 10 && (mailDomainPattern.MatchString(name) || mailDomainPattern.MatchString(strings.TrimPrefix(name, "*."))) {
					result.Names = append(result.Names, name)
				}
			}
		}
		return result
	}
	if request.Security == "tls" {
		greeting, ok := readProbeGreeting(bufio.NewReader(secure), request.Protocol)
		if !ok {
			result.Status = wrongOrSilent(ctx)
			return result
		}
		result.Coremail = mentionsCoremail(greeting)
	}
	if state.Version < tls.VersionTLS12 {
		result.Status = "outdated"
		return result
	}
	result.Status = "verified"
	return result
}

// wrongOrSilent tells a server that answered with something else from one that did not answer in time.
func wrongOrSilent(ctx context.Context) string {
	if ctx.Err() != nil {
		return "unreachable"
	}
	return "wrong_protocol"
}

// readProbeGreeting reads the server's first reply and says whether it is the protocol's greeting. An SMTP greeting may
// span lines (220-…); at most serverProbeMaxLines are read.
func readProbeGreeting(reader *bufio.Reader, protocol string) (string, bool) {
	line, err := readProbeLine(reader)
	if err != nil {
		return "", false
	}
	switch protocol {
	case "imap":
		return line, strings.HasPrefix(line, "* OK") || strings.HasPrefix(line, "* PREAUTH")
	case "pop3":
		return line, strings.HasPrefix(line, "+OK")
	default:
		text := line
		for i := 0; strings.HasPrefix(line, "220-") && i < serverProbeMaxLines; i++ {
			if line, err = readProbeLine(reader); err != nil {
				return "", false
			}
			text += "\n" + line
		}
		return text, strings.HasPrefix(line, "220 ") || line == "220"
	}
}

// probeStartTLS sends the protocol's command to start TLS and says whether the server agreed.
func probeStartTLS(conn net.Conn, reader *bufio.Reader, protocol string) bool {
	switch protocol {
	case "imap":
		if _, err := conn.Write([]byte("a STARTTLS\r\n")); err != nil {
			return false
		}
		for i := 0; i < serverProbeMaxLines; i++ {
			line, err := readProbeLine(reader)
			if err != nil {
				return false
			}
			if strings.HasPrefix(line, "a ") {
				return strings.HasPrefix(line, "a OK")
			}
		}
		return false
	case "pop3":
		if _, err := conn.Write([]byte("STLS\r\n")); err != nil {
			return false
		}
		line, err := readProbeLine(reader)
		return err == nil && strings.HasPrefix(line, "+OK")
	default:
		if _, err := conn.Write([]byte("EHLO " + smtpclient.ClientName + "\r\n")); err != nil {
			return false
		}
		for i := 0; ; i++ {
			line, err := readProbeLine(reader)
			if err != nil || i >= serverProbeMaxLines || !strings.HasPrefix(line, "250") {
				return false
			}
			if !strings.HasPrefix(line, "250-") {
				break
			}
		}
		if _, err := conn.Write([]byte("STARTTLS\r\n")); err != nil {
			return false
		}
		line, err := readProbeLine(reader)
		return err == nil && strings.HasPrefix(line, "220")
	}
}

// readProbeLine reads one line of at most 1 KiB.
func readProbeLine(reader *bufio.Reader) (string, error) {
	var line []byte
	for {
		part, more, err := reader.ReadLine()
		if err != nil {
			return "", err
		}
		line = append(line, part...)
		if len(line) > 1024 {
			return "", errors.New("line too long")
		}
		if !more {
			return string(line), nil
		}
	}
}

func mentionsCoremail(greeting string) bool {
	return strings.Contains(strings.ToLower(greeting), "coremail")
}
