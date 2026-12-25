package mobilebridge

import (
	"bytes"
	"context"
	"net"
	netmail "net/mail"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-msgauth/dkim"
	"golang.org/x/net/publicsuffix"
)

const (
	// dkimBudget bounds the whole check, every key lookup included. The mail itself never waits for it, but AutoFill
	// does (the notification extension has a few seconds in all), and a slow resolver must cost a verification, not the
	// code: on timeout the message is simply not marked as signed.
	dkimBudget = 3 * time.Second
	// dkimMaxSignatures caps the signatures checked per message, so a message carrying many cannot make the
	// device do many lookups.
	dkimMaxSignatures = 4
)

// maxSignatureChecks is how many checks are remembered. The app asks for the result of each right after the fetch
// that began it, so only checks nobody asks about are ever dropped.
const maxSignatureChecks = 64

type signatureCheck struct {
	done   chan struct{}
	domain string // written before done is closed
}

var signatureChecks struct {
	sync.Mutex
	last  int64
	known map[int64]*signatureCheck
}

// beginSignatureCheck checks raw's signature (signedByDomain) beside whatever the caller does next, and returns the
// number SignedBy takes; zero when raw has no signature. The text of a mail with a code used to wait for the DNS
// lookups in it, up to dkimBudget, which also ends the goroutine here.
func beginSignatureCheck(raw []byte) int64 {
	message, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil || len(message.Header["Dkim-Signature"]) == 0 {
		return 0
	}
	check := &signatureCheck{done: make(chan struct{})}
	signatureChecks.Lock()
	defer signatureChecks.Unlock()
	signatureChecks.last++
	id := signatureChecks.last
	if signatureChecks.known == nil {
		signatureChecks.known = map[int64]*signatureCheck{}
	}
	signatureChecks.known[id] = check
	delete(signatureChecks.known, id-maxSignatureChecks)
	go func() {
		defer close(check.done)
		check.domain = signedByDomain(raw)
	}()
	return id
}

// SignedBy waits for a check a fetch began (ParsedMessage.SignatureCheck) and returns the domain whose DKIM signature
// verified on the device and vouches for the message's From address (signedByDomain); empty when it did not verify, or
// the check is not known any more.
func SignedBy(check int64) string {
	signatureChecks.Lock()
	begun := signatureChecks.known[check]
	signatureChecks.Unlock()
	if begun == nil {
		return ""
	}
	<-begun.done
	return begun.domain
}

// dkimLookup resolves a DKIM key record. A variable so tests answer from a fixed table instead of DNS.
var dkimLookup = keptLookup(net.DefaultResolver.LookupTXT, time.Now)

// dkimKeyLife is how long a key found in DNS is used without asking again. A service sends its codes minutes apart, and
// on some networks each question takes over a second. A sender who withdraws a key gives the world its record's own time
// to notice, commonly an hour or more.
const (
	dkimKeyLife = time.Hour
	maxDKIMKeys = 128
)

// keptLookup is lookup with its answers kept for dkimKeyLife. A question that failed is asked again.
func keptLookup(
	lookup func(context.Context, string) ([]string, error), now func() time.Time,
) func(context.Context, string) ([]string, error) {
	type answer struct {
		records []string
		until   time.Time
	}
	var mu sync.Mutex
	kept := map[string]answer{}
	return func(ctx context.Context, name string) ([]string, error) {
		mu.Lock()
		found, ok := kept[name]
		mu.Unlock()
		if ok && now().Before(found.until) {
			return found.records, nil
		}
		records, err := lookup(ctx, name)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		if len(kept) >= maxDKIMKeys {
			clear(kept)
		}
		kept[name] = answer{records, now().Add(dkimKeyLife)}
		return records, nil
	}
}

