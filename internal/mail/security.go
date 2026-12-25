package mail

import (
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/quotedprintable"
	"strings"
	"unicode"

	"github.com/smallstep/pkcs7"
)

// MessageSecurity is how a message as a whole is protected (OpenSecured). The zero value is an ordinary message.
type MessageSecurity struct {
	// Encrypted is EncryptedSMIME or EncryptedPGP when the body cannot be read here, otherwise empty.
	Encrypted string `json:"encrypted,omitempty"`
	// Signature is the S/MIME signature over the whole body, nil when there is none.
	Signature *MessageSignature `json:"signature,omitempty"`
}

const (
	EncryptedSMIME = "smime"
	EncryptedPGP   = "pgp"

	// SignatureIntact: the body is what the holder of the certificate signed. It says nothing about who that is;
	// whether the certificate is trusted is the system's to judge.
	SignatureIntact = "intact"
	// SignatureAltered: the signature does not match the body.
	SignatureAltered = "altered"
	// SignatureUnchecked: nothing can be said about the body; Reason tells why.
	SignatureUnchecked = "unchecked"

	SignatureReasonAlgorithm   = "algorithm"    // one not known here (RSASSA-PSS, Ed25519), or not safe any more
	SignatureReasonSigningTime = "signing-time" // signed outside the certificate's own validity
	SignatureReasonKeyUsage    = "key-usage"    // the certificate is not one for signing
	SignatureReasonMalformed   = "malformed"    // unreadable, or without the signer's certificate
	SignatureReasonTooLarge    = "too-large"
)

// MessageSignature is what the signature check found. Name, Issuer and Addresses are the certificate's own words:
// anybody can make a certificate that says anything, so they mean something only once the certificate is trusted.
type MessageSignature struct {
	Status    string   `json:"status"`
	Reason    string   `json:"reason,omitempty"`
	Name      string   `json:"name,omitempty"`
	Addresses []string `json:"addresses,omitempty"`
	Issuer    string   `json:"issuer,omitempty"`
	NotBefore int64    `json:"notBefore,omitempty"` // Unix milliseconds
	NotAfter  int64    `json:"notAfter,omitempty"`
	// FromMatches is set when the message has one From address and the certificate is for that address.
	FromMatches bool `json:"fromMatches"`
	// Certificates are DER, the signer's first, then the others the signature carries.
	Certificates [][]byte `json:"certificates,omitempty"`
}

const (
	// A detached signature is a few kilobytes: the certificates and one digest.
	maxDetachedSignatureBytes = 1 << 20
	// A signed-data object that wraps the message holds its attachments too, and is copied several times while it
	// is read.
	maxOpaqueSignedBytes = 16 << 20

	maxBERDepth    = 32
	maxBERElements = 100_000

	// Every signer hashes the whole message again, and checking an RSA signature grows with the square of the key.
	maxSigners       = 8
	maxSignerRSABits = 8192

	maxSignatureCertificates     = 8
	maxSignatureCertificateBytes = 64 << 10
	maxCertificateTextRunes      = 120
	maxCertificateAddresses      = 8
)

var (
	oidSignedData        = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 2}
	oidEnvelopedData     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 3}
	oidEncryptedData     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 6}
	oidAuthEnvelopedData = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 1, 23}
	oidEmailAddress      = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 1}
)

// OpenSecured checks the S/MIME signature over a whole message and says whether the message is encrypted.
//
// The content it returns is the message to read: raw itself, or for a signed message the original header fields
// followed by exactly the bytes the signature covers, so nothing outside the signature is ever shown next to its
// result, and neither smime.p7s nor the smime.p7m wrapper counts as an attachment. Everything that lists or opens
// a message's parts must go through it, or attachment numbers would differ.
//
// Only a signature at the top of the message counts. One around a single part (a mailing list that wrapped a
// signed message, a forward) vouches for that part alone and is left as it is. The header fields, the subject
// among them, are outside every signature.
func OpenSecured(raw []byte) ([]byte, MessageSecurity) {
	content, signature := openSigned(raw)
	return content, MessageSecurity{Encrypted: encryption(content), Signature: signature}
}

