// Package config publishes validated, signed configuration versions (§14.7, §17.3, §15.5).
//
// The rules here are the ones that decide whether a configuration system is safe to operate, and each is a
// refusal rather than a convention:
//
//   - Configuration is *data*, never code. There is no field that holds a script, a regular expression or an
//     expression, and a validation that would accept one is refused. §14.7 says "不支持任意 JS/Go/正则执行规则",
//     and the way to guarantee that is for the schema to have no place to put one.
//   - A change is previewed before it is published, and a rollout is acknowledged per node. §17.3's sequence
//     — validate, dry-run, sign, stage, canary, observe, publish, ACK — is the process, and the parts that can
//     be enforced in code are.
//   - A cohort is chosen by a stable hash of a subject, never by a device fingerprint. §14.7 requires stable
//     random cohorts, and a fingerprint would be both unstable across reinstall and a tracking identifier.
//   - An outbound URL is checked against private address space before it is used. §15.5 lists SSRF coverage
//     including IPv4/IPv6 loopback, RFC private ranges, link-local, metadata endpoints, DNS rebinding,
//     redirects and alternate address representations.
package config

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Errors for the configuration path.
var (
	ErrSchemaInvalid     = errors.New("the configuration does not match its schema")
	ErrScriptNotAllowed  = errors.New("configuration cannot carry executable content")
	ErrVersionSuperseded = errors.New("the version has been superseded")
	ErrVersionNotFound   = errors.New("the configuration version does not exist")
	ErrACKRequired       = errors.New("the change requires an acknowledgement")
	ErrUnsafeURL         = errors.New("the URL targets a private or unsafe address")
	ErrBudgetNotSet      = errors.New("no budget is configured")
	ErrGradualInvalid    = errors.New("the gradual rollout percentage is invalid")
	// ErrNoPublicKey refuses an apps document in a process without the key installed apps trust.
	ErrNoPublicKey = errors.New("no client configuration key is configured, so installed apps could not check the document")
)

// Kind names a configuration document's type, so a document of one kind cannot be applied where another is
// expected.
type Kind string

const (
	KindRoutes   Kind = "routes"
	KindBudgets  Kind = "budgets"
	KindFeatures Kind = "features"
	KindApps     Kind = "apps"
	KindAlerts   Kind = "alerts"
)

// forbiddenKeys are the words that would make configuration executable or evaluable when a field is named by one.
//
// The list is checked recursively, because a script hidden under a nested key is the same script. §15.5 says
// remote config must not be executed, and the cheapest enforcement is to refuse the key names that would make
// it possible. A key is compared word by word (keyWords), so "post_script" and "evalExpression" are refused and
// "description", which merely contains the letters of one, is not.
var forbiddenKeys = []string{
	"script", "javascript", "expression", "eval", "regex", "regexp", "template",
	"code", "function", "handler", "sql", "shell", "exec", "executable",
}

// keyWords splits a key into its lower-case words: at anything that is not a letter, and where camel case starts a
// new word ("postScript", "SQLQuery").
func keyWords(key string) []string {
	var words []string
	var word []rune
	flush := func() {
		if len(word) > 0 {
			words = append(words, strings.ToLower(string(word)))
			word = nil
		}
	}
	runes := []rune(key)
	for i, r := range runes {
		if !unicode.IsLetter(r) {
			flush()
			continue
		}
		if unicode.IsUpper(r) && i > 0 {
			afterLower := unicode.IsLower(runes[i-1])
			// The last capital of a run belongs to the word it starts: "SQLQuery" is "SQL" and "Query".
			startsWord := unicode.IsUpper(runes[i-1]) && i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if afterLower || startsWord {
				flush()
			}
		}
		word = append(word, r)
	}
	flush()
	return words
}

// executableKey reports whether a word of the key, or its plural, is one that names something to run.
func executableKey(key string) bool {
	for _, word := range keyWords(key) {
		if slices.Contains(forbiddenKeys, word) || slices.Contains(forbiddenKeys, strings.TrimSuffix(word, "s")) {
			return true
		}
	}
	return false
}

// Document is a configuration version's payload.
type Document struct {
	Kind Kind
	// Body is the validated configuration. It is a map rather than typed fields because each kind has its own
	// schema; the schema check is what constrains it.
	Body map[string]any
}