// signedByDomain returns the domain whose DKIM signature on raw verified on this device and vouches for the
// message's From address, or "" when there is none.
//
// The From header is text the sender wrote; a valid signature is the sending domain's own statement that it sent
// these headers and this body. The client uses this to treat a verification code as coming from its sender's
// domain without asking the person first (review round 3, S09). The signature counts only when:
//
//   - it verifies against the key published in DNS, and covers the From field (the library refuses otherwise);
//   - its signing domain (d=) is the From domain or a parent of it: the owner of example.com controls
//     mail.example.com, but a subdomain's signer does not speak for its parent;
//   - the signing domain is a registrable domain, not a public suffix (d=co.uk vouches for nobody);
//   - it covers the whole body: a signature limited to a body prefix (l=) would let anyone who holds one such
//     message append a code of their own below the signed part;
//   - it covers the Subject field: the code may be read from the subject, and a signature that leaves it out lets
//     anyone who holds one such message put a code of their own there (2026-12-01 R05).
//
// There is exactly one From address and at most one Subject field; a message with several is refused, as DMARC
// does for From. A signature covers only the last Subject field, while a reader shows the first.
func signedByDomain(raw []byte) string {
	from := singleFromDomain(raw)
	if from == "" || !atMostOneSubject(raw) {
		return ""
	}
	limited := limitedBodySigners(raw)
	ctx, cancel := context.WithTimeout(context.Background(), dkimBudget)
	defer cancel()
	verifications, err := dkim.VerifyWithOptions(bytes.NewReader(raw), &dkim.VerifyOptions{
		LookupTXT:        func(name string) ([]string, error) { return dkimLookup(ctx, name) },
		MaxVerifications: dkimMaxSignatures,
	})
	if err != nil && err != dkim.ErrTooManySignatures {
		return ""
	}
	for _, verification := range verifications {
		if verification == nil || verification.Err != nil {
			continue
		}
		domain := strings.TrimSuffix(strings.ToLower(verification.Domain), ".")
		if limited[domain] || !registrable(domain) || !signsField(verification.HeaderKeys, "subject") {
			continue
		}
		if from == domain || strings.HasSuffix(from, "."+domain) {
			return domain
		}
	}
	return ""
}

// singleFromDomain is the domain of the message's one From address, lowercased, or "" when there is not exactly
// one parseable address.
func singleFromDomain(raw []byte) string {
	message, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	if len(message.Header["From"]) != 1 {
		return ""
	}
	addresses, err := message.Header.AddressList("From")
	if err != nil || len(addresses) != 1 {
		return ""
	}
	at := strings.LastIndexByte(addresses[0].Address, '@')
	if at < 0 {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(addresses[0].Address[at+1:]), ".")
}

// atMostOneSubject reports whether the message has no more than one Subject field.
func atMostOneSubject(raw []byte) bool {
	message, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	return len(message.Header["Subject"]) <= 1
}

// signsField reports whether a signature's h= list names the field.
func signsField(keys []string, field string) bool {
	for _, key := range keys {
		if strings.EqualFold(strings.TrimSpace(key), field) {
			return true
		}
	}
	return false
}

// limitedBodySigners lists the signing domains of DKIM-Signature fields that carry a body length (l=).
func limitedBodySigners(raw []byte) map[string]bool {
	limited := map[string]bool{}
	message, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return limited
	}
	for _, value := range message.Header["Dkim-Signature"] {
		tags := map[string]string{}
		for _, part := range strings.Split(value, ";") {
			name, tagValue, ok := strings.Cut(part, "=")
			if !ok {
				continue
			}
			tags[strings.ToLower(strings.Join(strings.Fields(name), ""))] = strings.Join(strings.Fields(tagValue), "")
		}
		if _, hasLength := tags["l"]; hasLength {
			limited[strings.TrimSuffix(strings.ToLower(tags["d"]), ".")] = true
		}
	}
	return limited
}

// registrable reports whether domain is at or below a registrable domain (example.com, example.co.uk), not a
// public suffix such as com or co.uk.
func registrable(domain string) bool {
	if domain == "" {
		return false
	}
	_, err := publicsuffix.EffectiveTLDPlusOne(domain)
	return err == nil
}
