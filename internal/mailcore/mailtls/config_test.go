package mailtls

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"slices"
	"testing"
	"time"
)

// handshake runs one TLS handshake of ClientConfig against a server with an RSA certificate and the given choices.
func handshake(t *testing.T, server *tls.Config) (tls.ConnectionState, error) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"}, DNSNames: []string{"localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	server.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}
	near, far := net.Pipe()
	defer near.Close()
	go func() { _ = tls.Server(far, server).Handshake(); _ = far.Close() }()
	client := tls.Client(near, ClientConfig("localhost", roots))
	err = client.Handshake()
	return client.ConnectionState(), err
}

func TestAServerThatOnlyExchangesKeysWithRSAIsReached(t *testing.T) {
	for _, suite := range []uint16{tls.TLS_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_RSA_WITH_AES_256_GCM_SHA384} {
		state, err := handshake(t, &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{suite}})
		if err != nil || state.CipherSuite != suite {
			t.Errorf("%s: suite %s, err %v", tls.CipherSuiteName(suite), tls.CipherSuiteName(state.CipherSuite), err)
		}
	}
}

func TestForwardSecrecyIsStillChosenWhereItIsOffered(t *testing.T) {
	state, err := handshake(t, &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{
		tls.TLS_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_RSA_WITH_AES_256_GCM_SHA384, tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
	}})
	if err != nil || state.CipherSuite != tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256 {
		t.Fatalf("suite %s, err %v", tls.CipherSuiteName(state.CipherSuite), err)
	}
	if state, err := handshake(t, &tls.Config{}); err != nil || state.Version != tls.VersionTLS13 {
		t.Fatalf("version %s, err %v, want TLS 1.3", tls.VersionName(state.Version), err)
	}
}

func TestWeakerChoicesStayRefused(t *testing.T) {
	if _, err := handshake(t, &tls.Config{MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_RSA_WITH_AES_128_CBC_SHA}}); err == nil {
		t.Error("RSA with CBC was accepted")
	}
	if _, err := handshake(t, &tls.Config{MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}); err == nil {
		t.Error("TLS 1.1 was accepted")
	}
	config := ClientConfig("localhost", nil)
	for _, suite := range tls.CipherSuites() {
		if !slices.Contains(config.CipherSuites, suite.ID) {
			t.Errorf("%s, which Go offers, is missing", suite.Name)
		}
	}
	if config.InsecureSkipVerify {
		t.Error("the certificate is not checked")
	}
}