// EncryptedWithPGP reports a PGP message that does not say so at its top: an armored block as the text, or the
// PGP/MIME parts under the multipart/mixed some Exchange servers put in place of multipart/encrypted.
func EncryptedWithPGP(text string, attachments []AttachmentHeader) bool {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "-----BEGIN PGP MESSAGE-----") {
		return true
	}
	if text != "" {
		return false
	}
	for _, attachment := range attachments {
		if strings.EqualFold(attachment.ContentType, "application/pgp-encrypted") {
			return true
		}
	}
	return false
}

func openSigned(raw []byte) ([]byte, *MessageSignature) {
	header, body, ok := splitHeader(raw)
	if !ok {
		return raw, nil
	}
	fields, _ := rawFields(header)
	mediaType, params := entityType(fields)
	from := onlyFromAddress(fields)
	if mediaType == "multipart/signed" {
		signed, second, ok := signedParts(body, params["boundary"])
		if !ok {
			return raw, nil
		}
		der, ok := detachedSignature(second)
		if !ok {
			return raw, nil
		}
		_, signature := checkSignature(der, maxDetachedSignatureBytes, signed, from)
		if signature == nil {
			signature = uncheckedSignature(SignatureReasonMalformed)
		}
		return unwrapped(fields, signed), signature
	}
	if !isCMSEntity(mediaType, params, fields) {
		return raw, nil
	}
	der := decodedBody(fields, body, maxOpaqueSignedBytes+1)
	if !cmsType(der).Equal(oidSignedData) {
		return raw, nil
	}
	signed, signature := checkSignature(der, maxOpaqueSignedBytes, nil, from)
	if signature == nil || len(signed) == 0 {
		return raw, signature
	}
	// A signed file (an Italian invoice.xml.p7m) is signed-data as well, but what it wraps is not a message.
	if !isMIMEEntity(signed) {
		return raw, nil
	}
	return unwrapped(fields, signed), signature
}

// checkSignature verifies a CMS signed-data object, over detached when that is not nil and over the content the
// object carries otherwise, and returns that content. Nil when it has no signer (a bundle of certificates).
func checkSignature(der []byte, limit int, detached []byte, from string) (content []byte, signature *MessageSignature) {
	// The object is whatever the sender wrote, and a panic here would take the whole app down.
	defer func() {
		if recover() != nil {
			content, signature = nil, uncheckedSignature(SignatureReasonMalformed)
		}
	}()
	if len(der) > limit {
		return nil, uncheckedSignature(SignatureReasonTooLarge)
	}
	if !boundedBER(der) {
		return nil, uncheckedSignature(SignatureReasonMalformed)
	}
	object, err := pkcs7.Parse(der)
	if err != nil {
		return nil, uncheckedSignature(SignatureReasonMalformed)
	}
	if len(object.Signers) == 0 {
		return nil, nil
	}
	if len(object.Signers) > maxSigners {
		return object.Content, uncheckedSignature(SignatureReasonMalformed)
	}
	// Always the bytes shown: a detached signature can carry other content of its own, which nobody would see.
	if detached != nil {
		object.Content = detached
	}

	signature = &MessageSignature{}
	weak, wrongKey := false, false
	var signers []*x509.Certificate
	for _, signer := range object.Signers {
		var certificate *x509.Certificate
		for _, candidate := range object.Certificates {
			if candidate.SerialNumber.Cmp(signer.IssuerAndSerialNumber.SerialNumber) == 0 &&
				bytes.Equal(candidate.RawIssuer, signer.IssuerAndSerialNumber.IssuerName.FullBytes) {
				certificate = candidate
				break
			}
		}
		if certificate == nil {
			return object.Content, uncheckedSignature(SignatureReasonMalformed)
		}
		if key, ok := certificate.PublicKey.(*rsa.PublicKey); ok && key.N.BitLen() > maxSignerRSABits {
			return object.Content, uncheckedSignature(SignatureReasonAlgorithm)
		}
		signers = append(signers, certificate)
		// A certificate without the extension may be used for anything (RFC 8550, section 4.4.2).
		if usage := certificate.KeyUsage; usage != 0 && usage&(x509.KeyUsageDigitalSignature|x509.KeyUsageContentCommitment) == 0 {
			wrongKey = true
		}
		digest := signer.DigestAlgorithm.Algorithm
		if !digest.Equal(pkcs7.OIDDigestAlgorithmSHA256) && !digest.Equal(pkcs7.OIDDigestAlgorithmSHA384) &&
			!digest.Equal(pkcs7.OIDDigestAlgorithmSHA512) {
			weak = true
		}
	}
	describeSigner(signature, signers, object.Certificates, from)

	err = object.Verify()
	var mismatch *pkcs7.MessageDigestMismatchError
	if errors.As(err, &mismatch) && detached != nil {
		// Signatures are made over CRLF line ends. A copy that kept bare line feeds is the same message.
		if canonical := canonicalLines(detached); len(canonical) != len(detached) {
			object.Content = canonical
			err = object.Verify()
			object.Content = detached
		}
	}
	signature.Status, signature.Reason = signatureStatus(err)
	switch {
	case signature.Status != SignatureIntact:
	case weak:
		signature.Status, signature.Reason = SignatureUnchecked, SignatureReasonAlgorithm
	case wrongKey:
		signature.Status, signature.Reason = SignatureUnchecked, SignatureReasonKeyUsage
	}
	return object.Content, signature
}

