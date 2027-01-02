package mobilebridge

import (
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"testing"
)

type tracedDial struct {
	Host  string
	Port  int
	Path  string
	Steps []dialStep
}

func (d tracedDial) words() string {
	var words []string
	for _, step := range d.Steps {
		word := step.Step
		if !step.OK {
			word += ":" + step.Why
		}
		words = append(words, word)
	}
	return strings.Join(words, " ")
}

func traced(t *testing.T, cfg *ConnectConfig, password string) tracedDial {
	t.Helper()
	handle := NewCancelHandle()
	if session, err := Dial(cfg, password, handle); err == nil {
		_ = session.Close()
	}
	raw := handle.StepsJSON()
	if strings.Contains(raw, cfg.Username) || strings.Contains(raw, password) {
		t.Fatalf("the login is in the steps: %s", raw)
	}
	var result tracedDial
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

// A failed connection says which step it stopped at, and why, in fixed words.
func TestDialNotesHowFarItGot(t *testing.T) {
	server := startStubIMAPServer(t)
	config := func(host string, port int) *ConnectConfig {
		return &ConnectConfig{Host: host, Port: port, Username: "user", TLSMode: "implicit", StallSeconds: 5}
	}
	good := traced(t, config("localhost", server.port), "secret")
	if got := good.words(); got != "lookup connect secure login" {
		t.Errorf("a login that goes through: %q", got)
	}
	if good.Host != "localhost" || good.Port != server.port || good.Path != "own" {
		t.Errorf("where to: %+v", good)
	}
	for _, step := range good.Steps {
		if step.Ms == nil || *step.Ms < 0 {
			t.Errorf("%s has no time", step.Step)
		}
	}
	if got := traced(t, config("localhost", server.port), "wrong-password").words(); got != "lookup connect secure login:auth_failed" {
		t.Errorf("a wrong password: %q", got)
	}
	if got := traced(t, config("127.0.0.1", server.port), "secret").words(); got != "connect secure login" {
		t.Errorf("an address has no name to find: %q", got)
	}
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := closed.Addr().(*net.TCPAddr).Port
	_ = closed.Close()
	if got := traced(t, config("127.0.0.1", port), "secret").words(); got != "connect:refused" {
		t.Errorf("nobody there: %q", got)
	}
	// Some proxy apps answer every name with an address of their own, also this one. There is no unknown name then.
	if invented, _ := net.LookupIP("no-such-host.invalid"); len(invented) > 0 {
		t.Logf("this machine finds an address for every name: %v", invented)
	} else if got := traced(t, config("no-such-host.invalid", 993), "secret").words(); got != "lookup:not_found" {
		t.Errorf("an unknown name: %q", got)
	}
}

func TestDialNotesACertificateForAnotherName(t *testing.T) {
	stub := &filingServer{}
	config := stub.config(t)
	config.Host = "127.0.0.1"
	// Its certificate has the address too, so this goes through; the next one's has not.
	if got := traced(t, config, "secret").words(); !strings.HasPrefix(got, "connect secure") {
		t.Errorf("a certificate for the address: %q", got)
	}
	config.RootCAPEM = ""
	if got := traced(t, config, "secret").words(); got != "connect secure:cert_untrusted" {
		t.Errorf("nobody vouches for it: %q", got)
	}
}

func TestDialThroughAProxyLooksNothingUp(t *testing.T) {
	server := startStubIMAPServer(t)
	socks := startTestSOCKS5(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(server.port)), "", "")
	setTestProxy(t, socks.url("", ""))
	dial := traced(t, &ConnectConfig{Host: "localhost", Port: server.port, Username: "user", TLSMode: "implicit", StallSeconds: 5}, "secret")
	if dial.Path != "proxy" || dial.words() != "connect secure login" {
		t.Errorf("through a proxy: %s %q", dial.Path, dial.words())
	}
}

func TestStepFailureKnowsAnInventedAddress(t *testing.T) {
	if !isFakeAddress(net.ParseIP("198.18.0.7")) || !isFakeAddress(net.ParseIP("198.19.255.1").To4()) || isFakeAddress(net.ParseIP("198.20.0.1")) {
		t.Error("198.18.0.0/15 is what proxy apps answer with")
	}
	if got := stepFailure("connect", &fakeAddressError{net.ErrClosed}); got != "fake_address" {
		t.Errorf("why = %q", got)
	}
}

func TestDialPOP3NotesWhereItStopped(t *testing.T) {
	config, _ := startPOP3Stub(t, nil)
	handle := NewCancelHandle()
	if session, err := DialPOP3(config, "wrong-password", handle); err == nil {
		_ = session.Close()
		t.Fatal("a wrong password was taken")
	}
	var dial tracedDial
	if err := json.Unmarshal([]byte(handle.StepsJSON()), &dial); err != nil {
		t.Fatal(err)
	}
	if got := dial.words(); !strings.HasSuffix(got, "connect secure login:auth_failed") {
		t.Errorf("a wrong password: %q", got)
	}
}