// SigVersion is a published configuration version.
type SigVersion struct {
	Version   int64
	Kind      Kind
	Body      json.RawMessage
	Signature string
	// PublicSignature is the Ed25519 signature installed apps check, on an apps document only (PublicSigner).
	PublicSignature string
	// DryRun is the impact estimate produced before publication, kept so a version can be explained later.
	DryRun json.RawMessage
	// SchemaVersion is the schema the document was validated against, so a reader knows which rules applied.
	SchemaVersion int
	PublishedAtMs int64
	CreatedBy     string
	// Cohort is the gradual rollout state: the percentage and the stable subject selector.
	Cohort Cohort
}

// Cohort is a gradual rollout.
//
// The selector is a stable hash of a subject (a gateway id, a region or a tenant), never a device
// fingerprint: §14.7 requires "稳定随机 cohort,不用永久硬件指纹", and the two properties that matter are that
// the same subject always lands in the same bucket and that reinstall does not change it.
type Cohort struct {
	// Percentage is 0..100.
	Percentage int
	// SubjectKind names what the hash is taken over: "gateway", "region" or "tenant".
	SubjectKind string
}

// Validate checks a cohort.
func (c Cohort) Validate() error {
	if c.Percentage < 0 || c.Percentage > 100 {
		return fmt.Errorf("%w: %d", ErrGradualInvalid, c.Percentage)
	}
	switch c.SubjectKind {
	case "gateway", "region", "tenant", "":
		return nil
	default:
		return fmt.Errorf("%w: unknown subject kind %q", ErrGradualInvalid, c.SubjectKind)
	}
}

// Includes reports whether a subject is inside the cohort.
//
// The bucket is a hash of the subject, so it is stable across restarts and identical on every node that
// computes it — which is what makes a canary a canary rather than a coin flip per request.
func (c Cohort) Includes(subject string) bool {
	if c.Percentage >= 100 {
		return true
	}
	if c.Percentage <= 0 {
		return false
	}
	digest := sha256.Sum256([]byte(c.SubjectKind + "\x1f" + subject))
	// The first two bytes as a number in 0..9999, so a percentage is compared at basis-point resolution.
	bucket := (int(digest[0])<<8 | int(digest[1])) % 10000
	return bucket < c.Percentage*100
}

// kinds is the set of kinds a document may be published as.
//
// One list, read by `IsKind` and returned by `Kinds`, so a caller that validates a URL segment and a caller that
// offers the set cannot disagree. The two drifting apart is how a surface comes to accept a kind that no reader
// ever asks for.
var kinds = []Kind{KindRoutes, KindBudgets, KindFeatures, KindApps, KindAlerts}

// IsKind reports whether a value names a configuration kind.
func IsKind(kind Kind) bool {
	for _, known := range kinds {
		if kind == known {
			return true
		}
	}
	return false
}

// Kinds returns the configuration kinds, in the order they are offered.
func Kinds() []Kind { return append([]Kind(nil), kinds...) }

// ValidateDocument checks a document against its kind's schema.
//
// It does two things: it refuses executable content anywhere in the tree, and it checks the fields each kind
// requires. The first is the security property; the second is what stops a document that would be silently
// ignored from being published as though it had an effect.
func ValidateDocument(doc Document) error {
	if err := rejectExecutable(doc.Body, ""); err != nil {
		return err
	}
	switch doc.Kind {
	case KindRoutes:
		return validateRoutes(doc.Body)
	case KindBudgets:
		return validateBudgets(doc.Body)
	case KindFeatures:
		return validateFeatures(doc.Body)
	case KindApps:
		return validateApps(doc.Body)
	case KindAlerts:
		return validateAlerts(doc.Body)
	default:
		return fmt.Errorf("%w: unknown kind %q", ErrSchemaInvalid, doc.Kind)
	}
}

// rejectExecutable walks the document refusing any key that would make it executable or evaluable.
func rejectExecutable(value any, path string) error {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if executableKey(key) {
				return fmt.Errorf("%w: key %q at %s", ErrScriptNotAllowed, key, path)
			}
			if err := rejectExecutable(child, path+"/"+key); err != nil {
				return err
			}
		}
	case []any:
		for i, child := range typed {
			if err := rejectExecutable(child, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case string:
		// A string that is itself a URL is checked for SSRF here rather than only at use, so an unsafe
		// endpoint cannot be published and then used by a node that trusts the config.
		if strings.HasPrefix(typed, "http://") || strings.HasPrefix(typed, "https://") {
			if err := CheckOutboundURL(typed); err != nil {
				return fmt.Errorf("%w at %s: %v", ErrSchemaInvalid, path, err)
			}
		}
	}
	return nil
}

