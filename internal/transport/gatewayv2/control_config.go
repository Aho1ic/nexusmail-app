package gatewayv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nexusmail/internal/control/config"
	"nexusmail/internal/control/internalapi"
	"nexusmail/internal/ports"
)

// Fetching, verifying and acknowledging the control plane's configuration (§17.3, §13.5).
//
// §17.3's sequence ends at "各节点 ACK" and §13.5 states what a node does with a version it cannot trust:
// "陈旧配置/签名无效应保守拒绝新分配". This is the node's half of that — it asks, checks the signature over the
// exact bytes it received, stores what it accepted, and reports back.
//
// The order of the four steps is the design, and each is somewhere a plausible implementation goes wrong:
//
//  1. **Fetch.** The response carries the document as raw bytes and the signature over them.
//  2. **Verify before storing.** The signature is checked first. A body written to storage before it was verified
//     would be a document the node is running on the strength of having received it, and the store's own contract
//     is that a row exists only because its signature was verified.
//  3. **Store.** Through `ConfigApplier`, so the node's memory of what it runs survives a restart. A version held
//     only in memory would be re-fetched after every restart, and until that fetch completed the node would have
//     no answer to "which version are you running" — which is exactly when a stale-configuration refusal has to
//     be possible.
//  4. **Acknowledge.** Sent, and the delivery recorded only if the control plane accepted it. The obligation
//     itself is the state step 3 leaves behind — a version applied with `acked_version < version` — so a node that
//     applies a version and then cannot reach the control plane still owes the acknowledgement and delivers it on
//     the next pass. Recording first would discharge the obligation whether or not it was heard.
//
// A signature that does not verify does **not** overwrite what the node holds. The previous version stays in
// force and the fetch is reported as a failure, because the alternative — clearing the stored version — would
// turn a transport fault or a misconfigured secret into "this node has no configuration", which is a worse state
// than the stale one §13.5 asks it to refuse on.

// ErrConfigSignatureInvalid reports a fetched document whose signature does not match its bytes.
var ErrConfigSignatureInvalid = errors.New("the configuration version's signature does not verify")

// ConfigVerifier checks a document against its signature.
//
// It is a function rather than an interface because the deployment's signing choice is one operation with no
// state, and the two implementations that exist — the control plane's HMAC and a test's own — differ only in
// which secret they hold.
type ConfigVerifier func(version int64, body []byte, signature string) bool

// ConfigClientConfig configures the client.
type ConfigClientConfig struct {
	// BaseURL is the control plane's origin. The two route paths are appended from `internalapi`, so the two
	// deployments cannot disagree about where the surface is.
	BaseURL string
	// Kind is which configuration this node runs, e.g. "routes".
	Kind string
	// NodeID identifies this node in its acknowledgements. §17.3's rollout watches each node separately, so
	// "the fleet acknowledged" would hide the one node that did not.
	NodeID string
}

// ConfigClient fetches, verifies, applies and acknowledges one kind of configuration.
type ConfigClient struct {
	endpoint string
	ackPath  string
	kind     string
	nodeID   string
	auth     *internalapi.Authenticator
	applier  ports.ConfigApplier
	verify   ConfigVerifier
	client   *http.Client
	now      func() time.Time
	// standingMu guards the last version this node saw, which the allocation gate reads.
	standingMu sync.Mutex
	stoodAt    int64
	// temporaryMail is the temporary_mail section of the document this node applied, nil while it has none. Creates
	// and /capabilities ask for it, so it is kept parsed rather than read from the store each time.
	temporaryMail atomic.Pointer[config.TemporaryMail]
}

// TemporaryMail reports the temporary_mail section of the document this node applied, and false when it has none.
func (c *ConfigClient) TemporaryMail() (config.TemporaryMail, bool) {
	section := c.temporaryMail.Load()
	if section == nil {
		return config.TemporaryMail{}, false
	}
	return *section, true
}

