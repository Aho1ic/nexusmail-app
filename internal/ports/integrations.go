package ports

import (
	"context"

	"nexusmail/internal/domain"
)

// PushTargetRepo persists the destinations of new-mail notifications.
type PushTargetRepo interface {
	ListPushTargets(context.Context) ([]domain.PushTarget, error)
	GetPushTarget(context.Context, string) (domain.PushTarget, error)
	CreatePushTarget(context.Context, domain.PushTarget) error
	// UpdatePushTarget replaces every editable column and bumps the revision.
	UpdatePushTarget(context.Context, domain.PushTarget) (domain.PushTarget, error)
	DeletePushTarget(context.Context, string) error
	// RecordPushDelivery writes one delivery's outcome against the revision it was sent with: an empty errText
	// resets the failure count, a non-empty one adds to it and pauses the target at pauseAfter. It reports whether
	// this outcome paused the target. An edit since the delivery started makes it a no-op.
	RecordPushDelivery(ctx context.Context, id string, revision int64, errText string, at int64, pauseAfter int) (bool, error)
}

// APITokenRepo persists personal API tokens by their hash.
type APITokenRepo interface {
	CreateAPIToken(context.Context, domain.APIToken) error
	ListAPITokens(context.Context) ([]domain.APIToken, error)
	GetAPITokenByHash(context.Context, []byte) (domain.APIToken, error)
	DeleteAPIToken(context.Context, string) error
	TouchAPIToken(context.Context, string, int64) error
}