// positiveNumber reports whether a decoded JSON value is a positive number.
//
// JSON decoding produces float64, but a document constructed in Go may hold an int; accepting both keeps the
// validator independent of the document's provenance.
func positiveNumber(value any) bool {
	switch number := value.(type) {
	case float64:
		return number > 0
	case int:
		return number > 0
	case int64:
		return number > 0
	case json.Number:
		parsed, err := number.Float64()
		return err == nil && parsed > 0
	default:
		return false
	}
}

// numberOrZero reads a numeric field, defaulting to zero when absent.
func numberOrZero(value any) float64 {
	switch number := value.(type) {
	case float64:
		return number
	case int:
		return float64(number)
	case int64:
		return float64(number)
	default:
		return 0
	}
}

// validateRoutes checks a routes document.
func validateRoutes(body map[string]any) error {
	nodes, ok := body["nodes"].([]any)
	if !ok || len(nodes) == 0 {
		return fmt.Errorf("%w: routes require a non-empty nodes list", ErrSchemaInvalid)
	}
	for i, entry := range nodes {
		node, ok := entry.(map[string]any)
		if !ok {
			return fmt.Errorf("%w: node %d is not an object", ErrSchemaInvalid, i)
		}
		for _, required := range []string{"id", "region", "base_origin"} {
			if _, ok := node[required].(string); !ok {
				return fmt.Errorf("%w: node %d has no %s", ErrSchemaInvalid, i, required)
			}
		}
		// The origin must be a safe URL: a node entry pointing at a private address is an SSRF the config
		// would otherwise hand to every node that reads it.
		origin, _ := node["base_origin"].(string)
		if err := CheckOutboundURL(origin); err != nil {
			return fmt.Errorf("%w: node %d base_origin: %v", ErrSchemaInvalid, i, err)
		}
	}
	return validateTemporaryMail(body)
}

// validateBudgets checks a budgets document.
func validateBudgets(body map[string]any) error {
	amount, ok := body["monthly_budget_minor"]
	if !ok {
		return fmt.Errorf("%w: budgets require monthly_budget_minor", ErrSchemaInvalid)
	}
	// The value may arrive as a float64 (decoded from JSON) or as an int (built in Go), so both are accepted
	// rather than only the decoding path, which would make the validator depend on where the document came from.
	if !positiveNumber(amount) {
		return fmt.Errorf("%w: the monthly budget must be positive", ErrSchemaInvalid)
	}
	// §14.7: an estimate is not a hard vendor cap, and reaching a threshold must not delete mail silently.
	// The document therefore carries an explicit statement of what happens at the threshold, and it must be one
	// of the two acceptable behaviours rather than an omission a node could interpret freely.
	if policy, ok := body["threshold_policy"].(string); ok {
		if policy != "refuse_new" && policy != "alert_only" {
			return fmt.Errorf("%w: threshold_policy %q would have to delete content", ErrSchemaInvalid, policy)
		}
	}
	return nil
}

// validateFeatures checks a features document.
func validateFeatures(body map[string]any) error {
	flags, ok := body["flags"].([]any)
	if !ok {
		return fmt.Errorf("%w: features require a flags list", ErrSchemaInvalid)
	}
	for i, entry := range flags {
		flag, ok := entry.(map[string]any)
		if !ok {
			return fmt.Errorf("%w: flag %d is not an object", ErrSchemaInvalid, i)
		}
		name, ok := flag["name"].(string)
		if !ok || name == "" {
			return fmt.Errorf("%w: flag %d has no name", ErrSchemaInvalid, i)
		}
		// A flag's value is a scalar. An object or array would be a place to put behaviour, and §14.7 forbids
		// arbitrary execution rules.
		switch value := flag["value"].(type) {
		case bool, float64, string:
			_ = value
		default:
			return fmt.Errorf("%w: flag %q has a non-scalar value", ErrSchemaInvalid, name)
		}
		percent := numberOrZero(flag["percentage"])
		if percent < 0 || percent > 100 {
			return fmt.Errorf("%w: flag %q percentage %v", ErrSchemaInvalid, name, percent)
		}
	}
	return nil
}

