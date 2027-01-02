package totp

import (
	"encoding/base32"
	"net/url"
	"strings"
	"testing"
	"time"
)

// RFC 6238's SHA-1 vectors, cut to six digits.
func TestCodesAreTheStandards(t *testing.T) {
	secret := base32.StdEncoding.EncodeToString([]byte("12345678901234567890"))
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 1234567890: "005924", 20000000000: "353130"} {
		if got, err := Default().Code(secret, time.Unix(at, 0)); err != nil || got != want {
			t.Errorf("code at %d = %q, %v; want %q", at, got, err, want)
		}
	}
}

func TestURL(t *testing.T) {
	address, err := url.Parse(Default().URL("ABC", "Nexus Mail", "mail.example.com:8443"))
	if err != nil {
		t.Fatal(err)
	}
	query := address.Query()
	if address.Scheme != "otpauth" || address.Host != "totp" || address.Path != "/Nexus Mail:mail.example.com:8443" ||
		query.Get("secret") != "ABC" || query.Get("issuer") != "Nexus Mail" || query.Get("digits") != "6" || query.Get("period") != "30" {
		t.Fatalf("url = %s", address)
	}
	if strings.Contains(address.String(), "+") {
		t.Fatalf("a space is written as a plus: %s", address)
	}
}
