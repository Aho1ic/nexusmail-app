package gatewayv2

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/ports"
)

// The stale-configuration refusal at the point of allocation (§17.3, §13.5).
//
// §13.5's rule is "陈旧配置/签名无有效应保守拒绝新分配", and the cases here are the three states a node can be in
// when a create arrives: running the version in force, running a superseded one, and holding a version whose
// signature does not verify. The fourth case — a node that cannot establish what is in force — is the one that
// decides whether this gate is safe to arm at all, because refusing every create when the control plane is
// unreachable would turn a configuration feature into a data-plane outage.
//
// The gate is called directly rather than through `createMailbox`: what is under test is the decision and its
// response, and driving a full create would need a service, a domain repository and a principal without adding
// anything to the questions above.

// fakeConfigState is the node's applied version, in memory.
type fakeConfigState struct {
	applied ports.AppliedConfig
	err     error
}

func (f fakeConfigState) SaveAppliedConfig(context.Context, ports.AppliedConfig) error { return nil }

func (f fakeConfigState) AppliedConfig(context.Context, string) (ports.AppliedConfig, error) {
	if f.err != nil {
		return ports.AppliedConfig{}, f.err
	}
	return f.applied, nil
}

func (f fakeConfigState) RecordConfigAck(context.Context, string, int64, int64) error { return nil }

func (f fakeConfigState) UnacknowledgedConfig(context.Context) ([]ports.AppliedConfig, error) {
	return nil, nil
}

// gate builds a gate. The type is exported so a create path and a test consult the same decision rather than two
// implementations of it.
func gate(state ports.ConfigApplier, verify func(int64, []byte, string) bool, standing func() (int64, bool)) ConfigGate {
	gin.SetMode(gin.TestMode)
	return ConfigGate{State: state, Kind: "routes", Verify: verify, Standing: standing}
}

func alwaysVerifies(int64, []byte, string) bool { return true }

func neverVerifies(int64, []byte, string) bool { return false }

func TestACreateIsAllowedAtTheVersionInForce(t *testing.T) {
	configGate := gate(
		fakeConfigState{applied: ports.AppliedConfig{Kind: "routes", Version: 9}},
		alwaysVerifies, func() (int64, bool) { return 9, true })

	recorder := newGateContext(t)
	if configGate.Refuse(recorder.context) {
		t.Fatalf("a create at the version in force was refused: %s", recorder.body())
	}
}

func TestACreateIsRefusedWhenTheNodeIsBehindAndTheResponseNamesBothVersions(t *testing.T) {
	configGate := gate(
		fakeConfigState{applied: ports.AppliedConfig{Kind: "routes", Version: 8}},
		alwaysVerifies, func() (int64, bool) { return 9, true })

	recorder := newGateContext(t)
	if !configGate.Refuse(recorder.context) {
		t.Fatalf("a create on a superseded configuration was allowed")
	}
	// The operator's action is to let the node catch up, so the response has to say which version it runs and
	// which one is in force. A bare "conflict" sends them looking at the request instead.
	body := recorder.body()
	if !contains(body, `"config_stale"`) {
		t.Fatalf("the refusal code is not config_stale: %s", body)
	}
	if !contains(body, `"node_version":8`) || !contains(body, `"in_force_version":9`) {
		t.Fatalf("the refusal does not name both versions: %s", body)
	}
}

func TestACreateIsRefusedWhenTheAppliedConfigurationCannotBeVerified(t *testing.T) {
	// A tampered store, or a rotated signing secret. §13.5 refuses new allocation on an invalid signature, and
	// the node must not fall back to "assume it is fine" — it is running a document it cannot attribute.
	configGate := gate(
		fakeConfigState{applied: ports.AppliedConfig{Kind: "routes", Version: 9}},
		neverVerifies, func() (int64, bool) { return 9, true })

	recorder := newGateContext(t)
	if !configGate.Refuse(recorder.context) {
		t.Fatalf("a create on an unverifiable configuration was allowed")
	}
	if !contains(recorder.body(), `"config_unverified"`) {
		t.Fatalf("the refusal code is not config_unverified: %s", recorder.body())
	}
}

func TestACreateIsAllowedWhenTheVersionInForceCannotBeEstablished(t *testing.T) {
	// The control plane is unreachable, so this node has no idea whether it is behind. Refusing would make a
	// configuration feature into a data-plane outage, which is a far worse failure than admitting a mailbox under
	// a policy that may have been superseded — and §13.5 asks for the refusal on a *known* staleness.
	configGate := gate(
		fakeConfigState{applied: ports.AppliedConfig{Kind: "routes", Version: 8}},
		alwaysVerifies, func() (int64, bool) { return 0, false })

	recorder := newGateContext(t)
	if configGate.Refuse(recorder.context) {
		t.Fatalf("a create was refused while the version in force was unknown: %s", recorder.body())
	}
}

func TestACreateIsAllowedWhenNothingHasBeenAppliedYet(t *testing.T) {
	// A node that has just started and not yet polled holds no version, so it cannot be behind one. An
	// unverifiable-configuration refusal must not fire either: there is no configuration to verify, and treating
	// "not yet fetched" as "unverifiable" would make every restart an outage for the length of one poll interval.
	for _, standing := range []func() (int64, bool){
		func() (int64, bool) { return 9, true },
		func() (int64, bool) { return 0, false },
	} {
		configGate := gate(fakeConfigState{err: fmt.Errorf("%w: nothing applied", ports.ErrNotFound)},
			neverVerifies, standing)
		recorder := newGateContext(t)
		if configGate.Refuse(recorder.context) {
			t.Fatalf("a create was refused before anything was applied: %s", recorder.body())
		}
	}
}

func TestACreateIsAllowedWhenNoConfigurationIsFollowed(t *testing.T) {
	// The self-hosted shape: no control plane publishes a version, so there is nothing to be behind. This is the
	// case that must not regress, because a refusal here would stop a self-hosted node admitting any mail.
	configGate := gate(nil, nil, nil)
	if configGate.Refuse(newGateContext(t).context) {
		t.Fatalf("a create was refused on a node that follows no published configuration")
	}
}

// gateRecorder captures what a gate refusal wrote.
//
// `gin.CreateTestContext` rather than a running router: the gate is a method that either writes a refusal and
// answers true or does nothing, so the test needs a context and the bytes it produced, not a served request.
type gateRecorder struct {
	context *gin.Context
	writer  *httptest.ResponseRecorder
}

func newGateContext(t *testing.T) gateRecorder {
	t.Helper()
	writer := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(writer)
	context.Request = httptest.NewRequest(http.MethodPost, "/api/gateway/v2/mailboxes", nil)
	return gateRecorder{context: context, writer: writer}
}

func (g gateRecorder) body() string { return g.writer.Body.String() }

// contains is a substring check, so this file does not import strings for one call.
func contains(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}