func signatureStatus(err error) (status, reason string) {
	var mismatch *pkcs7.MessageDigestMismatchError
	var signingTime *pkcs7.SigningTimeNotValidError
	var insecure x509.InsecureAlgorithmError
	switch {
	case err == nil:
		return SignatureIntact, ""
	case errors.As(err, &mismatch):
		return SignatureAltered, ""
	case errors.As(err, &signingTime):
		return SignatureUnchecked, SignatureReasonSigningTime
	case errors.As(err, &insecure), errors.Is(err, x509.ErrUnsupportedAlgorithm), errors.Is(err, pkcs7.ErrUnsupportedAlgorithm),
		strings.HasPrefix(err.Error(), "pkcs7: unsupported"):
		return SignatureUnchecked, SignatureReasonAlgorithm
	// crypto/x509 has no error value for a failed ECDSA signature.
	case errors.Is(err, rsa.ErrVerification), strings.Contains(err.Error(), "verification failure"):
		return SignatureAltered, ""
	}
	return SignatureUnchecked, SignatureReasonMalformed
}

func uncheckedSignature(reason string) *MessageSignature {
	return &MessageSignature{Status: SignatureUnchecked, Reason: reason}
}

// describeSigner fills in the certificate's side: the signer whose address is the From address when there is one,
// else the first.
func describeSigner(signature *MessageSignature, signers, all []*x509.Certificate, from string) {
	signer := signers[0]
	for _, candidate := range signers {
		if from != "" && certifies(candidate, from) {
			signer, signature.FromMatches = candidate, true
			break
		}
	}
	signature.Addresses = certificateAddresses(signer)
	signature.Name = firstCertificateText(append([]string{signer.Subject.CommonName}, signer.Subject.Organization...)...)
	signature.Issuer = firstCertificateText(append([]string{signer.Issuer.CommonName}, signer.Issuer.Organization...)...)
	signature.NotBefore, signature.NotAfter = signer.NotBefore.UnixMilli(), signer.NotAfter.UnixMilli()

	signature.Certificates = [][]byte{signer.Raw}
	total := len(signer.Raw)
	for _, certificate := range all {
		if len(signature.Certificates) == maxSignatureCertificates {
			break
		}
		if bytes.Equal(certificate.Raw, signer.Raw) || total+len(certificate.Raw) > maxSignatureCertificateBytes {
			continue
		}
		signature.Certificates = append(signature.Certificates, certificate.Raw)
		total += len(certificate.Raw)
	}
}

func certifies(certificate *x509.Certificate, address string) bool {
	for _, candidate := range certificateAddresses(certificate) {
		if strings.EqualFold(candidate, address) {
			return true
		}
	}
	return false
}

// certificateAddresses are the addresses a certificate is for: the subject alternative names, or for an old
// certificate without any the emailAddress in its subject (RFC 8550, section 3).
func certificateAddresses(certificate *x509.Certificate) []string {
	candidates := certificate.EmailAddresses
	if len(candidates) == 0 {
		for _, name := range certificate.Subject.Names {
			if value, ok := name.Value.(string); ok && name.Type.Equal(oidEmailAddress) {
				candidates = append(candidates, value)
			}
		}
	}
	var addresses []string
	for _, candidate := range candidates {
		if address := certificateText(candidate); address != "" && len(addresses) < maxCertificateAddresses {
			addresses = append(addresses, address)
		}
	}
	return addresses
}

func firstCertificateText(candidates ...string) string {
	for _, candidate := range candidates {
		if text := certificateText(candidate); text != "" {
			return text
		}
	}
	return ""
}

