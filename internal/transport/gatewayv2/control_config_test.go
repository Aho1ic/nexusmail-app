package gatewayv2

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"nexusmail/internal/control/internalapi"
	"nexusmail/internal/ports"
)

// The node's half of §17.3: fetch, verify, apply, acknowledge.
//
// The property every case here turns on is the same one §13.5 states — "陈旧配置/签名无效应保守拒绝新分配" — so the
// tests are about what the node does when the document cannot be trusted, and about the two states a rollout
// actually produces: a version already applied, and an acknowledgement that failed to reach the control plane.
//
// The applier is a fake because what is under test is the client's ordering, not SQLite. The verification is not
// faked: the test signs with the same construction the control plane uses, so a client that checked the wrong
// bytes or ignored the signature would fail rather than pass against a stub that always said yes.

const (
	testSigningKey = "test-config-signing-key-0123456789abcdef"
	testRoutesBody = `{"nodes":[{"id":"n1","region":"eu","base_origin":"https://a.example.com"}]}`
)

// fakeApplier is the node's storage, in memory.
type fakeApplier struct {
	mu      sync.Mutex
	applied map[string]ports.AppliedConfig
	// saves counts how many times a version was written, so a test can assert that an unverified document never
	// reached storage.
	saves int
	// failSave makes the next save fail, so a test can check the ordering of the steps.
	failSave error
}

func newFakeApplier() *fakeApplier {
	return &fakeApplier{applied: map[string]ports.AppliedConfig{}}
}

func (f *fakeApplier) SaveAppliedConfig(_ context.Context, applied ports.AppliedConfig) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSave != nil {
		return f.failSave
	}
	f.saves++
	f.applied[applied.Kind] = applied
	return nil
}

func (f *fakeApplier) AppliedConfig(_ context.Context, kind string) (ports.AppliedConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	applied, ok := f.applied[kind]
	if !ok {
		return ports.AppliedConfig{}, fmt.Errorf("%w: nothing applied for %q", ports.ErrNotFound, kind)
	}
	return applied, nil
}

func (f *fakeApplier) RecordConfigAck(_ context.Context, kind string, version int64, nowMs int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	applied, ok := f.applied[kind]
	if !ok {
		return fmt.Errorf("%w: nothing applied for %q", ports.ErrNotFound, kind)
	}
	if applied.Version != version {
		return fmt.Errorf("%w: the node runs %d, not %d", ports.ErrNotFound, applied.Version, version)
	}
	applied.AckedVersion, applied.AckedAtMs = version, nowMs
	f.applied[kind] = applied
	return nil
}

func (f *fakeApplier) UnacknowledgedConfig(_ context.Context) ([]ports.AppliedConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ports.AppliedConfig
	for _, applied := range f.applied {
		if applied.AckedVersion < applied.Version {
			out = append(out, applied)
		}
	}
	return out, nil
}

func (f *fakeApplier) held(kind string) (ports.AppliedConfig, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	applied, ok := f.applied[kind]
	return applied, ok
}

func (f *fakeApplier) saveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.saves
}

// signConfig produces a signature over a version and a body, in the shape the deployment's verifier checks.
//
// The construction is deliberately not imported from the control plane: a test that used the same function for
// both sides would pass even if the client verified nothing at all. These are bytes on a wire, and the verifier
// below is written against the bytes.
func signConfig(version int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(testSigningKey))
	mac.Write([]byte(fmt.Sprintf("nexusmail-config-v1\x1f%d\x1f", version)))
	mac.Write(body)
	return "v1=" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// verifyConfig is the deployment's verifier, stated in terms of the bytes.
func verifyConfig(version int64, body []byte, signature string) bool {
	return hmac.Equal([]byte(signConfig(version, body)), []byte(signature))
}

// controlStub serves the two internal routes the client uses.
type controlStub struct {
	server *httptest.Server
	// version, body and signature are what a fetch returns.
	version   int64
	body      []byte
	signature string
	// fetchStatus overrides the fetch response when non-zero, with fetchBody as its body.
	fetchStatus int
	fetchBody   string
	// ackStatus overrides the acknowledgement response when non-zero.
	ackStatus int
	// acks records what the node reported.
	acks []internalapi.ConfigAckRequest
	mu   sync.Mutex
}

