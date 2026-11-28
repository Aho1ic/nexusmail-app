package gatewayv2

import (
	"nexusmail/internal/ports"
	"nexusmail/internal/service/tempmail"
)

// OwnerEventSink is the owner-scoped publish the ingress delivers through.
//
// The receiver used to take a ports.Publisher — a whole-instance broadcast by signature — and
// wrap it in an OwnerPublisher whose Owner field was empty, because the receiver only learns the
// mailbox owner once the commit has returned. OwnerPublisher.Publish then dropped every event
// (fail-closed, correctly), so the live post-commit broadcast was dead code and a client saw a
// delivered message only on the dispatcher's next sweep.
//
// The seam is therefore the owner-scoped sink itself, and the receiver supplies the owner from
// the mailbox it just committed. It is the same one-method interface the outbox worker uses
// (tempmail.OwnerEventSink), aliased here so callers of this package do not need to import the
// service package for a type they already construct. Naming a one-method owner-aware interface
// means a composition mistake cannot wire the ingress to a broadcaster at all.
type OwnerEventSink = tempmail.OwnerEventSink

var _ OwnerEventSink = (*OwnedHub)(nil)

// publishToOwner is the single place the ingress and service paths should call to
// announce a change. It refuses an empty owner rather than broadcasting, because a
// missing owner at this seam is how a cross-tenant leak would start.
func publishToOwner(sink OwnerEventSink, owner string, event ports.Event) {
	if sink == nil || owner == "" {
		return
	}
	sink.PublishOwned(owner, event)
}