// certificateText is a name from a certificate made fit to show on one line: no control characters, and none of
// the invisible ones that reorder or hide text.
func certificateText(value string) string {
	value = strings.Map(func(r rune) rune {
		switch {
		case r == unicode.ReplacementChar, unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp):
			return -1
		}
		return r
	}, strings.ToValidUTF8(value, ""))
	runes := []rune(strings.TrimSpace(value))
	if len(runes) > maxCertificateTextRunes {
		runes = append(runes[:maxCertificateTextRunes], '…')
	}
	return string(runes)
}

// encryption says how a message whose body is encrypted as a whole is encrypted, from its top entity.
func encryption(raw []byte) string {
	header, body, ok := splitHeader(raw)
	if !ok {
		return ""
	}
	fields, _ := rawFields(header)
	mediaType, params := entityType(fields)
	if mediaType == "multipart/encrypted" {
		if protocol := strings.ToLower(params["protocol"]); protocol == "" || protocol == "application/pgp-encrypted" {
			return EncryptedPGP
		}
		return ""
	}
	if !isCMSEntity(mediaType, params, fields) {
		return ""
	}
	kind := cmsType(decodedBody(fields, body, 64))
	if kind.Equal(oidEnvelopedData) || kind.Equal(oidAuthEnvelopedData) || kind.Equal(oidEncryptedData) {
		return EncryptedSMIME
	}
	smimeType := strings.ToLower(params["smime-type"])
	if len(kind) == 0 && (smimeType == "enveloped-data" || smimeType == "authenveloped-data") {
		return EncryptedSMIME
	}
	return ""
}

// isCMSEntity reports an entity that is one CMS object: application/pkcs7-mime, or its usual file name on a
// generic type.
func isCMSEntity(mediaType string, params map[string]string, fields [][]byte) bool {
	switch mediaType {
	case "application/pkcs7-mime", "application/x-pkcs7-mime":
		return true
	case "application/octet-stream":
		return strings.EqualFold(entityName(params, fields), "smime.p7m")
	}
	return false
}

// detachedSignature is the CMS object in the second part of a multipart/signed; false when that is another kind
// of signature (PGP).
func detachedSignature(part []byte) ([]byte, bool) {
	header, body, ok := splitHeader(part)
	if !ok {
		return nil, false
	}
	fields, _ := rawFields(header)
	mediaType, params := entityType(fields)
	switch mediaType {
	case "application/pkcs7-signature", "application/x-pkcs7-signature":
	case "application/octet-stream":
		if !strings.EqualFold(entityName(params, fields), "smime.p7s") {
			return nil, false
		}
	default:
		return nil, false
	}
	return decodedBody(fields, body, maxDetachedSignatureBytes+1), true
}

// cmsType is the content type of a CMS object, read from its first bytes; nil when it is not one.
func cmsType(der []byte) asn1.ObjectIdentifier {
	constructed, _, start, _, ok := berElement(der, 0, true)
	if !ok || !constructed || der[0] != 0x30 {
		return nil
	}
	var kind asn1.ObjectIdentifier
	if _, err := asn1.Unmarshal(der[start:], &kind); err != nil {
		return nil
	}
	return kind
}

// signedParts splits a multipart/signed body into the exact bytes of its two parts (RFC 1847): the line end before
// a delimiter belongs to the delimiter. False unless there are exactly two.
func signedParts(body []byte, boundary string) (signed, signature []byte, ok bool) {
	if boundary == "" {
		return nil, nil, false
	}
	delimiter := []byte("--" + boundary)
	type cut struct{ start, end int }
	var cuts []cut
	closed := false
	for start := 0; start < len(body) && !closed; {
		next := len(body)
		if index := bytes.IndexByte(body[start:], '\n'); index >= 0 {
			next = start + index + 1
		}
		if rest, found := bytes.CutPrefix(body[start:next], delimiter); found {
			rest = bytes.TrimRight(rest, " \t\r\n")
			closed = string(rest) == "--"
			if closed || len(rest) == 0 {
				cuts = append(cuts, cut{start, next})
			}
		}
		start = next
	}
	switch {
	case len(cuts) == 3 && closed:
	case len(cuts) == 2 && !closed: // the end is missing
		cuts = append(cuts, cut{len(body), len(body)})
	default:
		return nil, nil, false
	}
	part := func(from, to int) []byte {
		content := body[from:to]
		if trimmed, found := bytes.CutSuffix(content, []byte("\r\n")); found {
			return trimmed
		}
		return bytes.TrimSuffix(content, []byte("\n"))
	}
	return part(cuts[0].end, cuts[1].start), part(cuts[1].end, cuts[2].start), true
}

