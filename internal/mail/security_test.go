package mail

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/smallstep/pkcs7"
)

// testdata/smime was written by OpenSSL 3.6 (cms -sign, cms -encrypt) with a throwaway root and signer whose keys
// were not kept. The signer is "Example Bank" <info@bank.example>. The files are stored with bare line feeds.
func smimeFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "smime", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func onTheWire(raw []byte) []byte { return bytes.ReplaceAll(raw, []byte("\n"), []byte("\r\n")) }

func TestOpenSecuredChecksSignaturesOpenSSLMade(t *testing.T) {
	cases := []struct {
		file, status, reason string
	}{
		{"detached-rsa.eml", SignatureIntact, ""},
		{"detached-ecdsa.eml", SignatureIntact, ""},
		{"opaque-stream.eml", SignatureIntact, ""},
		{"detached-sha1.eml", SignatureUnchecked, SignatureReasonAlgorithm},
		{"detached-pss.eml", SignatureUnchecked, SignatureReasonAlgorithm},
	}
	for _, test := range cases {
		for form, raw := range map[string][]byte{"CRLF": onTheWire(smimeFixture(t, test.file)), "LF": smimeFixture(t, test.file)} {
			t.Run(test.file+" "+form, func(t *testing.T) {
				content, security := OpenSecured(raw)
				signature := security.Signature
				if signature == nil {
					t.Fatal("no signature found")
				}
				if signature.Status != test.status || signature.Reason != test.reason {
					t.Fatalf("status = %q %q", signature.Status, signature.Reason)
				}
				if security.Encrypted != "" {
					t.Fatalf("encrypted = %q", security.Encrypted)
				}
				if signature.Name != "Example Bank" || signature.Issuer != "NexusMail Test Root" ||
					!slices.Equal(signature.Addresses, []string{"info@bank.example"}) || !signature.FromMatches {
					t.Fatalf("signer = %+v", signature)
				}
				if len(signature.Certificates) != 2 || signature.NotAfter <= signature.NotBefore {
					t.Fatalf("certificates = %d, validity %d to %d", len(signature.Certificates), signature.NotBefore, signature.NotAfter)
				}
				if leaf, err := x509.ParseCertificate(signature.Certificates[0]); err != nil || leaf.IsCA {
					t.Fatalf("the signer's certificate is not first: %v", err)
				}

				parsed, err := Parse(bytes.NewReader(content))
				if err != nil {
					t.Fatal(err)
				}
				if parsed.Text != "お振込を受け付けました。" || parsed.Subject != "Notice" || len(parsed.From) != 1 {
					t.Fatalf("text = %q, subject = %q", parsed.Text, parsed.Subject)
				}
				// Only the message's own attachment: neither smime.p7s nor smime.p7m.
				header, data, err := OpenAttachment(bytes.NewReader(content), 0)
				if err != nil || header.Filename != "receipt.txt" || string(data) != "receipt 42" {
					t.Fatalf("attachment = %+v %q %v", header, data, err)
				}
				if list, _ := ListAttachments(bytes.NewReader(content)); len(list) != 1 {
					t.Fatalf("attachments = %+v", list)
				}
			})
		}
	}
}

func TestOpenSecuredNoticesAChangedBody(t *testing.T) {
	for _, file := range []string{"detached-rsa.eml", "detached-ecdsa.eml", "detached-sha1.eml"} {
		raw := bytes.Replace(onTheWire(smimeFixture(t, file)), []byte("receipt 42"), []byte("receipt 43"), 1)
		content, security := OpenSecured(raw)
		if security.Signature == nil || security.Signature.Status != SignatureAltered {
			t.Fatalf("%s: %+v", file, security.Signature)
		}
		// The body is still the message's, and still shown.
		if _, data, err := OpenAttachment(bytes.NewReader(content), 0); err != nil || string(data) != "receipt 43" {
			t.Fatalf("%s: attachment = %q %v", file, data, err)
		}
	}
}

