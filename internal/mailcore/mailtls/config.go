// Package mailtls is the one TLS client configuration of every mail connection: IMAP, SMTP and POP3, in the app's
// engine, the self-hosted server and the new-mail watcher.
package mailtls

import (
	"crypto/tls"
	"crypto/x509"
)

// suites are Go's own TLS 1.2 choices and, after them, the two that exchange keys with RSA and encrypt with AES-GCM.
// Go stopped offering those by default (1.22), and the receiving servers of Sina, Sina's company mail and 139, among
// others, take nothing newer: the handshake with them fails at once. Go puts a suite with forward secrecy first
// whatever the order here is, so a server that has one goes on using it. CBC suites stay out, and DHE, which those
// servers offer as well, Go does not have. TLS 1.3 chooses for itself and ignores the list.
var suites = append(defaultSuites(), tls.TLS_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_RSA_WITH_AES_256_GCM_SHA384)

func defaultSuites() []uint16 {
	var ids []uint16
	for _, suite := range tls.CipherSuites() {
		ids = append(ids, suite.ID)
	}
	return ids
}

// ClientConfig verifies host against roots (nil: the system's) over TLS 1.2 or later. Each call returns a new
// configuration, so a caller may change its own.
func ClientConfig(host string, roots *x509.CertPool) *tls.Config {
	return &tls.Config{ServerName: host, RootCAs: roots, MinVersion: tls.VersionTLS12, CipherSuites: suites}
}
