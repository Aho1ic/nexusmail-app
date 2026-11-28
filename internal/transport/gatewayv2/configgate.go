package gatewayv2

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/ports"
)

// The stale-configuration refusal at the point of allocation (§17.3, §13.5).
//
// §13.5's rule is "陈旧配置/签名无效应保守拒绝新分配", and the two halves are separate failures that need separate
// refusals:
//
//   - a version whose **signature does not verify** is refused unconditionally. The node is holding a document it
//     cannot attribute, and §13.5 puts that in the same clause as a stale one.
//   - a version **behind the one in force** is refused too, but only when the node can establish what is in force.
//     A `Standing` that reports "unknown" means it cannot, and refusing everything on that basis would take a
//     deployment whose control plane is unreachable and stop it admitting mail — turning a configuration feature
//     into a data-plane outage.
//
// It is an exported type rather than a method on `Router` because it is a decision about the deployment rather
// than about a handler: the create path consults it, a test can drive it directly with a gin context, and an
// integration test can arm the same gate against a real store without building a whole router around it.
//
// The readings deliberately keep going. A node that is behind still serves the mailboxes it already accepted,
// under the policy snapshot they were admitted with: §17.3 asks for a refusal of *new* allocation, and dropping
// accepted resources would delete other people's mail to enforce a configuration change. That is why this is a
// check at the point of allocation rather than middleware — a middleware would apply it to reads as well.
type ConfigGate struct {
	// State is this node's record of the configuration version it verified and applied.
	State ports.ConfigApplier
	// Kind is which configuration this node follows, e.g. "routes". Empty means "routes".
	Kind string
	// Verify checks a stored version's signature. It is required whenever State is set: a node that
	// could not verify would be refusing on the strength of a document it never checked, and the gate
	// would be reporting a version number rather than a verified one.
	Verify func(version int64, body []byte, signature string) bool
	// Standing reports the version in force at the control plane, so the node can tell "behind" from
	// "current" without asking on every request. A nil value means the node cannot establish what is
	// current, and a stale configuration is then not refused.
	Standing func() (int64, bool)
}

// Enabled reports whether this node follows a published configuration.
func (g ConfigGate) Enabled() bool { return g.State != nil }

// Refuse writes a refusal and answers true when a create must not proceed.
//
// The caller writes nothing on false, so a gate that is not armed costs one nil check on the allocation path.
func (g ConfigGate) Refuse(c *gin.Context) bool {
	if !g.Enabled() {
		return false
	}
	kind := g.Kind
	if kind == "" {
		kind = "routes"
	}
	applied, err := g.State.AppliedConfig(c.Request.Context(), kind)
	if err != nil {
		if errors.Is(err, ports.ErrNotFound) {
			// Nothing applied. That is not "stale": a node that has just started and not yet polled has no
			// configuration to be behind, and refusing creates meanwhile would make every restart an outage.
			// It does become a refusal as soon as the node holds a version, which is when being behind means
			// something.
			return false
		}
		// A store that cannot answer is a fault rather than a configuration state. Refusing on it would turn a
		// database problem into a refusal to admit mail, and the create's own store access will fail with a
		// better error if the fault is real.
		return false
	}
	if g.Verify == nil || !g.Verify(applied.Version, applied.Body, applied.Signature) {
		// A stored version whose signature does not verify — a tampered store, or a rotated signing secret.
		// §13.5 refuses new allocation on an invalid signature, and the node must not fall back to assuming it
		// is fine: it is running a document it cannot attribute.
		fail(c, http.StatusConflict, "config_unverified",
			"the configuration this node is running cannot be verified, so new mailboxes are refused")
		return true
	}
	if g.Standing == nil {
		return false
	}
	current, known := g.Standing()
	if !known || applied.Version >= current {
		return false
	}
	// Behind the version in force. The envelope names both, because the operator's action is to let the node
	// catch up and a bare "conflict" would send them looking at the request instead. `details` is where the v2
	// envelope's extra fields live, so the shape a client already parses is unchanged.
	c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": gin.H{
		"code":       "config_stale",
		"message":    "this node is running a superseded configuration, so new mailboxes are refused",
		"request_id": c.GetString("request_id"),
		"details": gin.H{
			"node_version":     applied.Version,
			"in_force_version": current,
		},
	}})
	return true
}