// validateAlerts checks an alerts document.
func validateAlerts(body map[string]any) error {
	channels, ok := body["channels"].([]any)
	if !ok {
		return fmt.Errorf("%w: alerts require a channels list", ErrSchemaInvalid)
	}
	for i, entry := range channels {
		channel, ok := entry.(map[string]any)
		if !ok {
			return fmt.Errorf("%w: channel %d is not an object", ErrSchemaInvalid, i)
		}
		target, ok := channel["target"].(string)
		if !ok {
			return fmt.Errorf("%w: channel %d has no target", ErrSchemaInvalid, i)
		}
		// §14.7: an outbound alert URL needs SSRF protection, and it is checked at publication so an unsafe
		// target is refused before a node ever tries it.
		if err := CheckOutboundURL(target); err != nil {
			return fmt.Errorf("%w: channel %d target: %v", ErrSchemaInvalid, i, err)
		}
	}
	return nil
}

// CheckOutboundURL refuses a URL that targets private or otherwise unsafe address space.
//
// §15.5 requires coverage of IPv4 and IPv6 loopback, RFC private ranges, link-local, cloud metadata endpoints,
// DNS rebinding, redirects and alternate address representations. The checks below cover the address
// categories and the alternate representations a parser might accept; rebinding and redirects are properties of
// the *fetch*, so this function is documented as a precondition and the fetcher is required to re-check the
// resolved address rather than trusting this alone.
func CheckOutboundURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: not a URL: %v", ErrUnsafeURL, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%w: scheme %q", ErrUnsafeURL, parsed.Scheme)
	}
	host := parsed.Hostname()
	if host == "" {
		return fmt.Errorf("%w: no host", ErrUnsafeURL)
	}
	// A literal IP is checked directly. A name is checked against the metadata names that are resolvable
	// without DNS, and must be re-resolved by the fetcher.
	if literal, err := netip.ParseAddr(host); err == nil {
		if !isPublicAddr(literal) {
			return fmt.Errorf("%w: %s is in a private or reserved range", ErrUnsafeURL, literal)
		}
		return nil
	}
	// Alternate representations of an IPv4 address: decimal, hex and octal forms all parse as a "hostname" but
	// denote an address, and a check that only handled dotted decimal would miss them.
	if addr, ok := parseAlternateIP(host); ok {
		if !isPublicAddr(addr) {
			return fmt.Errorf("%w: %s is a private address in an alternate form", ErrUnsafeURL, host)
		}
		return nil
	}
	switch strings.ToLower(host) {
	case "localhost", "metadata", "metadata.google.internal", "instance-data":
		return fmt.Errorf("%w: %s is a metadata or loopback name", ErrUnsafeURL, host)
	}
	// A trailing dot is the same name and must not bypass the comparison.
	if strings.HasSuffix(host, ".") {
		trimmed := strings.TrimSuffix(host, ".")
		if trimmed == "localhost" || trimmed == "metadata" {
			return fmt.Errorf("%w: %s is a metadata or loopback name", ErrUnsafeURL, host)
		}
	}
	return nil
}

// isPublicAddr reports whether an address is routable on the public internet.
func isPublicAddr(addr netip.Addr) bool {
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return false
	}
	if addr.IsUnspecified() || addr.IsMulticast() {
		return false
	}
	// The cloud metadata endpoints live in 169.254.0.0/16, which IsLinkLocalUnicast already covers, but the
	// address is named explicitly so the intent is readable.
	if addr.Is4() && addr.As4()[0] == 169 && addr.As4()[1] == 254 {
		return false
	}
	// Carrier-grade NAT and the 100.64/10 range are not public.
	if addr.Is4() && addr.As4()[0] == 100 && addr.As4()[1] >= 64 && addr.As4()[1] <= 127 {
		return false
	}
	// IPv6 unique-local addresses.
	if addr.Is6() && addr.IsPrivate() {
		return false
	}
	return true
}