// Restore takes up the version this node applied before it restarted. It runs before the node serves: until the
// first sync succeeds the stored version is all the node knows, and a restart while the control plane is down must
// not open temporary mail that was closed.
func (c *ConfigClient) Restore(ctx context.Context) error {
	applied, err := c.applier.AppliedConfig(ctx, c.kind)
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the applied configuration: %w", err)
	}
	if !c.verify(applied.Version, applied.Body, applied.Signature) {
		// Nothing in it is acted on. The allocation gate refuses creates on such a version by itself.
		return nil
	}
	c.adopt(applied.Body)
	return nil
}

// adopt keeps the parts this node acts on, from a document that was verified and applied.
func (c *ConfigClient) adopt(body []byte) {
	var document struct {
		Section json.RawMessage `json:"temporary_mail"`
	}
	if c.kind != string(config.KindRoutes) || json.Unmarshal(body, &document) != nil || document.Section == nil {
		c.temporaryMail.Store(nil)
		return
	}
	section := config.ParseTemporaryMail(body)
	c.temporaryMail.Store(&section)
}

// VersionInForce reports the last version the control plane said was current, and whether it has been observed.
//
// A node polls on an interval, so between polls it knows what the control plane last said — which is what the
// allocation gate needs to tell "behind" from "current". It is a cache and is documented as one: the alternative,
// asking the control plane on every create, would put a network call inside the allocation path and make a
// control-plane outage into an outage of this node's data plane.
//
// Before the first successful fetch it reports false, so a node that has just started does not refuse creates on
// the strength of a version it has never seen.
func (c *ConfigClient) VersionInForce() (int64, bool) {
	c.standingMu.Lock()
	defer c.standingMu.Unlock()
	return c.stoodAt, c.stoodAt > 0
}

// noteStanding records the version in force, for the gate.
func (c *ConfigClient) noteStanding(version int64) {
	c.standingMu.Lock()
	c.stoodAt = version
	c.standingMu.Unlock()
}

// NewConfigClient builds the client.
//
// Every collaborator is required, and the verifier most of all: a client without one would either store an
// unverified document or refuse everything with no way to say why, and neither is a configuration.
func NewConfigClient(
	cfg ConfigClientConfig, auth *internalapi.Authenticator, applier ports.ConfigApplier,
	verify ConfigVerifier, client *http.Client, now func() time.Time,
) (*ConfigClient, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("the config client requires a base URL")
	}
	parsed, err := url.Parse(base)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errors.New("the config client requires an absolute http or https base URL")
	}
	kind := config.Kind(strings.TrimSpace(cfg.Kind))
	if !config.IsKind(kind) {
		// The kind is validated against the publisher's own set, so a node cannot be configured to run a kind
		// the control plane never publishes — which would poll forever for a document that cannot exist.
		return nil, fmt.Errorf("the config client requires a known kind, got %q", cfg.Kind)
	}
	if strings.TrimSpace(cfg.NodeID) == "" {
		return nil, errors.New("the config client requires a node id")
	}
	if auth == nil {
		return nil, errors.New("the config client requires the internal authenticator")
	}
	if applier == nil {
		return nil, errors.New("the config client requires an applier")
	}
	if verify == nil {
		return nil, errors.New("the config client requires a verifier")
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	if now == nil {
		now = time.Now
	}
	return &ConfigClient{
		endpoint: base + internalapi.ConfigRouteBasePath,
		ackPath:  base + internalapi.ConfigAckRouteBasePath,
		kind:     string(kind), nodeID: cfg.NodeID,
		auth: auth, applier: applier, verify: verify, client: client, now: now,
	}, nil
}

// Enabled reports whether a configuration client is configured.
//
// It is a nil check made explicit so a composition root reads whether this node follows a published version
// rather than testing a pointer, and so a test can assert the state.
func (c *ConfigClient) Enabled() bool { return c != nil && c.applier != nil }

