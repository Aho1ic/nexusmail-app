package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The parts of a published document something acts on, as types. The rest of a document is stored, signed and shown.

// MaxNoticeRunes bounds a sentence people read inside the app: longer ones do not fit the banner.
const MaxNoticeRunes = 120

// TemporaryMail is the `temporary_mail` section of a routes document: whether the official gateway makes new
// temporary mailboxes, and the sentence people get when it does not. Mailboxes that exist go on receiving.
type TemporaryMail struct {
	AcceptNew bool   `json:"accept_new"`
	Notice    string `json:"notice"`
}

// ParseTemporaryMail reads the section from a routes document. Without one, or with one that cannot be read or does
// not say, new mailboxes are accepted: only a document that plainly closes the service closes it.
func ParseTemporaryMail(body []byte) TemporaryMail {
	open := TemporaryMail{AcceptNew: true}
	var document struct {
		Section *struct {
			AcceptNew *bool  `json:"accept_new"`
			Notice    string `json:"notice"`
		} `json:"temporary_mail"`
	}
	if err := json.Unmarshal(body, &document); err != nil || document.Section == nil || document.Section.AcceptNew == nil {
		return open
	}
	return TemporaryMail{AcceptNew: *document.Section.AcceptNew, Notice: document.Section.Notice}
}

// validateTemporaryMail checks the section when a routes document has one.
func validateTemporaryMail(body map[string]any) error {
	raw, present := body["temporary_mail"]
	if !present {
		return nil
	}
	section, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("%w: temporary_mail is not an object", ErrSchemaInvalid)
	}
	accept, ok := section["accept_new"].(bool)
	if !ok {
		return fmt.Errorf("%w: temporary_mail needs accept_new, true or false", ErrSchemaInvalid)
	}
	notice, ok := section["notice"].(string)
	if _, given := section["notice"]; given && !ok {
		return fmt.Errorf("%w: the temporary_mail notice is not text", ErrSchemaInvalid)
	}
	if !accept && strings.TrimSpace(notice) == "" {
		return fmt.Errorf("%w: closing temporary mail needs a notice for the people it turns away", ErrSchemaInvalid)
	}
	return checkNotice(notice)
}

// checkNotice refuses a sentence that is too long or leads somewhere: a notice is read, not followed.
func checkNotice(text string) error {
	if utf8.RuneCountInString(text) > MaxNoticeRunes {
		return fmt.Errorf("%w: a notice is longer than %d characters", ErrSchemaInvalid, MaxNoticeRunes)
	}
	if strings.Contains(text, "://") || strings.ContainsFunc(text, breaksLine) {
		return fmt.Errorf("%w: a notice is one line of text without a link", ErrSchemaInvalid)
	}
	return nil
}

// breaksLine reports a character that ends a line or controls the terminal rather than being read.
func breaksLine(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }

// ClientConfig is an apps document: what every installed app reads without signing in. It can only take things away
// or say something. It carries no address and never touches a person's own mail.
type ClientConfig struct {
	Schema    int                       `json:"schema"`
	Platforms map[string]ClientPlatform `json:"platforms"`
	Switches  []ClientSwitch            `json:"switches"`
	Notices   []ClientNotice            `json:"notices"`
}

// MarshalJSON writes an empty part as an empty object or list, never as null: an app reads each of them as what it is
// declared to be, and one null would make it drop the whole document.
func (c ClientConfig) MarshalJSON() ([]byte, error) {
	type document ClientConfig
	if c.Platforms == nil {
		c.Platforms = map[string]ClientPlatform{}
	}
	if c.Switches == nil {
		c.Switches = []ClientSwitch{}
	}
	if c.Notices == nil {
		c.Notices = []ClientNotice{}
	}
	return json.Marshal(document(c))
}

// ClientPlatform is one platform's build floor. An app below MinimumBuild asks its user to update; it keeps working.
type ClientPlatform struct {
	MinimumBuild int `json:"minimum_build"`
}

// ClientSwitch turns one of ClientSwitches off, or on for a share of the installs.
type ClientSwitch struct {
	Name       string `json:"name"`
	Enabled    bool   `json:"enabled"`
	Percentage int    `json:"percentage"`
}

// ClientNotice is one sentence shown above the inbox while it is in force.
type ClientNotice struct {
	ID string `json:"id"`
	// Text is by language: `zh` is required, and `en` is what every other language gets, or `zh` without it.
	Text map[string]string `json:"text"`
	// Audience is all, ios or macos.
	Audience   string `json:"audience"`
	StartsAtMs int64  `json:"starts_at_ms"`
	EndsAtMs   int64  `json:"ends_at_ms"`
}

// ClientConfigSchema is the schema this build writes. An app ignores a document of a schema it does not know.
const ClientConfigSchema = 1

// ClientSwitches are the names an app knows. Each one stands for an official service the app can do without.
var ClientSwitches = []string{"official_translation", "official_alerts", "temporary_mail"}