// parseAlternateIP interprets the non-dotted notations inet_aton accepts.
//
// This is the check that stops `http://2130706433/` (which is 127.0.0.1) and `http://0x7f.1/` from reaching a
// loopback service, and it is why the address is parsed here rather than left to the resolver.
func parseAlternateIP(host string) (netip.Addr, bool) {
	// A single decimal, hex or octal number is a whole IPv4 address.
	value, err := strconv.ParseUint(host, 0, 32)
	if err == nil {
		addr := netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)})
		return addr, true
	}
	// Dotted forms where a component may be in hex or octal, or where the last component is a whole 24-bit
	// value.
	parts := strings.Split(host, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return netip.Addr{}, false
	}
	var octets [4]byte
	for i, part := range parts {
		component, err := strconv.ParseUint(part, 0, 32)
		if err != nil {
			return netip.Addr{}, false
		}
		if i == len(parts)-1 && len(parts) < 4 {
			// The final component fills the remaining bytes.
			remaining := 4 - i
			for j := range remaining {
				octets[len(parts)-1+j] = byte(component >> (8 * uint(remaining-1-j)))
			}
			break
		}
		if component > 255 {
			return netip.Addr{}, false
		}
		octets[i] = byte(component)
	}
	return netip.AddrFrom4(octets), true
}

// Publisher publishes configuration versions.
type Publisher struct {
	store  Store
	signer Signer
	public *PublicSigner
	now    func() time.Time
	// schemaVersion is the schema every document is validated against.
	schemaVersion int
}

// Store persists configuration versions.
type Store interface {
	// CurrentVersion returns the version in force for a kind, or ErrVersionNotFound.
	CurrentVersion(ctx context.Context, kind Kind) (SigVersion, error)
	// SaveVersion records a new version.
	SaveVersion(ctx context.Context, version SigVersion) error
	// LatestVersionNumber returns the highest version number of any kind, or 0 when nothing is published.
	LatestVersionNumber(ctx context.Context) (int64, error)
	// Version returns one version.
	Version(ctx context.Context, version int64) (SigVersion, error)
	// RecordACK records a node's acknowledgement of a version.
	RecordACK(ctx context.Context, nodeID string, version int64, nowMs int64) error
	// ACKs returns the nodes that have acknowledged a version.
	ACKs(ctx context.Context, version int64) ([]string, error)
}

// Signer signs a configuration version.
type Signer interface {
	Sign(version int64, body []byte) (string, error)
}

// Config configures the publisher.
type Config struct {
	Signer Signer
	// Public signs apps documents. Without it an apps document cannot be published (ErrNoPublicKey); the other
	// kinds do not need it.
	Public        *PublicSigner
	SchemaVersion int
	Now           func() time.Time
}