func newControlStub(t *testing.T, version int64, body string) *controlStub {
	t.Helper()
	stub := &controlStub{version: version, body: []byte(body), signature: signConfig(version, []byte(body))}
	router := http.NewServeMux()
	router.HandleFunc(internalapi.ConfigRouteBasePath, func(w http.ResponseWriter, r *http.Request) {
		if stub.fetchStatus != 0 {
			w.WriteHeader(stub.fetchStatus)
			_, _ = w.Write([]byte(stub.fetchBody))
			return
		}
		if kind := r.URL.Query().Get("kind"); kind != "routes" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(internalapi.CurrentConfigResponse{
			Kind: "routes", Version: stub.version, Body: stub.body, Signature: stub.signature,
			SchemaVersion: 1, PublishedAtMs: 1_700_000_000_000, ServerTimeMs: 1_700_000_000_100,
		})
	})
	router.HandleFunc(internalapi.ConfigAckRouteBasePath, func(w http.ResponseWriter, r *http.Request) {
		if stub.ackStatus != 0 {
			w.WriteHeader(stub.ackStatus)
			return
		}
		var request internalapi.ConfigAckRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		stub.mu.Lock()
		stub.acks = append(stub.acks, request)
		stub.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(internalapi.ConfigAckResponse{
			Kind: request.Kind, Version: request.Version,
			Acknowledged: []string{request.NodeID}, ServerTimeMs: 1_700_000_000_200,
		})
	})
	stub.server = httptest.NewServer(router)
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *controlStub) reportedAcks() []internalapi.ConfigAckRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]internalapi.ConfigAckRequest(nil), s.acks...)
}

func newTestConfigClient(t *testing.T, stub *controlStub, applier ports.ConfigApplier) *ConfigClient {
	t.Helper()
	auth, err := internalapi.NewAuthenticator([]byte(strings.Repeat("k", 32)), "control", nil)
	if err != nil {
		t.Fatalf("build the authenticator: %v", err)
	}
	client, err := NewConfigClient(
		ConfigClientConfig{BaseURL: stub.server.URL, Kind: "routes", NodeID: "gw-1"},
		auth, applier, verifyConfig, stub.server.Client(), func() time.Time { return time.UnixMilli(1_700_000_000_500) },
	)
	if err != nil {
		t.Fatalf("build the config client: %v", err)
	}
	return client
}

func TestTheNodeAppliesAVerifiedVersionAndAcknowledgesIt(t *testing.T) {
	stub := newControlStub(t, 7, testRoutesBody)
	applier := newFakeApplier()
	client := newTestConfigClient(t, stub, applier)

	changed, err := client.SyncOnce(context.Background())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if !changed {
		t.Fatalf("the first sync reported no change")
	}

	held, ok := applier.held("routes")
	if !ok {
		t.Fatalf("nothing was applied")
	}
	// The bytes exactly as they arrived: decoding and re-encoding would change key order and whitespace, and the
	// stored copy would no longer match the signature over it.
	if string(held.Body) != testRoutesBody {
		t.Fatalf("the stored body is %q, want the bytes that were signed", held.Body)
	}
	if held.Signature != stub.signature {
		t.Fatalf("the stored signature is %q, want %q", held.Signature, stub.signature)
	}
	if held.Version != 7 || held.AckedVersion != 7 {
		t.Fatalf("the row is version %d / acked %d, want 7 and 7", held.Version, held.AckedVersion)
	}

	acks := stub.reportedAcks()
	if len(acks) != 1 || acks[0].Version != 7 || acks[0].NodeID != "gw-1" || acks[0].Kind != "routes" {
		t.Fatalf("the control plane was told %+v, want one acknowledgement of version 7 from gw-1", acks)
	}
}

