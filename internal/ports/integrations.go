package ports

import (
	"context"

	"nexusmail/internal/domain"
)

// SignInCodeRepo keeps the second step of signing in to the web page.
type SignInCodeRepo interface {
	// SignInCode answers ErrNotFound while it is off.
	SignInCode(context.Context) (domain.SignInCode, error)
	// SetSignInCode turns it on with these recovery codes, and ends every web session but keepSession: they were opened
	// without a code.
	SetSignInCode(ctx context.Context, code domain.SignInCode, recovery [][]byte, keepSession []byte) error
	// SpendSignInCounter takes a code's step, and reports false when it or a later one was taken before.
	SpendSignInCounter(ctx context.Context, counter int64) (bool, error)
	// SpendRecoveryCode takes a recovery code, and reports false when there is none such.
	SpendRecoveryCode(ctx context.Context, hash []byte) (bool, error)
	// DeleteSignInCode turns it off, and reports whether it was on.
	DeleteSignInCode(context.Context) (bool, error)
}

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
