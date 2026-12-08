package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultCacheBytes       = int64(2 << 30)
	defaultMaxOutboundBytes = int64(20 << 20)
)

type OAuthProvider struct {
	ClientID     string
	ClientSecret string
}

type Config struct {
	ListenAddr       string
	DataDir          string
	DatabasePath     string
	PublicURL        string
	APIKey           string
	MasterKey        []byte
	Google           OAuthProvider
	Microsoft        OAuthProvider
	BlobCacheBytes   int64
	MaxOutboundBytes int64
	SessionIdleTTL   time.Duration
	SessionMaxTTL    time.Duration
	ShutdownTimeout  time.Duration
	LogLevel         string
	MailProxyURL     string
	// TrustedProxies lists the hops allowed to set X-Forwarded-For. Empty means
	// the peer address is the client address, which is what a direct bind wants:
	// otherwise the login throttle can be sidestepped by forging the header.
	TrustedProxies []string
	// TranslateURL is an optional HTTP endpoint that accepts
	// {"text","target_lang"} and answers {"text"}. Empty disables the feature
	// and the API answers translate_not_configured.
	TranslateURL  string
	InboundSecret string
	// InboundKeyID is the `X-Nexus-Key-Id` the v2 ingress expects. It must match
	// the Cloudflare Worker's NEXUSMAIL_KEY_ID, otherwise every real delivery fails
	// signature verification with an unknown-key rejection. Defaults to "default"
	// so the embedded deployment works without extra configuration.
	InboundKeyID string
	// InboundDedupSecret derives the inbound content-dedup key. It is separate from
	// InboundSecret by design: rotating the transport signing key must not change the
	// dedup key of a delivery already in the spool (§9.5).
	InboundDedupSecret        string
	InboundMaxBytes           int64
	GatewayMXHost             string
	GatewayServerIPs          []string
	TempMailDefaultTTL        time.Duration
	TempMailExtendStep        time.Duration
	TempMailMaxLifetime       time.Duration
	TempMailRetention         time.Duration
	LMTPAddr                  string
	PolicyAllowPrivateTargets bool
	DNSResolver               string
}

// OAuthEnv returns the environment-supplied OAuth client for a provider, or a
// zero value when the deployment configured none. Callers resolve by provider
// name — the settings API and the OAuth manager both do — and without this each
// one carried its own switch over Google/Microsoft, which is one place per caller
// to forget when a third provider is added.
func (c Config) OAuthEnv(name string) OAuthProvider {
	switch name {
	case "gmail":
		return c.Google
	case "outlook":
		return c.Microsoft
	default:
		return OAuthProvider{}
	}
}