func TestAnUnverifiableDocumentIsNeverStored(t *testing.T) {
	stub := newControlStub(t, 7, testRoutesBody)
	// The signature is over different bytes, which is what a tampered document or a misconfigured secret looks
	// like from here. Neither may reach storage: §13.5 asks a node to refuse on an invalid signature, and the
	// store's contract is that a row exists only because its signature was verified.
	stub.signature = signConfig(7, []byte(`{"nodes":[]}`))
	applier := newFakeApplier()
	client := newTestConfigClient(t, stub, applier)

	changed, err := client.SyncOnce(context.Background())
	if !errors.Is(err, ErrConfigSignatureInvalid) {
		t.Fatalf("sync returned %v, want ErrConfigSignatureInvalid", err)
	}
	if changed {
		t.Fatalf("sync reported a change for a document it refused")
	}
	if applier.saveCount() != 0 {
		t.Fatalf("an unverified document reached storage")
	}
	if _, ok := applier.held("routes"); ok {
		t.Fatalf("an unverified document is held as the applied version")
	}
	if len(stub.reportedAcks()) != 0 {
		t.Fatalf("an unverified version was acknowledged")
	}
}

func TestAVerifiedVersionAlreadyInForceIsNotAChange(t *testing.T) {
	stub := newControlStub(t, 7, testRoutesBody)
	applier := newFakeApplier()
	client := newTestConfigClient(t, stub, applier)

	if _, err := client.SyncOnce(context.Background()); err != nil {
		t.Fatalf("the first sync: %v", err)
	}
	savesAfterFirst := applier.saveCount()

	// The control plane serves the version in force to every node on every poll, so a second sync at the same
	// version must be a no-op rather than a failure or a rewrite: a healthy node polling on an interval would
	// otherwise look like it kept changing.
	changed, err := client.SyncOnce(context.Background())
	if err != nil {
		t.Fatalf("the second sync: %v", err)
	}
	if changed {
		t.Fatalf("a sync at the version already in force reported a change")
	}
	if applier.saveCount() != savesAfterFirst {
		t.Fatalf("a sync at the version already in force rewrote it (%d -> %d saves)",
			savesAfterFirst, applier.saveCount())
	}
}

func TestANewerVersionIsAppliedAndAcknowledged(t *testing.T) {
	stub := newControlStub(t, 7, testRoutesBody)
	applier := newFakeApplier()
	client := newTestConfigClient(t, stub, applier)
	if _, err := client.SyncOnce(context.Background()); err != nil {
		t.Fatalf("apply version 7: %v", err)
	}

	const nextBody = `{"nodes":[{"id":"n1","region":"us","base_origin":"https://b.example.com"}]}`
	stub.version, stub.body = 8, []byte(nextBody)
	stub.signature = signConfig(8, []byte(nextBody))

	changed, err := client.SyncOnce(context.Background())
	if err != nil {
		t.Fatalf("apply version 8: %v", err)
	}
	if !changed {
		t.Fatalf("a newer version reported no change")
	}
	held, _ := applier.held("routes")
	if held.Version != 8 || string(held.Body) != nextBody {
		t.Fatalf("the node holds version %d with body %q, want version 8 with the newer document",
			held.Version, held.Body)
	}
	// The acknowledgement follows the new version, so the rollout can see this node move.
	acks := stub.reportedAcks()
	if len(acks) != 2 || acks[1].Version != 8 {
		t.Fatalf("the acknowledgements are %+v, want version 8 reported second", acks)
	}
}