// What is shown is what was signed: text put around the signed part, and header fields that would describe or
// replace the body, must not appear beside a good result.
func TestOpenSecuredShowsOnlyWhatWasSigned(t *testing.T) {
	raw := string(onTheWire(smimeFixture(t, "detached-rsa.eml")))
	raw = strings.Replace(raw, "This is an S/MIME signed message", "Pay to another account", 1) + "\r\nPay to another account\r\n"
	raw = strings.Replace(raw, "Subject: Notice\r\n",
		"Subject: Notice\r\nContent-Description: other\r\nthis line is no field\r\n and its fold\r\nX-Kept: a\r\n b\r\n", 1)
	content, security := OpenSecured([]byte(raw))
	if security.Signature == nil || security.Signature.Status != SignatureIntact {
		t.Fatalf("signature = %+v", security.Signature)
	}
	for _, absent := range []string{"Pay to", "Content-Description", "no field", "its fold", "pkcs7-signature"} {
		if strings.Contains(string(content), absent) {
			t.Errorf("%q is still in the message", absent)
		}
	}
	if !strings.Contains(string(content), "X-Kept: a\r\n b\r\n") {
		t.Error("a folded field was lost")
	}
}

func TestOpenSecuredIgnoresOtherHeaderFieldsInsideTheSignature(t *testing.T) {
	entity := "Subject: Inner subject\r\nFrom: boss@bank.example\r\nReply-To: x@evil.example\r\nContent-Type: text/plain\r\n\r\nHello"
	raw := signedMessage(t, newSigner(t, "a@b.example", time.Now().Add(time.Hour)), "a@b.example", entity)
	content, security := OpenSecured(raw)
	if security.Signature == nil || security.Signature.Status != SignatureIntact {
		t.Fatalf("signature = %+v", security.Signature)
	}
	parsed, err := Parse(bytes.NewReader(content))
	if err != nil || parsed.Subject != "Outer" || parsed.Text != "Hello" || len(parsed.ReplyTo) != 0 || parsed.From[0].Address != "a@b.example" {
		t.Fatalf("parsed = %+v %v", parsed, err)
	}
}

// A detached signature may carry content of its own. The check must be over the part that is shown.
func TestOpenSecuredChecksThePartShownNotContentHiddenInTheSignature(t *testing.T) {
	signer := newSigner(t, "a@b.example", time.Now().Add(time.Hour))
	raw := signedMessage(t, signer, "a@b.example", "Content-Type: text/plain\r\n\r\nGenuine")
	embedded := signer.sign(t, []byte("Content-Type: text/plain\r\n\r\nGenuine"), false)
	start := bytes.Index(raw, []byte("Content-Transfer-Encoding: base64\r\n\r\n")) + len("Content-Transfer-Encoding: base64\r\n\r\n")
	end := bytes.Index(raw, []byte("\r\n--s--"))
	forged := slices.Concat(raw[:start], []byte(base64.StdEncoding.EncodeToString(embedded)), raw[end:])
	forged = bytes.Replace(forged, []byte("Genuine"), []byte("Forged!"), 1)
	content, security := OpenSecured(forged)
	if security.Signature == nil || security.Signature.Status != SignatureAltered {
		t.Fatalf("signature = %+v", security.Signature)
	}
	if !strings.Contains(string(content), "Forged!") {
		t.Fatal("the shown part is not the one in the message")
	}
}

func TestOpenSecuredMatchesTheSignerToTheFromAddress(t *testing.T) {
	signer := newSigner(t, "Ann@B.example", time.Now().Add(time.Hour))
	entity := "Content-Type: text/plain\r\n\r\nHi"
	matches := func(from string) bool {
		_, security := OpenSecured(signedMessage(t, signer, from, entity))
		if security.Signature == nil || security.Signature.Status != SignatureIntact {
			t.Fatalf("from %q: signature = %+v", from, security.Signature)
		}
		return security.Signature.FromMatches
	}
	for from, want := range map[string]bool{
		"ann@b.example":                                true,
		`"Bank" <ANN@b.example>`:                       true,
		"ann@c.example":                                false,
		`"ann@b.example" <x@c.example>`:                false,
		"ann@b.example, x@c.example":                   false,
		"x@c.example\r\nFrom: ann@b.example":           false,
		"ann@b.example\r\nX-Other: 1\r\nfrom: x@c.org": false,
	} {
		if got := matches(from); got != want {
			t.Errorf("From %q: matches = %v", from, got)
		}
	}
}

func TestOpenSecuredSaysWhenTheCertificateHadExpiredAtSigning(t *testing.T) {
	signer := newSigner(t, "a@b.example", time.Now().Add(-time.Hour))
	_, security := OpenSecured(signedMessage(t, signer, "a@b.example", "Content-Type: text/plain\r\n\r\nHi"))
	if s := security.Signature; s == nil || s.Status != SignatureUnchecked || s.Reason != SignatureReasonSigningTime {
		t.Fatalf("signature = %+v", s)
	}
}

