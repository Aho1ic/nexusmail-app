package mobilebridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-msgauth/dkim"
)

// signedFixture signs a code message from fromAddress with a key published for signer, and serves that key to
// signedByDomain from a fixed table rather than DNS.
func signedFixture(t *testing.T, fromAddress, signer string, options func(*dkim.SignOptions)) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	record := "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(public)
	previous := dkimLookup
	t.Cleanup(func() { dkimLookup = previous })
	dkimLookup = func(_ context.Context, name string) ([]string, error) {
		if name == "sel._domainkey."+signer {
			return []string{record}, nil
		}
		return nil, errors.New("no such record")
	}

	message := "From: Example <" + fromAddress + ">\r\n" +
		"To: person@example.net\r\n" +
		"Subject: Your verification code\r\n" +
		"Message-ID: <1@example>\r\n" +
		"\r\n" +
		"Your code is 482913.\r\n"
	sign := &dkim.SignOptions{Domain: signer, Selector: "sel", Signer: key}
	if options != nil {
		options(sign)
	}
	var out bytes.Buffer
	if err := dkim.Sign(&out, strings.NewReader(message), sign); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestSignedByDomainAcceptsTheSendersOwnSignature(t *testing.T) {
	raw := signedFixture(t, "noreply@example.com", "example.com", nil)
	if got := signedByDomain(raw); got != "example.com" {
		t.Fatalf("signedByDomain = %q, want example.com", got)
	}
}

func TestSignedByDomainAcceptsAParentDomainsSignature(t *testing.T) {
	raw := signedFixture(t, "noreply@mail.example.com", "example.com", nil)
	if got := signedByDomain(raw); got != "example.com" {
		t.Fatalf("signedByDomain = %q, want example.com", got)
	}
}

func TestSignedByDomainRefusesSignaturesThatDoNotVouchForTheSender(t *testing.T) {
	cases := map[string]struct{ from, signer string }{
		// The attacker signs with their own domain and writes someone else's in From.
		"another domain": {"security@bank.example", "attacker.example"},
		// A subdomain's signer does not speak for its parent.
		"a subdomain signing for its parent": {"noreply@example.com", "mail.example.com"},
		// A public suffix is not anyone's domain.
		"a public suffix": {"noreply@example.co.uk", "co.uk"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			raw := signedFixture(t, c.from, c.signer, nil)
			if got := signedByDomain(raw); got != "" {
				t.Fatalf("signedByDomain = %q, want none", got)
			}
		})
	}
}

func TestSignedByDomainRefusesAChangedBody(t *testing.T) {
	raw := signedFixture(t, "noreply@example.com", "example.com", nil)
	tampered := bytes.Replace(raw, []byte("482913"), []byte("111111"), 1)
	if got := signedByDomain(tampered); got != "" {
		t.Fatalf("signedByDomain = %q for a changed body, want none", got)
	}
}

func TestSignedByDomainRefusesASignatureOverPartOfTheBody(t *testing.T) {
	raw := signedFixture(t, "noreply@example.com", "example.com", nil)
	// The signer here cannot emit l=, so the tag is added afterwards. That also breaks the signature, so the
	// second assertion is the one that pins the rule: a field with l= marks its domain as limited.
	header, body, _ := bytes.Cut(raw, []byte("\r\n\r\n"))
	withLength := bytes.Replace(header, []byte("; d=example.com"), []byte("; d=example.com; l=0"), 1)
	if bytes.Equal(withLength, header) {
		t.Fatal("fixture: no d= tag to extend")
	}
	if got := signedByDomain(append(append(withLength, []byte("\r\n\r\n")...), body...)); got != "" {
		t.Fatalf("signedByDomain = %q for a signature with l=, want none", got)
	}
	if !limitedBodySigners(append(append(withLength, []byte("\r\n\r\n")...), body...))["example.com"] {
		t.Fatal("limitedBodySigners did not see the l= tag")
	}
}

func TestSignedByDomainRefusesSeveralFromAddresses(t *testing.T) {
	raw := signedFixture(t, "noreply@example.com", "example.com", nil)
	header, body, _ := bytes.Cut(raw, []byte("\r\n\r\n"))
	twice := append(append(header, []byte("\r\nFrom: other@example.com")...), []byte("\r\n\r\n")...)
	if got := signedByDomain(append(twice, body...)); got != "" {
		t.Fatalf("signedByDomain = %q with two From fields, want none", got)
	}
}

func TestSignedByDomainRefusesASignatureThatLeavesOutTheSubject(t *testing.T) {
	raw := signedFixture(t, "noreply@example.com", "example.com", func(options *dkim.SignOptions) {
		options.HeaderKeys = []string{"From", "To", "Message-ID"}
	})
	if got := signedByDomain(raw); got != "" {
		t.Fatalf("signedByDomain = %q for a signature without Subject, want none", got)
	}
}