// ClientPlatforms and ClientAudiences are the closed sets of the two fields.
var (
	ClientPlatforms = []string{"ios", "macos"}
	ClientAudiences = []string{"all", "ios", "macos"}
)

const maxClientNotices = 5

// validateApps checks an apps document: it must read as a ClientConfig, with no key that type does not have.
func validateApps(body map[string]any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSchemaInvalid, err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(encoded)))
	decoder.DisallowUnknownFields()
	var document ClientConfig
	if err := decoder.Decode(&document); err != nil {
		return fmt.Errorf("%w: %v", ErrSchemaInvalid, err)
	}
	if document.Schema != ClientConfigSchema {
		return fmt.Errorf("%w: apps documents have schema %d", ErrSchemaInvalid, ClientConfigSchema)
	}
	if document.Platforms == nil || document.Switches == nil || document.Notices == nil {
		return fmt.Errorf("%w: apps documents have platforms, switches and notices, each of them empty when there is nothing in it", ErrSchemaInvalid)
	}
	for name, platform := range document.Platforms {
		if !slices.Contains(ClientPlatforms, name) || platform.MinimumBuild < 0 {
			return fmt.Errorf("%w: platform %q", ErrSchemaInvalid, name)
		}
	}
	seen := map[string]bool{}
	for _, item := range document.Switches {
		if !slices.Contains(ClientSwitches, item.Name) || seen[item.Name] {
			return fmt.Errorf("%w: switch %q is unknown or given twice", ErrSchemaInvalid, item.Name)
		}
		if item.Percentage < 0 || item.Percentage > 100 {
			return fmt.Errorf("%w: switch %q percentage %d", ErrSchemaInvalid, item.Name, item.Percentage)
		}
		seen[item.Name] = true
	}
	if len(document.Notices) > maxClientNotices {
		return fmt.Errorf("%w: more than %d notices", ErrSchemaInvalid, maxClientNotices)
	}
	ids := map[string]bool{}
	for _, notice := range document.Notices {
		if notice.ID == "" || len(notice.ID) > 64 || ids[notice.ID] {
			return fmt.Errorf("%w: a notice needs an id of its own", ErrSchemaInvalid)
		}
		ids[notice.ID] = true
		if strings.TrimSpace(notice.Text["zh"]) == "" {
			return fmt.Errorf("%w: a notice needs its Chinese text", ErrSchemaInvalid)
		}
		for language, text := range notice.Text {
			if language != "zh" && language != "en" {
				return fmt.Errorf("%w: a notice is in zh and en, not %q", ErrSchemaInvalid, language)
			}
			if err := checkNotice(text); err != nil {
				return err
			}
		}
		if !slices.Contains(ClientAudiences, notice.Audience) {
			return fmt.Errorf("%w: notice audience %q", ErrSchemaInvalid, notice.Audience)
		}
		if notice.StartsAtMs <= 0 || notice.EndsAtMs <= notice.StartsAtMs {
			return fmt.Errorf("%w: a notice needs a start and a later end", ErrSchemaInvalid)
		}
	}
	return nil
}

// PublicSigner signs a document for readers that cannot hold a secret: the installed apps. Its key is of its own;
// the gateway's shared secret would let anyone who opened the app sign, and the access-token key has another job.
type PublicSigner struct{ key ed25519.PrivateKey }

// NewPublicSigner reads a base64 32-byte Ed25519 seed.
func NewPublicSigner(seed string) (*PublicSigner, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(seed))
	if err != nil || len(raw) != ed25519.SeedSize {
		return nil, errors.New("the client configuration key must be the base64 of 32 bytes")
	}
	return &PublicSigner{key: ed25519.NewKeyFromSeed(raw)}, nil
}

// PublicKey is the base64 of the key an app checks with (NEXUS_CLIENT_CONFIG_PUBLIC_KEY in apple/project.yml).
func (s *PublicSigner) PublicKey() string {
	return base64.StdEncoding.EncodeToString(s.key.Public().(ed25519.PublicKey))
}

// Sign covers the kind, the version and the exact body bytes.
func (s *PublicSigner) Sign(kind Kind, version int64, body []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(s.key, publicMessage(kind, version, body)))
}

// VerifyPublic checks a signature by Sign.
func VerifyPublic(publicKey string, kind Kind, version int64, body []byte, signature string) bool {
	key, err := base64.StdEncoding.DecodeString(publicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return false
	}
	presented, err := base64.StdEncoding.DecodeString(signature)
	return err == nil && ed25519.Verify(key, publicMessage(kind, version, body), presented)
}

// publicMessage is the signed text: a purpose line, the kind, the version, then the body, one per line.
func publicMessage(kind Kind, version int64, body []byte) []byte {
	head := "nexusmail-client-config-v1\n" + string(kind) + "\n" + strconv.FormatInt(version, 10) + "\n"
	return append([]byte(head), body...)
}
