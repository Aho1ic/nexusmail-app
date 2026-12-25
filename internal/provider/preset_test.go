package provider

import (
	"errors"
	"strconv"
	"testing"

	"nexusmail/internal/ports"
)

// AuthType and ServerSavesSent are the two preset fields other code branches on,
// and both are silent when wrong.
//
// AuthType decides which of AddPassword/AddOAuth the transport routes to, and the
// wrong value answers a valid request with the misleading "provider requires
// OAuth2" 400 (or seals a refresh token nothing can use).
//
// ServerSavesSent decides whether the send worker APPENDs the delivered message to
// Sent. Marked true for a provider that does not file sent mail itself, every
// message the user sends vanishes from their Sent folder; marked false for one that
// does, every message appears in it twice. Neither shows up as an error.
//
// Hosts and ports are pinned in TestCreateAccountAcceptsEveryPasswordPreset, where
// they are observable as stored account rows.
func TestPresetAuthAndSentFiling(t *testing.T) {
	for _, tc := range []struct {
		provider        string
		authType        string
		serverSavesSent bool
	}{
		{"qq", "password", false},
		{"163", "password", false},
		{"126", "password", false},
		// This build keeps iCloud's app-specific-password fallback pending a
		// verified NexusMail authorization contract (2026-10-15 source check).
		// Its SMTP does not file sent mail, so this client has to APPEND.
		{"icloud", "password", false},
		// Yahoo files SMTP-sent mail itself. For AOL it is unverified, and a
		// duplicate is the lesser failure, so the client appends.
		{"yahoo", "password", true},
		{"aol", "password", false},
		{"gmail", "oauth2", true},
		{"outlook", "oauth2", true},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			preset, err := Get(tc.provider)
			if err != nil {
				t.Fatalf("Get(%q): %v", tc.provider, err)
			}
			if string(preset.Provider) != tc.provider {
				t.Errorf("Provider = %q, want %q: the map key and the value disagree", preset.Provider, tc.provider)
			}
			if preset.AuthType != tc.authType {
				t.Errorf("AuthType = %q, want %q", preset.AuthType, tc.authType)
			}
			if preset.ServerSavesSent != tc.serverSavesSent {
				t.Errorf("ServerSavesSent = %v, want %v", preset.ServerSavesSent, tc.serverSavesSent)
			}
		})
	}
}

// The name is lowercased before lookup, so a client that posts "126" or "iCloud"
// as the brand writes it resolves to the same preset. iCloud is the case that
// matters: it is the only provider whose own spelling is not all lower case.
func TestGetIsCaseInsensitive(t *testing.T) {
	for _, name := range []string{"iCloud", "ICLOUD", "icloud"} {
		preset, err := Get(name)
		if err != nil {
			t.Fatalf("Get(%q): %v", name, err)
		}
		if preset.Provider != "icloud" {
			t.Errorf("Get(%q) resolved to %q", name, preset.Provider)
		}
	}
}

// An unknown name must be refused as invalid input rather than falling through as a
// zero preset, which would build an account pointed at an empty host.
func TestGetRejectsUnknownProvider(t *testing.T) {
	preset, err := Get("fastmail")
	if !errors.Is(err, ports.ErrInvalidInput) {
		t.Fatalf("err = %v, want ErrInvalidInput", err)
	}
	if preset.Provider != "" || preset.IMAPHost != "" || preset.SMTPHost != "" {
		t.Errorf("a preset was returned for an unknown provider: %+v", preset)
	}
}

func TestReceiverAuthservIDsComeFromThePresets(t *testing.T) {
	if ids := ReceiverAuthservIDs("IMAP.gmail.com"); len(ids) != 1 || ids[0] != "mx.google.com" {
		t.Fatalf("gmail = %v", ids)
	}
	if ids := ReceiverAuthservIDs("imap.mail.me.com"); len(ids) != 1 || ids[0] != ".icloud.com" {
		t.Fatalf("icloud = %v", ids)
	}
	// Providers whose results are not yet confirmed from real messages, and servers no preset knows.
	for _, host := range []string{"imap.qq.com", "imap.163.com", "outlook.office365.com", "imap.example.test", ""} {
		if ids := ReceiverAuthservIDs(host); len(ids) != 0 {
			t.Fatalf("%q = %v", host, ids)
		}
	}
}

func TestPresetsRefuseAMalformedAuthservID(t *testing.T) {
	for _, id := range []string{"MX.google.com", "google", "*.icloud.com", "mx.google.com; dmarc=pass"} {
		data := `{"providers":[{"id":"x","domains":["x.test"],"imap":{"host":"imap.x.test","port":993,"tls":"tls"},` +
			`"smtp":{"host":"smtp.x.test","port":465,"tls":"tls"},"auth":["app_password"],"serverSavesSent":false,` +
			`"authservIDs":[` + strconv.Quote(id) + `]}]}`
		if _, _, err := loadPresets([]byte(data)); err == nil {
			t.Fatalf("%q was accepted", id)
		}
	}
}