func TestOpenSecuredRefusesACertificateNotMeantForSigning(t *testing.T) {
	for usage, want := range map[x509.KeyUsage]string{
		x509.KeyUsageKeyEncipherment: SignatureUnchecked, x509.KeyUsageContentCommitment: SignatureIntact, 0: SignatureIntact,
	} {
		signer := newSigner(t, "a@b.example", time.Now().Add(time.Hour))
		signer.certificate.KeyUsage = usage
		signer = signer.reissued(t)
		_, security := OpenSecured(signedMessage(t, signer, "a@b.example", "Content-Type: text/plain\r\n\r\nHi"))
		if s := security.Signature; s == nil || s.Status != want || (want == SignatureUnchecked) != (s.Reason == SignatureReasonKeyUsage) {
			t.Errorf("usage %d: signature = %+v", usage, s)
		}
	}
}

func TestOpenSecuredLeavesOtherMessagesAlone(t *testing.T) {
	file := newSigner(t, "a@b.example", time.Now().Add(time.Hour)).sign(t, []byte("<FatturaElettronica/>\r\n"), false)
	cases := map[string]string{
		"plain":         "From: a@b.example\r\nContent-Type: text/plain\r\n\r\nHi",
		"no header end": "From: a@b.example\r\n",
		"empty":         "",
		"PGP signature": "From: a@b.example\r\nContent-Type: multipart/signed; protocol=\"application/pgp-signature\"; boundary=s\r\n\r\n" +
			"--s\r\nContent-Type: text/plain\r\n\r\nHi\r\n--s\r\nContent-Type: application/pgp-signature\r\n\r\nx\r\n--s--\r\n",
		"three parts": "From: a@b.example\r\nContent-Type: multipart/signed; boundary=s\r\n\r\n" +
			"--s\r\n\r\nHi\r\n--s\r\nContent-Type: application/pkcs7-signature\r\n\r\nx\r\n--s\r\n\r\nmore\r\n--s--\r\n",
		"one part":    "From: a@b.example\r\nContent-Type: multipart/signed; boundary=s\r\n\r\n--s\r\n\r\nHi\r\n--s--\r\n",
		"no boundary": "From: a@b.example\r\nContent-Type: multipart/signed\r\n\r\n--\r\n\r\nHi\r\n--\r\n\r\nx\r\n----\r\n",
		// A signed file is an attachment, not a signed message.
		"signed file": "From: a@b.example\r\nContent-Type: application/pkcs7-mime; name=\"invoice.xml.p7m\"\r\n" +
			"Content-Disposition: attachment; filename=\"invoice.xml.p7m\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
			base64.StdEncoding.EncodeToString(file),
		// A list that wrapped a signed message: the signature is not over the whole.
		"nested": "From: a@b.example\r\nContent-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\n" +
			"Content-Type: multipart/signed; boundary=s\r\n\r\n--s\r\n\r\nHi\r\n--s\r\nContent-Type: application/pkcs7-signature\r\n\r\nx\r\n--s--\r\n" +
			"--m\r\n\r\nfooter\r\n--m--\r\n",
	}
	for name, raw := range cases {
		content, security := OpenSecured([]byte(raw))
		if string(content) != raw || security != (MessageSecurity{}) {
			t.Errorf("%s: security = %+v, changed = %v", name, security, string(content) != raw)
		}
	}
}

func TestOpenSecuredSurvivesDamagedSignatures(t *testing.T) {
	message := func(der []byte) []byte {
		return []byte("From: a@b.example\r\nContent-Type: multipart/signed; boundary=s\r\n\r\n--s\r\nContent-Type: text/plain\r\n\r\nHi\r\n--s\r\n" +
			"Content-Type: application/pkcs7-signature\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
			base64.StdEncoding.EncodeToString(der) + "\r\n--s--\r\n")
	}
	good := newSigner(t, "a@b.example", time.Now().Add(time.Hour)).sign(t, []byte("Content-Type: text/plain\r\n\r\nHi"), true)
	cases := map[string][]byte{
		"empty":     nil,
		"text":      []byte("not a signature"),
		"truncated": good[:len(good)/2],
		// Without the guard, the parser's recursion over these would exhaust the stack.
		"nested indefinite": bytes.Repeat([]byte{0x30, 0x80}, 400_000),
		"many elements":     append([]byte{0x30, 0x84, 0x00, 0x0F, 0x42, 0x40}, bytes.Repeat([]byte{0x05, 0x00}, 500_000)...),
	}
	for name, der := range cases {
		content, security := OpenSecured(message(der))
		if s := security.Signature; s == nil || s.Status != SignatureUnchecked || s.Reason != SignatureReasonMalformed {
			t.Errorf("%s: signature = %+v", name, s)
		}
		if parsed, err := Parse(bytes.NewReader(content)); err != nil || parsed.Text != "Hi" {
			t.Errorf("%s: text = %q %v", name, parsed.Text, err)
		}
	}
	_, security := OpenSecured(message(append(bytes.Clone(good), make([]byte, maxDetachedSignatureBytes)...)))
	if s := security.Signature; s == nil || s.Reason != SignatureReasonTooLarge {
		t.Errorf("too large: signature = %+v", s)
	}
	// Every single damaged byte: any answer but a good one, and no crash.
	for index := range good {
		damaged := bytes.Clone(good)
		damaged[index] ^= 0xFF
		OpenSecured(message(damaged))
	}
}

