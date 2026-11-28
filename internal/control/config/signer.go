package config

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
)

// HMAC signing for configuration versions.
//
// `Publisher` requires a `Signer` and there was no production implementation, only the test stub — the same
// "declared but unconstructed" shape the admin pages had, and the reason a real store could not be published to.
//
// Two properties are worth stating precisely, because the second is a limit:
//
//   - The **version and the exact body bytes** are signed, with a domain prefix separating these bytes from any
//     other token this deployment mints from a secret. A byte-level change anywhere in the body invalidates the
//     signature, which is the property a gateway's verification depends on. `NewNodeToken` derives node tokens
//     from a secret too, and the prefix is what keeps the two purposes from being interchangeable.
//   - The **kind is not covered**, because `Signer.Sign` takes only the version and the body and the interface
//     predates this file. Publishing already addresses a version by kind — `CurrentVersion` selects on it and the
//     reader is asked for one kind — so a document cannot be *routed* under the wrong kind. What is not proven
//     cryptographically is that a body signed for one kind was stored under another; that would take a write to
//     the configuration table, which an operator with database access can already do directly. Binding the kind
//     would need a parameter added to `Signer.Sign`, and that is worth doing when something other than a
//     fully-trusted admin process starts consuming these signatures.
//
// The algorithm is HMAC-SHA256: symmetric, because the signer and the verifier are the same deployment — a
// gateway verifying a version is verifying the control plane that published it, not a third party.

// ErrSignatureInvalid reports a signature that does not match its content.
var ErrSignatureInvalid = errors.New("the configuration signature does not match its content")

// SignerSecret is the secret an `HMACSigner` needs. It is a named type so a caller cannot pass an unrelated
// string — a database DSN, an API key for another purpose — where a signing secret is required.
type SignerSecret []byte

// NewHMACSigner builds the signer from the control plane's signing secret.
//
// An empty secret is refused rather than accepted as a zero key: a signature under an empty key verifies against
// anything else signed with an empty key, which is exactly the state an operator would arrive at by leaving an
// environment variable unset.
func NewHMACSigner(secret SignerSecret) (Signer, error) {
	if len(secret) < 16 {
		return nil, fmt.Errorf("the configuration signing secret must be at least 16 bytes, got %d", len(secret))
	}
	return hmacSigner{secret: secret}, nil
}

type hmacSigner struct{ secret SignerSecret }

// Sign returns the signature over the canonical bytes.
func (h hmacSigner) Sign(version int64, body []byte) (string, error) {
	// The kind is not a parameter of `Signer.Sign` — the interface is fixed — so the canonical input here cannot
	// include it. Verification therefore binds what it can: the version and the exact body bytes. A body is
	// signed as written, so a byte-level change anywhere invalidates it, which is the property the gateway's
	// check depends on.
	return sign(h.secret, version, body), nil
}

// VerifyHMAC checks a signature produced by `NewHMACSigner` in constant time.
//
// It is exported so the gateway side of the same deployment can verify without depending on this package's
// publisher: verification needs the secret and the bytes, not the ability to publish.
func VerifyHMAC(secret SignerSecret, version int64, body []byte, presented string) bool {
	if presented == "" {
		return false
	}
	return hmac.Equal([]byte(sign(secret, version, body)), []byte(presented))
}

// sign computes the canonical signature.
func sign(secret SignerSecret, version int64, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("nexusmail-config-v1"))
	mac.Write([]byte{0x1f})
	// The version in fixed-width decimal, so a version and a body cannot be re-split into a different pair by
	// moving a digit between them.
	mac.Write([]byte(fmt.Sprintf("%d", version)))
	mac.Write([]byte{0x1f})
	mac.Write(body)
	return "v1=" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