// unwrapped is the message with entity as its body: the original header fields without those that described the
// signed wrapper, then the entity with only the fields that describe it. A field of any other kind inside the
// signature would otherwise pass for one of the message's.
func unwrapped(fields [][]byte, entity []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(entity) + 4096)
	for _, field := range fields {
		if !describesContent(field) {
			out.Write(field)
		}
	}
	header, body, ok := splitHeader(entity)
	inner, clean := rawFields(header)
	if !ok || !clean {
		// No header section: all of it is text.
		out.WriteString("\r\n")
		out.Write(entity)
		return out.Bytes()
	}
	for _, field := range inner {
		if describesContent(field) {
			out.Write(field)
		}
	}
	out.WriteString("\r\n")
	out.Write(body)
	return out.Bytes()
}

// isMIMEEntity reports content that starts with a header section describing it, as every signed message's does.
func isMIMEEntity(content []byte) bool {
	header, _, ok := splitHeader(content)
	fields, clean := rawFields(header)
	if !ok || !clean {
		return false
	}
	for _, field := range fields {
		if describesContent(field) {
			return true
		}
	}
	return false
}

func describesContent(field []byte) bool {
	const prefix = "content-"
	return len(field) >= len(prefix) && strings.EqualFold(string(field[:len(prefix)]), prefix)
}

// splitHeader is an entity's header section, with its line ends, and what follows the blank line after it.
func splitHeader(raw []byte) (header, body []byte, ok bool) {
	for start := 0; start < len(raw); {
		index := bytes.IndexByte(raw[start:], '\n')
		if index < 0 {
			break
		}
		next := start + index + 1
		if len(bytes.TrimRight(raw[start:next], "\r\n")) == 0 {
			return raw[:start], raw[next:], true
		}
		start = next
	}
	return nil, nil, false
}

// rawFields is each field of a header section as it is written, folded lines and line ends included. Lines that
// are no field are left out, and clean is false.
func rawFields(header []byte) (fields [][]byte, clean bool) {
	clean = true
	open := false // whether a folded line continues a field that was kept
	for start := 0; start < len(header); {
		next := len(header)
		if index := bytes.IndexByte(header[start:], '\n'); index >= 0 {
			next = start + index + 1
		}
		line := header[start:next]
		switch {
		case line[0] == ' ' || line[0] == '\t':
			if open {
				last := fields[len(fields)-1]
				// The lines are adjacent in header, so the field grows in place.
				fields[len(fields)-1] = header[start-len(last) : next]
			} else {
				clean = false
			}
		case isFieldLine(line):
			fields = append(fields, line)
			open = true
		default:
			clean, open = false, false
		}
		start = next
	}
	return fields, clean
}

func isFieldLine(line []byte) bool {
	colon := bytes.IndexByte(line, ':')
	if colon <= 0 {
		return false
	}
	for _, char := range line[:colon] {
		if char <= ' ' || char > '~' {
			return false
		}
	}
	return true
}

// fieldValues are the values of every field called name, unfolded.
func fieldValues(fields [][]byte, name string) []string {
	var values []string
	for _, field := range fields {
		key, value, _ := strings.Cut(string(field), ":")
		if !strings.EqualFold(key, name) {
			continue
		}
		lines := strings.Split(value, "\n")
		for index := range lines {
			lines[index] = strings.TrimSpace(lines[index])
		}
		values = append(values, strings.TrimSpace(strings.Join(lines, " ")))
	}
	return values
}

func firstFieldValue(fields [][]byte, name string) string {
	if values := fieldValues(fields, name); len(values) > 0 {
		return values[0]
	}
	return ""
}

func entityType(fields [][]byte) (string, map[string]string) {
	mediaType, params, _ := mime.ParseMediaType(firstFieldValue(fields, "Content-Type"))
	return mediaType, params
}

func entityName(params map[string]string, fields [][]byte) string {
	if _, disposition, _ := mime.ParseMediaType(firstFieldValue(fields, "Content-Disposition")); disposition["filename"] != "" {
		return disposition["filename"]
	}
	return params["name"]
}