func TestSignedByDomainRefusesASecondSubject(t *testing.T) {
	raw := signedFixture(t, "noreply@example.com", "example.com", nil)
	// Prepended: the signature covers the last Subject field, a reader shows the first.
	if got := signedByDomain(append([]byte("Subject: Your code is 111111\r\n"), raw...)); got != "" {
		t.Fatalf("signedByDomain = %q with two Subject fields, want none", got)
	}
}

func TestSignedByDomainIsEmptyWhenTheKeyCannotBeFetched(t *testing.T) {
	raw := signedFixture(t, "noreply@example.com", "example.com", nil)
	dkimLookup = func(ctx context.Context, _ string) ([]string, error) { return nil, context.DeadlineExceeded }
	if got := signedByDomain(raw); got != "" {
		t.Fatalf("signedByDomain = %q without the key, want none", got)
	}
}

func TestSignedByDomainIsEmptyForAnUnsignedMessage(t *testing.T) {
	raw := []byte("From: noreply@example.com\r\nSubject: Code\r\n\r\nYour code is 482913.\r\n")
	if got := signedByDomain(raw); got != "" {
		t.Fatalf("signedByDomain = %q for an unsigned message, want none", got)
	}
}

// The text of a code mail does not wait for the DNS lookups its signature needs; who asks for the signature does.
func TestTheSignatureOfACodeMailIsCheckedBesideItsText(t *testing.T) {
	raw := signedFixture(t, "noreply@example.com", "example.com", nil)
	answer := make(chan struct{})
	lookup := dkimLookup
	dkimLookup = func(ctx context.Context, name string) ([]string, error) {
		<-answer
		return lookup(ctx, name)
	}

	encoded, err := ParseReaderMIMEJSON(raw, 7) // returns although nobody has answered
	if err != nil {
		t.Fatal(err)
	}
	clear(raw) // the caller's bytes, which it may reuse at once
	var parsed ParsedMessage
	if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.OTPCode != "482913" || parsed.SignatureCheck == 0 {
		t.Fatalf("code %q, check %d", parsed.OTPCode, parsed.SignatureCheck)
	}
	close(answer)
	for range 2 {
		if got := SignedBy(parsed.SignatureCheck); got != "example.com" {
			t.Fatalf("SignedBy = %q, want example.com", got)
		}
	}
}

func TestSignedByIsEmptyWithoutACheck(t *testing.T) {
	unsigned := []byte("From: noreply@example.com\r\nSubject: Code\r\n\r\nYour code is 482913.\r\n")
	if check := beginSignatureCheck(unsigned); check != 0 {
		t.Fatalf("check %d for an unsigned message, want none", check)
	}
	if got := SignedBy(0); got != "" {
		t.Fatalf("SignedBy = %q without a check", got)
	}

	raw := signedFixture(t, "noreply@example.com", "example.com", nil)
	first := beginSignatureCheck(raw)
	signatureChecks.Lock()
	pushedOut := signatureChecks.known[first]
	signatureChecks.Unlock()
	var last int64
	for range maxSignatureChecks {
		last = beginSignatureCheck(raw)
	}
	if got := SignedBy(first); got != "" {
		t.Fatalf("SignedBy = %q for a check pushed out by newer ones", got)
	}
	// All of them end before the lookup table goes.
	<-pushedOut.done
	for id := first + 1; id <= last; id++ {
		if got := SignedBy(id); got != "example.com" {
			t.Fatalf("SignedBy = %q, want example.com", got)
		}
	}
}

func TestAKeyIsAskedForOnceAnHour(t *testing.T) {
	asked, clock := 0, time.Unix(0, 0)
	fails := false
	lookup := keptLookup(func(context.Context, string) ([]string, error) {
		asked++
		if fails {
			return nil, errors.New("no answer")
		}
		return []string{"key"}, nil
	}, func() time.Time { return clock })
	ask := func(name string) ([]string, error) { return lookup(context.Background(), name) }

	for range 3 {
		if got, err := ask("a"); err != nil || len(got) != 1 {
			t.Fatalf("got %v, %v", got, err)
		}
	}
	if asked != 1 {
		t.Fatalf("asked %d times for one key", asked)
	}
	clock = clock.Add(dkimKeyLife)
	_, _ = ask("a")
	if asked != 2 {
		t.Fatalf("asked %d times, want the old key asked for again", asked)
	}

	// A failure is not remembered.
	fails = true
	if _, err := ask("b"); err == nil {
		t.Fatal("a failed lookup gave a key")
	}
	fails = false
	if _, err := ask("b"); err != nil {
		t.Fatal(err)
	}
}