func Load() (Config, error) {
	dataDir := env("NEXUSMAIL_DATA_DIR", "./data")
	secrets, err := secretEnvs(
		"NEXUSMAIL_API_KEY", "NEXUSMAIL_MASTER_KEY",
		"NEXUSMAIL_INBOUND_SECRET", "NEXUSMAIL_INBOUND_DEDUP_SECRET",
		"NEXUSMAIL_GOOGLE_CLIENT_ID", "NEXUSMAIL_GOOGLE_CLIENT_SECRET",
		"NEXUSMAIL_MICROSOFT_CLIENT_ID", "NEXUSMAIL_MICROSOFT_CLIENT_SECRET",
		"NEXUSMAIL_MAIL_PROXY_URL",
	)
	if err != nil {
		return Config{}, err
	}
	cfg := Config{
		ListenAddr:       env("NEXUSMAIL_LISTEN_ADDR", ":8080"),
		DataDir:          dataDir,
		DatabasePath:     env("NEXUSMAIL_DATABASE_PATH", filepath.Join(dataDir, "mail.db")),
		PublicURL:        strings.TrimRight(env("NEXUSMAIL_PUBLIC_URL", "http://localhost:8080"), "/"),
		APIKey:           secrets["NEXUSMAIL_API_KEY"],
		BlobCacheBytes:   defaultCacheBytes,
		MaxOutboundBytes: defaultMaxOutboundBytes,
		SessionIdleTTL:   12 * time.Hour,
		SessionMaxTTL:    7 * 24 * time.Hour,
		ShutdownTimeout:  15 * time.Second,
		LogLevel:         env("NEXUSMAIL_LOG_LEVEL", "info"),
		MailProxyURL:     secrets["NEXUSMAIL_MAIL_PROXY_URL"],
		TrustedProxies:   splitList(os.Getenv("NEXUSMAIL_TRUSTED_PROXIES")),
		TranslateURL:     strings.TrimSpace(os.Getenv("NEXUSMAIL_TRANSLATE_URL")),
		Google: OAuthProvider{
			ClientID:     secrets["NEXUSMAIL_GOOGLE_CLIENT_ID"],
			ClientSecret: secrets["NEXUSMAIL_GOOGLE_CLIENT_SECRET"],
		},
		Microsoft: OAuthProvider{
			ClientID:     secrets["NEXUSMAIL_MICROSOFT_CLIENT_ID"],
			ClientSecret: secrets["NEXUSMAIL_MICROSOFT_CLIENT_SECRET"],
		},
	}
	if cfg.BlobCacheBytes, err = int64Env("NEXUSMAIL_BLOB_CACHE_BYTES", defaultCacheBytes); err != nil {
		return Config{}, err
	}
	if cfg.MaxOutboundBytes, err = int64Env("NEXUSMAIL_MAX_OUTBOUND_BYTES", defaultMaxOutboundBytes); err != nil {
		return Config{}, err
	}
	if len(cfg.APIKey) < 32 {
		return Config{}, errors.New("NEXUSMAIL_API_KEY must contain at least 32 characters")
	}
	key, err := base64.StdEncoding.DecodeString(secrets["NEXUSMAIL_MASTER_KEY"])
	if err != nil || len(key) != 32 {
		return Config{}, errors.New("NEXUSMAIL_MASTER_KEY must be a base64 encoded 32-byte key")
	}
	cfg.MasterKey = key
	if cfg.BlobCacheBytes < 0 || cfg.MaxOutboundBytes <= 0 {
		return Config{}, errors.New("cache and outbound size limits must be positive")
	}
	if err := validatePublicURL(cfg.PublicURL); err != nil {
		return Config{}, err
	}
	if err := validateTrustedProxies(cfg.TrustedProxies); err != nil {
		return Config{}, err
	}
	cfg.InboundSecret = secrets["NEXUSMAIL_INBOUND_SECRET"]
	if cfg.InboundSecret != "" && len(cfg.InboundSecret) < 32 {
		return Config{}, errors.New("NEXUSMAIL_INBOUND_SECRET must contain at least 32 characters")
	}
	cfg.InboundKeyID = strings.TrimSpace(os.Getenv("NEXUSMAIL_INBOUND_KEY_ID"))
	if cfg.InboundKeyID == "" {
		cfg.InboundKeyID = "default"
	}
	cfg.InboundDedupSecret = secrets["NEXUSMAIL_INBOUND_DEDUP_SECRET"]
	if cfg.InboundDedupSecret != "" && len(cfg.InboundDedupSecret) < 32 {
		return Config{}, errors.New("NEXUSMAIL_INBOUND_DEDUP_SECRET must contain at least 32 characters")
	}
	inboundMaxDefault := int64(10485760)
	if cfg.MaxOutboundBytes < inboundMaxDefault {
		inboundMaxDefault = cfg.MaxOutboundBytes
	}
	if cfg.InboundMaxBytes, err = int64Env("NEXUSMAIL_INBOUND_MAX_BYTES", inboundMaxDefault); err != nil {
		return Config{}, err
	}
	if cfg.InboundMaxBytes <= 0 || cfg.InboundMaxBytes > cfg.MaxOutboundBytes {
		return Config{}, errors.New("NEXUSMAIL_INBOUND_MAX_BYTES must be positive and <= NEXUSMAIL_MAX_OUTBOUND_BYTES")
	}
	cfg.GatewayMXHost = strings.TrimSpace(os.Getenv("NEXUSMAIL_GATEWAY_MX_HOST"))
	cfg.GatewayServerIPs = splitList(os.Getenv("NEXUSMAIL_GATEWAY_SERVER_IPS"))
	if err := validateIPs(cfg.GatewayServerIPs); err != nil {
		return Config{}, err
	}
	if cfg.TempMailDefaultTTL, err = durationEnv("NEXUSMAIL_TEMPMAIL_DEFAULT_TTL", 30*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.TempMailDefaultTTL <= 0 {
		return Config{}, errors.New("NEXUSMAIL_TEMPMAIL_DEFAULT_TTL must be positive")
	}
	if cfg.TempMailExtendStep, err = durationEnv("NEXUSMAIL_TEMPMAIL_EXTEND_STEP", 30*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.TempMailExtendStep <= 0 {
		return Config{}, errors.New("NEXUSMAIL_TEMPMAIL_EXTEND_STEP must be positive")
	}
	if cfg.TempMailMaxLifetime, err = durationEnv("NEXUSMAIL_TEMPMAIL_MAX_LIFETIME", 24*time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.TempMailMaxLifetime < 0 {
		return Config{}, errors.New("NEXUSMAIL_TEMPMAIL_MAX_LIFETIME cannot be negative")
	}
	if cfg.TempMailRetention, err = durationEnv("NEXUSMAIL_TEMPMAIL_RETENTION", 720*time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.TempMailRetention <= 0 {
		return Config{}, errors.New("NEXUSMAIL_TEMPMAIL_RETENTION must be positive")
	}
	cfg.LMTPAddr = strings.TrimSpace(os.Getenv("NEXUSMAIL_LMTP_ADDR"))
	cfg.PolicyAllowPrivateTargets = boolEnv("NEXUSMAIL_POLICY_ALLOW_PRIVATE_TARGETS", false)
	cfg.DNSResolver = strings.TrimSpace(os.Getenv("NEXUSMAIL_DNS_RESOLVER"))
	if err := validateDNSResolver(cfg.DNSResolver); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// validateDNSResolver accepts the two spellings domain verification dials, host and
// host:port (port 53 when omitted). A typo here would otherwise surface only as
// every domain check failing with a dial error.
func validateDNSResolver(value string) error {
	if value == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		host, port = strings.Trim(value, "[]"), "53"
	}
	number, portErr := strconv.Atoi(port)
	if host == "" || strings.ContainsAny(host, " /\t") || portErr != nil || number < 1 || number > 65535 {
		return fmt.Errorf("invalid NEXUSMAIL_DNS_RESOLVER %q: want host or host:port", value)
	}
	return nil
}

func validateIPs(ips []string) error {
	for _, ip := range ips {
		if net.ParseIP(ip) == nil {
			return fmt.Errorf("invalid IP in NEXUSMAIL_GATEWAY_SERVER_IPS: %q", ip)
		}
	}
	return nil
}

func durationEnv(key string, defaultVal time.Duration) (time.Duration, error) {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return defaultVal, nil
	}
	d, err := time.ParseDuration(val)
	if err != nil {
		return 0, fmt.Errorf("%s is not a valid duration: %w", key, err)
	}
	return d, nil
}

func boolEnv(key string, defaultVal bool) bool {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return defaultVal
	}
	return strings.EqualFold(val, "true") || val == "1"
}

// validatePublicURL rejects a public URL that cannot serve the two jobs it has:
// deciding same-origin for cookie-authenticated mutations, and forming the OAuth
// redirect URI by concatenation. Both silently misbehave on a malformed value —
// every state-changing request answers 403, or the provider rejects the redirect —
// so this is checked at startup instead of surfacing much later as a runtime denial.
// A path is refused because no route is served under a base path; accepting one
// would build a redirect URI that does not resolve.
func validatePublicURL(value string) error {
	parsed, err := url.Parse(value)
	if err != nil {
		return fmt.Errorf("NEXUSMAIL_PUBLIC_URL is not a valid URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errors.New("NEXUSMAIL_PUBLIC_URL must use http or https")
	}
	if parsed.Hostname() == "" {
		return errors.New("NEXUSMAIL_PUBLIC_URL must include a host")
	}
	if parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("NEXUSMAIL_PUBLIC_URL must be a scheme, host and optional port only")
	}
	if port := parsed.Port(); port != "" {
		number, convErr := strconv.Atoi(port)
		if convErr != nil || number < 1 || number > 65535 {
			return errors.New("NEXUSMAIL_PUBLIC_URL has an invalid port")
		}
	}
	return nil
}

// validateTrustedProxies refuses at startup what gin would otherwise refuse at
// route setup. A rejected list is not a partial one: gin ends up with no trusted
// CIDR at all, so ClientIP() falls back to the peer address — behind a reverse
// proxy that is the proxy itself, and every client in the deployment then shares
// one login-throttle bucket. Five requests from anywhere lock the real user out
// with no credential involved, which is why a typo here has to stop the process
// instead of downgrading it.
//
// The two branches mirror gin's own parse: an entry containing "/" is a CIDR,
// anything else is a bare address that gin widens to /32 or /128. Accepting
// something gin later rejects would put the silent downgrade back.
func validateTrustedProxies(entries []string) error {
	for _, entry := range entries {
		if strings.Contains(entry, "/") {
			if _, _, err := net.ParseCIDR(entry); err != nil {
				return fmt.Errorf("NEXUSMAIL_TRUSTED_PROXIES entry %q is not a valid CIDR: %w", entry, err)
			}
			continue
		}
		if net.ParseIP(entry) == nil {
			return fmt.Errorf("NEXUSMAIL_TRUSTED_PROXIES entry %q is not a valid IP address", entry)
		}
	}
	return nil
}

// splitList reads a comma separated setting, dropping blanks so a trailing comma
// or a value of " " cannot turn into an entry that matches nothing.
func splitList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

// secretEnv reads a secret from KEY_FILE when that is set, else from KEY. A
// _FILE that names an unreadable path is an error rather than a fall back to the
// plain variable: the file is the deployment's real source, so a failed read means
// the mount that was meant to supply it is broken. Falling back hid that — an
// unreadable OAuth secret left the process up with OAuth silently unconfigured,
// and the user only saw "not configured" much later, from the authorize button.
func secretEnv(key string) (string, error) {
	if path := strings.TrimSpace(os.Getenv(key + "_FILE")); path != "" {
		value, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read %s_FILE: %w", key, err)
		}
		return strings.TrimSpace(string(value)), nil
	}
	return strings.TrimSpace(os.Getenv(key)), nil
}

// secretEnvs resolves several secrets, stopping at the first unreadable _FILE so
// the message names the setting the operator has to fix.
func secretEnvs(keys ...string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		value, err := secretEnv(key)
		if err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, nil
}

func int64Env(key string, fallback int64) (int64, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, errors.New(key + " must be an integer")
	}
	return n, nil
}
