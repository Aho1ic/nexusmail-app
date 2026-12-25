package provider

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"nexusmail/internal/domain"
)

// presets.json is the one list of mail-provider presets for the server and the apps. The apps compile a generated
// copy (apple/Packages/NexusFeatures/Sources/NexusFeatures/Accounts/ProviderPresetData.swift), which
// TestSwiftPresetsMatchTheJSON keeps identical; edit the JSON, never the Swift.
//
//go:embed presets.json
var presetsJSON []byte

// Auth methods a preset can list, in the order the provider prefers them. Each client takes the first one it
// implements: the server has OAuth, the apps have passwords, so the same Gmail entry is OAuth here and an app
// password on the phone.
const (
	AuthOAuth2            = "oauth2"
	AuthAuthorizationCode = "authorization_code"
	AuthAppPassword       = "app_password"
)

type Preset struct {
	Provider    domain.Provider
	Domains     []string
	IMAPHost    string
	IMAPPort    int
	IMAPTLSMode string
	SMTPHost    string
	SMTPPort    int
	SMTPTLSMode string
	// AuthMethods are the provider's sign-in methods, preferred first.
	AuthMethods []string
	// AuthType is how the server signs in: "oauth2" when the provider prefers OAuth, otherwise "password" (an
	// authorization code or app password).
	AuthType        string
	ServerSavesSent bool
	// AuthservIDs are the authserv-ids this provider writes its own Authentication-Results under: an exact name, or
	// one starting with "." for any name below it. Only a provider that always writes its results is listed; for
	// one that may write none, the topmost result could be the sender's (mail.ReceiverSenderAuth).
	AuthservIDs []string
}

// AcceptsPassword reports whether the provider takes an authorization code or app password at all, which is what
// a client without OAuth (the apps, the official watcher) needs.
func (p Preset) AcceptsPassword() bool {
	return slices.Contains(p.AuthMethods, AuthAuthorizationCode) || slices.Contains(p.AuthMethods, AuthAppPassword)
}

type presetFile struct {
	Providers []presetEntry `json:"providers"`
}

type presetServer struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	TLS  string `json:"tls"`
}

type presetEntry struct {
	ID              string       `json:"id"`
	Domains         []string     `json:"domains"`
	IMAP            presetServer `json:"imap"`
	SMTP            presetServer `json:"smtp"`
	Auth            []string     `json:"auth"`
	ServerSavesSent bool         `json:"serverSavesSent"`
	AuthservIDs     []string     `json:"authservIDs,omitempty"`
	Note            string       `json:"note"`
}

var presetEntries, presets = mustLoadPresets(presetsJSON)

func mustLoadPresets(data []byte) ([]presetEntry, map[domain.Provider]Preset) {
	entries, loaded, err := loadPresets(data)
	if err != nil {
		panic("internal/provider/presets.json: " + err.Error())
	}
	return entries, loaded
}

// loadPresets parses and checks the preset file. A bad entry is a build-time mistake, so the package refuses to
// load rather than serving a preset with an empty host or an unencrypted connection.
func loadPresets(data []byte) ([]presetEntry, map[domain.Provider]Preset, error) {
	var file presetFile
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		return nil, nil, err
	}
	loaded := make(map[domain.Provider]Preset, len(file.Providers))
	seenDomains := map[string]string{}
	for _, entry := range file.Providers {
		id := domain.Provider(entry.ID)
		if entry.ID == "" || entry.ID != strings.ToLower(entry.ID) {
			return nil, nil, fmt.Errorf("provider id %q must be lower case", entry.ID)
		}
		if _, dup := loaded[id]; dup {
			return nil, nil, fmt.Errorf("provider %q is listed twice", entry.ID)
		}
		for _, server := range []presetServer{entry.IMAP, entry.SMTP} {
			if server.Host == "" || server.Port <= 0 || server.Port > 65535 || (server.TLS != "tls" && server.TLS != "starttls") {
				return nil, nil, fmt.Errorf("provider %q has an unusable server %+v", entry.ID, server)
			}
		}
		if len(entry.Auth) == 0 {
			return nil, nil, fmt.Errorf("provider %q lists no auth method", entry.ID)
		}
		for _, method := range entry.Auth {
			if method != AuthOAuth2 && method != AuthAuthorizationCode && method != AuthAppPassword {
				return nil, nil, fmt.Errorf("provider %q lists unknown auth method %q", entry.ID, method)
			}
		}
		for _, name := range entry.Domains {
			if name != strings.ToLower(name) || !strings.Contains(name, ".") {
				return nil, nil, fmt.Errorf("provider %q has a malformed domain %q", entry.ID, name)
			}
			if owner, dup := seenDomains[name]; dup {
				return nil, nil, fmt.Errorf("domain %q belongs to both %q and %q", name, owner, entry.ID)
			}
			seenDomains[name] = entry.ID
		}
		for _, id := range entry.AuthservIDs {
			name := strings.TrimPrefix(id, ".")
			if id != strings.ToLower(id) || !strings.Contains(name, ".") || strings.ContainsAny(id, " ;=*") {
				return nil, nil, fmt.Errorf("provider %q has a malformed authserv-id %q", entry.ID, id)
			}
		}
		authType := "password"
		if entry.Auth[0] == AuthOAuth2 {
			authType = "oauth2"
		}
		loaded[id] = Preset{
			Provider: id, Domains: slices.Clone(entry.Domains),
			IMAPHost: entry.IMAP.Host, IMAPPort: entry.IMAP.Port, IMAPTLSMode: serverTLSMode(entry.IMAP.TLS),
			SMTPHost: entry.SMTP.Host, SMTPPort: entry.SMTP.Port, SMTPTLSMode: serverTLSMode(entry.SMTP.TLS),
			AuthMethods: slices.Clone(entry.Auth), AuthType: authType, ServerSavesSent: entry.ServerSavesSent,
			AuthservIDs: slices.Clone(entry.AuthservIDs),
		}
	}
	return file.Providers, loaded, nil
}

// serverTLSMode maps the file's "tls"/"starttls" to the server's "implicit"/"starttls".
func serverTLSMode(mode string) string {
	if mode == "tls" {
		return "implicit"
	}
	return mode
}

// ReceiverAuthservIDs returns the authserv-ids of the provider whose IMAP server is imapHost, or none when the host
// is not a preset's or the provider is not known to write its own Authentication-Results.
func ReceiverAuthservIDs(imapHost string) []string {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(imapHost)), ".")
	for _, preset := range presets {
		if host != "" && preset.IMAPHost == host {
			return slices.Clone(preset.AuthservIDs)
		}
	}
	return nil
}