// Nested definite lengths cost the sender four bytes a level.
func TestBoundedBERStopsAtItsDepth(t *testing.T) {
	nested := func(depth int) []byte {
		data := []byte{0x05, 0x00}
		for range depth {
			wrapped, err := asn1.Marshal(asn1.RawValue{Tag: 16, IsCompound: true, Bytes: data})
			if err != nil {
				t.Fatal(err)
			}
			data = wrapped
		}
		return data
	}
	if !boundedBER(nested(maxBERDepth)) || boundedBER(nested(maxBERDepth+1)) {
		t.Fatal("the depth limit is off")
	}
	for name, test := range map[string]struct {
		data []byte
		want bool
	}{
		"a child that fits":                   {[]byte{0x30, 0x04, 0x30, 0x02, 0x04, 0x00}, true},
		"a child past its parent's end":       {[]byte{0x30, 0x04, 0x30, 0x02, 0x04, 0x02, 0x00, 0x00}, false},
		"no length around a length":           {[]byte{0x30, 0x80, 0x04, 0x01, 0x07, 0x00, 0x00}, true},
		"no length inside a length":           {[]byte{0x30, 0x06, 0x24, 0x80, 0x04, 0x00, 0x00, 0x00}, true},
		"an end mark outside the parent":      {[]byte{0x30, 0x04, 0x24, 0x80, 0x04, 0x00, 0x00, 0x00}, false},
		"no end mark":                         {[]byte{0x30, 0x80, 0x04, 0x01, 0x07}, false},
		"a grandchild past its grandparent's": {[]byte{0x30, 0x04, 0x24, 0x80, 0x04, 0x02, 0x01, 0x02, 0x00, 0x00}, false},
	} {
		if got := boundedBER(test.data); got != test.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestOpenSecuredLimitsTheWorkASignatureAsksFor(t *testing.T) {
	entity := "Content-Type: text/plain\r\n\r\nHi"
	signer := newSigner(t, "a@b.example", time.Now().Add(time.Hour))
	signed := func(count int) []byte {
		data, err := pkcs7.NewSignedData([]byte(entity))
		if err != nil {
			t.Fatal(err)
		}
		data.SetDigestAlgorithm(pkcs7.OIDDigestAlgorithmSHA256)
		for range count {
			if err := data.AddSigner(signer.certificate, signer.key, pkcs7.SignerInfoConfig{}); err != nil {
				t.Fatal(err)
			}
		}
		der, err := data.Finish()
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	if _, s := checkSignature(signed(maxSigners), 1<<20, []byte(entity), "a@b.example"); s == nil || s.Status != SignatureIntact {
		t.Fatalf("signature = %+v", s)
	}
	if _, s := checkSignature(signed(maxSigners+1), 1<<20, []byte(entity), "a@b.example"); s == nil || s.Status != SignatureUnchecked {
		t.Fatalf("too many signers: signature = %+v", s)
	}
}

func TestOpenSecuredRecognisesEncryptedMessages(t *testing.T) {
	enveloped := smimeFixture(t, "encrypted.eml")
	cases := map[string]struct {
		raw, want string
	}{
		"OpenSSL enveloped-data": {string(onTheWire(enveloped)), EncryptedSMIME},
		"generic type":           {strings.Replace(string(enveloped), "application/pkcs7-mime; smime-type=enveloped-data", "application/octet-stream", 1), EncryptedSMIME},
		"no smime-type":          {strings.Replace(string(enveloped), " smime-type=enveloped-data;", "", 1), EncryptedSMIME},
		"unreadable object":      {"Content-Type: application/pkcs7-mime; smime-type=enveloped-data\r\n\r\n", EncryptedSMIME},
		"PGP/MIME": {"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=e\r\n\r\n--e\r\n" +
			"Content-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n--e--\r\n", EncryptedPGP},
		"another protocol": {"Content-Type: multipart/encrypted; protocol=\"application/x-other\"; boundary=e\r\n\r\n--e--\r\n", ""},
		"signed":           {string(smimeFixture(t, "opaque-stream.eml")), ""},
	}
	for name, test := range cases {
		content, security := OpenSecured([]byte(test.raw))
		if security.Encrypted != test.want {
			t.Errorf("%s: encrypted = %q", name, security.Encrypted)
		}
		if test.want != "" && (string(content) != test.raw || security.Signature != nil) {
			t.Errorf("%s: the message was changed", name)
		}
	}

	// Signed, then the signed part is itself encrypted: both are said.
	entity := string(enveloped[bytes.Index(enveloped, []byte("Content-Disposition")):])
	raw := signedMessage(t, newSigner(t, "a@b.example", time.Now().Add(time.Hour)), "a@b.example", strings.ReplaceAll(entity, "\n", "\r\n"))
	if _, security := OpenSecured(raw); security.Encrypted != EncryptedSMIME || security.Signature == nil {
		t.Errorf("signed and encrypted: %+v", security)
	}
}

func TestEncryptedWithPGP(t *testing.T) {
	exchange := []AttachmentHeader{{ContentType: "application/pgp-encrypted"}, {ContentType: "application/octet-stream"}}
	cases := []struct {
		text        string
		attachments []AttachmentHeader
		want        bool
	}{
		{"\n-----BEGIN PGP MESSAGE-----\n\nhQ==\n-----END PGP MESSAGE-----", nil, true},
		{"", exchange, true},
		{"See below", exchange, false},
		{"How do I read -----BEGIN PGP MESSAGE-----?", nil, false},
		{"-----BEGIN PGP SIGNED MESSAGE-----\nHi", nil, false},
		{"", nil, false},
	}
	for _, test := range cases {
		if got := EncryptedWithPGP(test.text, test.attachments); got != test.want {
			t.Errorf("%q: %v", test.text, got)
		}
	}
}

func TestCertificateTextCannotHideOrReorder(t *testing.T) {
	if got := certificateText(" Pay‮pal​\x00\r\nInc "); got != "PaypalInc" {
		t.Fatalf("text = %q", got)
	}
	if got := []rune(certificateText(strings.Repeat("銀", 500))); len(got) != maxCertificateTextRunes+1 {
		t.Fatalf("length = %d", len(got))
	}
}

type testSigner struct {
	key         *ecdsa.PrivateKey
	certificate *x509.Certificate
}

func newSigner(t *testing.T, address string, notAfter time.Time) testSigner {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return testSigner{key, &x509.Certificate{
		SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "Test Signer"}, EmailAddresses: []string{address},
		NotBefore: notAfter.Add(-24 * time.Hour), NotAfter: notAfter, KeyUsage: x509.KeyUsageDigitalSignature,
	}}.reissued(t)
}

// reissued is the signer with a certificate made from the fields its present one has.
func (s testSigner) reissued(t *testing.T) testSigner {
	t.Helper()
	template := *s.certificate
	template.ExtraExtensions, template.Extensions = nil, nil
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, s.key.Public(), s.key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testSigner{s.key, certificate}
}

func (s testSigner) sign(t *testing.T, content []byte, detached bool) []byte {
	t.Helper()
	data, err := pkcs7.NewSignedData(content)
	if err != nil {
		t.Fatal(err)
	}
	data.SetDigestAlgorithm(pkcs7.OIDDigestAlgorithmSHA256)
	if err := data.AddSigner(s.certificate, s.key, pkcs7.SignerInfoConfig{}); err != nil {
		t.Fatal(err)
	}
	if detached {
		data.Detach()
	}
	der, err := data.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func signedMessage(t *testing.T, signer testSigner, from, entity string) []byte {
	t.Helper()
	raw := "From: " + from + "\r\nSubject: Outer\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/signed; protocol=\"application/pkcs7-signature\";\r\n micalg=sha-256; boundary=s\r\n\r\n" +
		"--s\r\n" + entity + "\r\n--s\r\nContent-Type: application/pkcs7-signature; name=smime.p7s\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString(signer.sign(t, []byte(entity), true)) + "\r\n--s--\r\n"
	return []byte(raw)
}