func TestAnAcknowledgementThatCannotBeDeliveredIsOwedAfterwards(t *testing.T) {
	stub := newControlStub(t, 7, testRoutesBody)
	stub.ackStatus = http.StatusServiceUnavailable
	applier := newFakeApplier()
	client := newTestConfigClient(t, stub, applier)

	// The version is applied and the acknowledgement cannot be delivered. The client reports both, because a
	// caller that saw only an error would conclude nothing happened and might re-fetch a version it already runs.
	changed, err := client.SyncOnce(context.Background())
	if err == nil {
		t.Fatalf("sync reported no error while the acknowledgement was refused")
	}
	if !changed {
		t.Fatalf("the version was applied but the sync reported no change")
	}
	held, ok := applier.held("routes")
	if !ok || held.Version != 7 {
		t.Fatalf("the version was not applied: %+v", held)
	}
	if held.AckedVersion >= held.Version {
		t.Fatalf("the acknowledgement was recorded as delivered while the call failed")
	}

	// Once the control plane accepts it again, the obligation is flushed without re-applying anything.
	stub.ackStatus = 0
	delivered, err := client.FlushAcknowledgements(context.Background())
	if err != nil {
		t.Fatalf("flush: %v", err)
	}
	if delivered != 1 {
		t.Fatalf("the flush delivered %d acknowledgements, want 1", delivered)
	}
	held, _ = applier.held("routes")
	if held.AckedVersion != 7 {
		t.Fatalf("after the flush the acknowledgement is still %d", held.AckedVersion)
	}
	// A second flush has nothing to do, so a worker running on an interval does not re-send forever.
	delivered, err = client.FlushAcknowledgements(context.Background())
	if err != nil || delivered != 0 {
		t.Fatalf("a second flush delivered %d with err %v, want 0 and no error", delivered, err)
	}
}

func TestNothingPublishedLeavesTheNodeAsItWas(t *testing.T) {
	stub := newControlStub(t, 7, testRoutesBody)
	stub.fetchStatus = http.StatusNotFound
	stub.fetchBody = `{"error":{"code":"version_not_found","message":"no version"}}`
	applier := newFakeApplier()
	client := newTestConfigClient(t, stub, applier)

	// "No version has been published" is not "run nothing": a node keeps what it has, which is the conservative
	// reading of §13.5. Refusing here would make an unpublished configuration look like an instruction to clear one.
	if _, err := client.SyncOnce(context.Background()); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("sync returned %v, want ErrNotFound", err)
	}
	if applier.saveCount() != 0 {
		t.Fatalf("a 404 caused a version to be written")
	}
}

// TestARouterNotFoundIsNotNothingPublished: a 404 the router answers for an unmounted path must surface as an
// error. Production followed nothing for its first published version because this read as "nothing published".
func TestARouterNotFoundIsNotNothingPublished(t *testing.T) {
	stub := newControlStub(t, 7, testRoutesBody)
	stub.fetchStatus = http.StatusNotFound
	stub.fetchBody = "404 page not found"
	applier := newFakeApplier()
	client := newTestConfigClient(t, stub, applier)

	_, err := client.SyncOnce(context.Background())
	if err == nil || errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("sync returned %v, want an error that is not ErrNotFound", err)
	}
	if applier.saveCount() != 0 {
		t.Fatalf("a 404 caused a version to be written")
	}
}

func TestAMalformedResponseIsRefused(t *testing.T) {
	// A response with a version but no signature, and one with a body but no version. Each would be applied as a
	// blank or zero version by a client that trusted the envelope's shape.
	for _, payload := range []string{
		`{"kind":"routes","version":7,"body":{"nodes":[]}}`,
		`{"kind":"routes","body":{"nodes":[]},"signature":"v1=x"}`,
		`{"kind":"routes","version":7,"body":{"nodes":[]},"signature":""}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, payload)
		}))
		auth, err := internalapi.NewAuthenticator([]byte(strings.Repeat("k", 32)), "control", nil)
		if err != nil {
			t.Fatalf("build the authenticator: %v", err)
		}
		applier := newFakeApplier()
		client, err := NewConfigClient(
			ConfigClientConfig{BaseURL: server.URL, Kind: "routes", NodeID: "gw-1"},
			auth, applier, verifyConfig, server.Client(), nil,
		)
		if err != nil {
			t.Fatalf("build the config client: %v", err)
		}
		if _, err := client.SyncOnce(context.Background()); err == nil {
			t.Fatalf("the payload %s was accepted", payload)
		}
		if applier.saveCount() != 0 {
			t.Fatalf("the payload %s reached storage", payload)
		}
		server.Close()
	}
}