// SyncOnce fetches the version in force, verifies it, applies it and acknowledges it.
//
// It returns whether anything changed. A fetch that yields the version already applied is not a failure and not a
// change: the control plane serves the version in force to every node on every poll, so treating "unchanged" as a
// failure would make a healthy node look broken.
func (c *ConfigClient) SyncOnce(ctx context.Context) (bool, error) {
	current, err := c.fetch(ctx)
	if err != nil {
		return false, err
	}
	// The signature is checked before anything is written. The bytes are exactly what arrived: `json.RawMessage`
	// preserved them through the decode, and re-encoding anywhere would change key order or whitespace and break
	// a signature over a valid document.
	if !c.verify(current.Version, current.Body, current.Signature) {
		// The version in force is *not* recorded here. Recording it would make the allocation gate refuse creates
		// comparing against a document this node cannot verify — which is the right refusal — but it would also
		// mean the gate saw a "current version" that arrived unverified. The gate reads the stored applied version
		// for what this node runs and this value only for what is current, and an unverified fetch is not a
		// trustworthy statement about either.
		return false, fmt.Errorf("%w: version %d of %q", ErrConfigSignatureInvalid, current.Version, c.kind)
	}
	// The version in force is recorded only after it verified, so the gate never compares against an unverified
	// document. It is recorded even when this node does not apply it, because "the control plane is serving
	// version 9" is what makes the node's own version 8 stale.
	c.noteStanding(current.Version)

	applied, err := c.applier.AppliedConfig(ctx, c.kind)
	alreadyCurrent := err == nil && applied.Version == current.Version

	if err == nil && applied.Version > current.Version {
		// The node is ahead of what the control plane calls current. That is not an error to correct by
		// downgrading — the store refuses it anyway — and it happens legitimately when a node applies a version
		// between the control plane's publication and its own read of the current version.
		return false, nil
	} else if err != nil && !errors.Is(err, ports.ErrNotFound) {
		return false, fmt.Errorf("read the applied configuration: %w", err)
	}

	if !alreadyCurrent {
		if err := c.applier.SaveAppliedConfig(ctx, ports.AppliedConfig{
			Kind: c.kind, Version: current.Version, Body: current.Body, Signature: current.Signature,
			AppliedAtMs: c.now().UnixMilli(),
		}); err != nil {
			return false, fmt.Errorf("apply configuration version %d: %w", current.Version, err)
		}
	}
	c.adopt(current.Body)

	// The acknowledgement is recorded locally before it is sent, so a failure to reach the control plane leaves
	// the obligation in place rather than losing it. This is the step that makes a restart mid-rollout recoverable.
	if err := c.acknowledge(ctx, current.Version); err != nil {
		// A failure here is reported alongside the change, because the version *was* applied: a caller that saw
		// only the error would conclude nothing happened and might retry a fetch it does not need.
		return true, fmt.Errorf("applied version %d but could not acknowledge it: %w", current.Version, err)
	}
	return !alreadyCurrent, nil
}

// FlushAcknowledgements delivers the acknowledgements this node owes.
//
// It is the recovering half: a node that applied a version and could not reach the control plane remembers the
// obligation, and this sends it. It is a separate pass rather than part of `SyncOnce` because the fetch and the
// acknowledgement fail independently — a control plane that is up enough to serve a document is usually up enough
// to take an acknowledgement, but not always, and a node must not have to re-fetch to retry the second step.
func (c *ConfigClient) FlushAcknowledgements(ctx context.Context) (int, error) {
	pending, err := c.applier.UnacknowledgedConfig(ctx)
	if err != nil {
		return 0, fmt.Errorf("read the outstanding acknowledgements: %w", err)
	}
	delivered := 0
	for _, owed := range pending {
		if owed.Kind != c.kind {
			// Another configuration's obligation. This client owns one kind, so it leaves the rest for the
			// client that does — otherwise two clients would race to record the same acknowledgement.
			continue
		}
		if err := c.acknowledge(ctx, owed.Version); err != nil {
			return delivered, err
		}
		delivered++
	}
	return delivered, nil
}