// onlyFromAddress is the message's From address when it has exactly one.
func onlyFromAddress(fields [][]byte) string {
	values := fieldValues(fields, "From")
	if len(values) != 1 {
		return ""
	}
	addresses, err := parseAddressList(values[0])
	if err != nil || len(addresses) != 1 {
		return ""
	}
	return addresses[0].Address
}

// decodedBody is an entity's body without its transfer encoding, at most limit bytes of it. A damaged end keeps
// what came before: the object's own lengths tell whether anything is missing.
func decodedBody(fields [][]byte, body []byte, limit int64) []byte {
	var reader io.Reader = bytes.NewReader(body)
	switch strings.ToLower(firstFieldValue(fields, "Content-Transfer-Encoding")) {
	case "base64":
		reader = base64.NewDecoder(base64.StdEncoding, &base64Alphabet{reader: reader})
	case "quoted-printable":
		reader = quotedprintable.NewReader(reader)
	}
	decoded, _ := io.ReadAll(io.LimitReader(reader, limit))
	return decoded
}

// canonicalLines ends every line with CRLF.
func canonicalLines(text []byte) []byte {
	out := make([]byte, 0, len(text)+len(text)/32)
	for index, char := range text {
		if char == '\n' && (index == 0 || text[index-1] != '\r') {
			out = append(out, '\r')
		}
		out = append(out, char)
	}
	return out
}

// boundedBER reports whether pkcs7.Parse can read data safely. That parser first copies the object into DER by
// recursion without any limit, and a few megabytes of nested containers would overflow the stack, which ends the
// process and cannot be recovered from. It also accepts an element that runs past the end of the one around it and
// then reads on from the outer end, so a small object could make it copy the same bytes thousands of times. This
// walks the elements in the same order as that parser and refuses both.
func boundedBER(data []byte) bool {
	type container struct {
		end        int
		indefinite bool
	}
	var open []container
	limit := len(data) // where the innermost container with a length ends
	offset := 0
	for elements := 1; elements <= maxBERElements; elements++ {
		constructed, indefinite, start, end, ok := berElement(data, offset, false)
		if !ok || end > limit {
			return false
		}
		if constructed && (indefinite || start < end) {
			if len(open) == maxBERDepth {
				return false
			}
			// One without a length ends where its last element does, which the container around it bounds.
			if indefinite {
				end = limit
			}
			open = append(open, container{end, indefinite})
			limit = end
			offset = start
			continue
		}
		offset = end
		for { // close every container this element was the last of
			if len(open) == 0 {
				return true
			}
			last := open[len(open)-1]
			if last.indefinite {
				if limit-offset < 2 {
					return false
				}
				if data[offset] != 0 || data[offset+1] != 0 {
					break
				}
				offset += 2
			} else if offset < last.end {
				break
			}
			open = open[:len(open)-1]
			limit = len(data)
			if len(open) > 0 {
				limit = open[len(open)-1].end
			}
		}
	}
	return false
}

// berElement reads one element's tag and length at offset. A partial object is only its first bytes, so its
// content may end past them.
func berElement(data []byte, offset int, partial bool) (constructed, indefinite bool, start, end int, ok bool) {
	at := func(index int) (byte, bool) {
		if index >= len(data) {
			return 0, false
		}
		return data[index], true
	}
	tag, ok := at(offset)
	if !ok {
		return false, false, 0, 0, false
	}
	constructed = tag&0x20 != 0
	offset++
	if tag&0x1F == 0x1F {
		for {
			char, ok := at(offset)
			if !ok {
				return false, false, 0, 0, false
			}
			offset++
			if char < 0x80 {
				break
			}
		}
	}
	first, ok := at(offset)
	if !ok {
		return false, false, 0, 0, false
	}
	offset++
	length := int(first)
	switch {
	case first == 0x80:
		if !constructed {
			return false, false, 0, 0, false
		}
		return true, true, offset, offset, true
	case first > 0x80:
		count := int(first & 0x7F)
		if count > 4 {
			return false, false, 0, 0, false
		}
		length = 0
		for index := range count {
			char, ok := at(offset + index)
			if !ok {
				return false, false, 0, 0, false
			}
			length = length<<8 | int(char)
		}
		offset += count
	}
	end = offset + length
	if length < 0 || (!partial && end > len(data)) {
		return false, false, 0, 0, false
	}
	return constructed, false, offset, end, true
}