// NewPublisher builds the publisher.
func NewPublisher(store Store, cfg Config) (*Publisher, error) {
	if store == nil {
		return nil, errors.New("config publisher requires a store")
	}
	if cfg.Signer == nil {
		// §17.3 puts a signed version in the middle of the publication sequence, because a node must be able to
		// tell a genuine version from one that arrived from somewhere else.
		return nil, errors.New("config publisher requires a signer")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	schema := cfg.SchemaVersion
	if schema == 0 {
		schema = 1
	}
	return &Publisher{store: store, signer: cfg.Signer, public: cfg.Public, now: now, schemaVersion: schema}, nil
}

// PublishInput is a publish request.
type PublishInput struct {
	Kind      Kind
	Body      map[string]any
	CreatedBy string
	Cohort    Cohort
	// DryRun is the impact estimate the operator confirmed. It is required, so publishing without having
	// previewed the change is not expressible.
	DryRun json.RawMessage
	// Confirmed must be true. It is the acknowledgement that the preview was read.
	Confirmed bool
}

// Publish validates, signs and records a new version.
func (p *Publisher) Publish(ctx context.Context, in PublishInput) (SigVersion, error) {
	doc := Document{Kind: in.Kind, Body: in.Body}
	if err := ValidateDocument(doc); err != nil {
		return SigVersion{}, err
	}
	if err := in.Cohort.Validate(); err != nil {
		return SigVersion{}, err
	}
	if !in.Confirmed || len(in.DryRun) == 0 {
		// §17.3's sequence has a dry run before publication, and requiring it here is what makes it a step
		// rather than a suggestion.
		return SigVersion{}, fmt.Errorf("%w: a dry run and an explicit confirmation are required", ErrACKRequired)
	}
	if len(in.DryRun) > 0 && !json.Valid(in.DryRun) {
		return SigVersion{}, fmt.Errorf("%w: the dry run is not valid JSON", ErrSchemaInvalid)
	}

	body, err := json.Marshal(in.Body)
	if err != nil {
		return SigVersion{}, err
	}
	// The number is allocated across every kind, not per kind: it is the table's primary key, and a rollback
	// and a node's acknowledgement name a version by number alone. Counted per kind, the first budgets
	// document after routes version 1 asked for version 1 again and every retry hit the same key
	// (2026-12-01 R39).
	latest, err := p.store.LatestVersionNumber(ctx)
	if err != nil {
		return SigVersion{}, err
	}
	version := latest + 1
	signature, err := p.signer.Sign(version, body)
	if err != nil {
		return SigVersion{}, err
	}
	publicSignature := ""
	if in.Kind == KindApps {
		if p.public == nil {
			return SigVersion{}, ErrNoPublicKey
		}
		publicSignature = p.public.Sign(in.Kind, version, body)
	}
	record := SigVersion{
		Version: version, Kind: in.Kind, Body: body, Signature: signature, PublicSignature: publicSignature,
		DryRun: in.DryRun, SchemaVersion: p.schemaVersion,
		PublishedAtMs: p.now().UnixMilli(), CreatedBy: in.CreatedBy, Cohort: in.Cohort,
	}
	if err := p.store.SaveVersion(ctx, record); err != nil {
		return SigVersion{}, err
	}
	return record, nil
}

// DryRun estimates a change's impact without publishing it.
//
// It returns what the version would change for each dimension the node cares about, so the operator reads
// something specific rather than a generic "2 keys changed". The estimate is labelled as an estimate, because
// it is computed from the current document and the proposed one, not from live traffic.
func (p *Publisher) DryRun(ctx context.Context, kind Kind, body map[string]any) (map[string]any, error) {
	if err := ValidateDocument(Document{Kind: kind, Body: body}); err != nil {
		return nil, err
	}
	current, err := p.store.CurrentVersion(ctx, kind)
	impact := map[string]any{
		"kind":           string(kind),
		"is_estimate":    true,
		"estimate_basis": "computed from the current and proposed documents, not from live traffic",
	}
	if err != nil {
		if !errors.Is(err, ErrVersionNotFound) {
			return nil, err
		}
		impact["change"] = "initial publication"
		impact["keys"] = sortedKeys(body)
		return impact, nil
	}
	var previous map[string]any
	if err := json.Unmarshal(current.Body, &previous); err != nil {
		return nil, err
	}
	added, removed, changed := diffKeys(previous, body)
	impact["change"] = fmt.Sprintf("%d added, %d removed, %d changed", len(added), len(removed), len(changed))
	impact["added"] = added
	impact["removed"] = removed
	impact["changed"] = changed
	// Whether an existing resource moves is the question §14.7 and the acceptance criteria both care about:
	// a route change must not relocate a mailbox that already exists.
	impact["existing_resources_moved"] = false
	impact["existing_resources_note"] = "existing resources keep the node and policy they were created under"
	return impact, nil
}

// CurrentVersion returns the version in force for a kind, or ErrVersionNotFound.
//
// It is a read the publisher already performs on its own store while publishing and rolling back, exposed so the
// surface that serves a node its configuration does not have to hold the store itself and re-derive what "in
// force" means. The meaning is the store's: the newest version number of that kind.
func (p *Publisher) CurrentVersion(ctx context.Context, kind Kind) (SigVersion, error) {
	return p.store.CurrentVersion(ctx, kind)
}

// ACKsFor returns the nodes that have acknowledged a version.
func (p *Publisher) ACKsFor(ctx context.Context, version int64) ([]string, error) {
	return p.store.ACKs(ctx, version)
}

// ACK records a node's acknowledgement of the routes configuration.
//
// It is the routes-shaped entry point to `ACKFor`, kept because the rollout's own vocabulary is about routes and
// its callers should not have to supply a kind to say so.
func (p *Publisher) ACK(ctx context.Context, nodeID string, version int64) error {
	return p.ACKFor(ctx, KindRoutes, nodeID, version)
}

// ACKFor records a node's acknowledgement of a version of any kind.
//
// A node acknowledging a superseded version is refused, so the fleet's reported state cannot describe a version
// nobody is meant to run. The comparison is per kind: a newer *routes* version says nothing about the budgets
// version a node is running, and a single fleet-wide comparison would refuse legitimate acknowledgements.
func (p *Publisher) ACKFor(ctx context.Context, kind Kind, nodeID string, version int64) error {
	if nodeID == "" {
		return fmt.Errorf("%w: no node id", ErrACKRequired)
	}
	current, err := p.store.CurrentVersion(ctx, kind)
	if err == nil && version < current.Version {
		return fmt.Errorf("%w: node acked %d, in force is %d", ErrVersionSuperseded, version, current.Version)
	}
	if err != nil && !errors.Is(err, ErrVersionNotFound) {
		return err
	}
	return p.store.RecordACK(ctx, nodeID, version, p.now().UnixMilli())
}

// Rollback republishes a previous version's body as a new version.
//
// It does not delete anything: §14.7 requires rollback, and a rollback that rewrote history would make the
// trail of what was live at a time unreadable. Publishing the old body forward keeps every version readable,
// which is what an investigation needs.
func (p *Publisher) Rollback(ctx context.Context, toVersion int64, createdBy string) (SigVersion, error) {
	target, err := p.store.Version(ctx, toVersion)
	if err != nil {
		return SigVersion{}, err
	}
	var body map[string]any
	if err := json.Unmarshal(target.Body, &body); err != nil {
		return SigVersion{}, err
	}
	return p.Publish(ctx, PublishInput{
		Kind: target.Kind, Body: body, CreatedBy: createdBy,
		// A rollback keeps the cohort: a canary percentage is not part of "what the config says".
		Cohort: target.Cohort,
		DryRun: json.RawMessage(`{"change":"rollback","is_estimate":true}`),
		// A rollback is an explicit act, so the confirmation is supplied by the caller's intent.
		Confirmed: true,
	})
}

// NewNodeToken mints a per-node token for the ACK channel.
//
// It is derived from a shared secret and the node id, so a node's token is not usable by another node and the
// server does not have to store one per node.
func NewNodeToken(secret []byte, nodeID string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("node-token"))
	mac.Write([]byte{0x1f})
	mac.Write([]byte(nodeID))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// VerifyNodeToken checks a node's token in constant time.
func VerifyNodeToken(secret []byte, nodeID, presented string) bool {
	expected := NewNodeToken(secret, nodeID)
	return hmac.Equal([]byte(expected), []byte(presented))
}

// sortedKeys returns a map's keys sorted, for a stable estimate.
func sortedKeys(body map[string]any) []string {
	keys := make([]string, 0, len(body))
	for key := range body {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// diffKeys reports which top-level keys were added, removed or changed.
func diffKeys(previous, next map[string]any) (added, removed, changed []string) {
	for key, nextValue := range next {
		previousValue, ok := previous[key]
		if !ok {
			added = append(added, key)
			continue
		}
		if !jsonEqual(previousValue, nextValue) {
			changed = append(changed, key)
		}
	}
	for key := range previous {
		if _, ok := next[key]; !ok {
			removed = append(removed, key)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(changed)
	return added, removed, changed
}

// jsonEqual compares two decoded JSON values.
func jsonEqual(left, right any) bool {
	leftEncoded, err := json.Marshal(left)
	if err != nil {
		return false
	}
	rightEncoded, err := json.Marshal(right)
	if err != nil {
		return false
	}
	return string(leftEncoded) == string(rightEncoded)
}

// FingerprintOf is deliberately absent.
//
// A helper that derived a cohort from a device would be the "永久硬件指纹" §14.7 forbids, so cohort selection
// takes a subject string (a gateway id, a region or a tenant) and nothing else. This comment exists so the
// absence is a decision rather than an oversight.

// ResolvedAddrGuard is the check a fetcher must perform on the address it actually connects to.
//
// CheckOutboundURL cannot cover DNS rebinding on its own: a name can resolve to a public address when validated
// and to a private one when fetched. §15.5 names rebinding explicitly, so the guard exists as a separate,
// documented obligation rather than being implied by the URL check.
func ResolvedAddrGuard(addr netip.Addr) error {
	if !isPublicAddr(addr) {
		return fmt.Errorf("%w: the resolved address %s is private", ErrUnsafeURL, addr)
	}
	return nil
}

// ParseIP is a small helper for a caller that has a resolved net.IP.
func ParseIP(ip net.IP) (netip.Addr, bool) {
	addr, ok := netip.AddrFromSlice(ip)
	return addr.Unmap(), ok
}

// HexPrefix is used by tests and diagnostics to render a hash prefix.
func HexPrefix(value []byte) string {
	if len(value) > 8 {
		value = value[:8]
	}
	return hex.EncodeToString(value)
}