// fetch asks the control plane for the version in force.
func (c *ConfigClient) fetch(ctx context.Context) (internalapi.CurrentConfigResponse, error) {
	credential, err := c.auth.Issue("gateway", []string{internalapi.ScopeRouteRead}, time.Minute, "")
	if err != nil {
		return internalapi.CurrentConfigResponse{}, fmt.Errorf("issue internal credential: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"?kind="+url.QueryEscape(c.kind), nil)
	if err != nil {
		return internalapi.CurrentConfigResponse{}, err
	}
	request.Header.Set(internalapi.HeaderName, credential)
	request.Header.Set("Accept", "application/json")

	response, err := c.client.Do(request)
	if err != nil {
		// The URL is deliberately not in the error: it carries no secret, but a transport error is logged
		// verbatim in several places and the path is not worth the risk of a future query parameter.
		return internalapi.CurrentConfigResponse{}, fmt.Errorf("fetch the %s configuration: %w", c.kind, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		// Nothing published for this kind — but only when the control plane says so. A 404 without that code is the
		// router's own answer for a path it does not serve, and reading it as "nothing published" kept the
		// production gateway silently following nothing while a version was in force (2026-12-06).
		var envelope struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&envelope)
		if envelope.Error.Code != internalapi.CodeVersionNotFound {
			return internalapi.CurrentConfigResponse{}, fmt.Errorf(
				"the configuration fetch returned 404 without %q: the control plane does not serve %s",
				internalapi.CodeVersionNotFound, internalapi.ConfigRouteBasePath)
		}
		// The node keeps what it has, which is the conservative outcome: a deployment that has not published a
		// version is not telling its nodes to run nothing.
		return internalapi.CurrentConfigResponse{}, ports.NotFoundf("no %s configuration has been published", c.kind)
	}
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return internalapi.CurrentConfigResponse{}, fmt.Errorf("the configuration fetch returned %d", response.StatusCode)
	}
	var payload internalapi.CurrentConfigResponse
	// The body is bounded, and decoded with `UseNumber` off: the document itself is carried as raw bytes so its
	// own encoding is untouched, and only the envelope around it is parsed here.
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&payload); err != nil {
		return internalapi.CurrentConfigResponse{}, fmt.Errorf("decode the configuration version: %w", err)
	}
	if payload.Version <= 0 || len(payload.Body) == 0 || payload.Signature == "" {
		// A response missing any of the three is refused rather than treated as a version 0 or an empty
		// document: an empty document would be applied, and `{"nodes":[]}` is a valid routes document.
		return internalapi.CurrentConfigResponse{}, errors.New("the configuration response is missing its version, body or signature")
	}
	return payload, nil
}

// acknowledge tells the control plane which version is running, and records the delivery only once it is one.
//
// The ordering here is the opposite of the one that looks natural, and it is what makes a failed delivery
// recoverable. Recording the acknowledgement *before* the call would mark it delivered whether or not the control
// plane heard it, and the outstanding-obligation read would then report nothing owed — so a node that applied a
// version during a control-plane outage would stay silent about it forever, and the rollout would wait on a node
// that is up to date. The obligation is instead the state `SaveAppliedConfig` already leaves behind: a version
// applied with `acked_version < version` is precisely "applied, not yet acknowledged", which is what
// `FlushAcknowledgements` delivers.
func (c *ConfigClient) acknowledge(ctx context.Context, version int64) error {
	credential, err := c.auth.Issue("gateway", []string{internalapi.ScopeConfigAck}, time.Minute, "")
	if err != nil {
		return fmt.Errorf("issue internal credential: %w", err)
	}
	body, err := json.Marshal(internalapi.ConfigAckRequest{Kind: c.kind, Version: version, NodeID: c.nodeID})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ackPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set(internalapi.HeaderName, credential)
	request.Header.Set("Content-Type", "application/json")

	response, err := c.client.Do(request)
	if err != nil {
		return fmt.Errorf("acknowledge version %d: %w", version, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return fmt.Errorf("the acknowledgement of version %d returned %d", version, response.StatusCode)
	}
	// Delivered. Only now is the obligation discharged, and the date recorded is when the control plane heard it
	// rather than when this node tried.
	if err := c.applier.RecordConfigAck(ctx, c.kind, version, c.now().UnixMilli()); err != nil {
		return fmt.Errorf("record the delivered acknowledgement: %w", err)
	}
	return nil
}
