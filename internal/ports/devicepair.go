package ports

import (
	"context"

	"nexusmail/internal/domain"
)

// DevicePairRepo persists pairing invites, paired devices, their short-lived
// access tokens and the node identity. The atomicity the pairing service relies
// on lives here, not in the service: ConsumeDeviceInvite must flip an invite to
// consumed in the same statement that selects it, so two redemptions of one code
// cannot both succeed, and RotateDeviceRefresh must condition on the presented
// hash so a replayed refresh token cannot rotate twice.
type DevicePairRepo interface {
	// GetNodeIdentity returns the singleton node identity or ErrNotFound when it
	// has not been created yet.
	GetNodeIdentity(ctx context.Context) (domain.NodeIdentity, error)
	// CreateNodeIdentity stores the identity only if none exists; a concurrent
	// winner is left untouched (INSERT OR IGNORE semantics).
	CreateNodeIdentity(ctx context.Context, identity domain.NodeIdentity) error

	CreateDeviceInvite(ctx context.Context, invite domain.DeviceInvite) error
	// ConsumeDeviceInvite atomically spends an unconsumed, unrevoked, unexpired
	// invite identified by its secret hash and returns it. Any other state —
	// absent, expired, already consumed or revoked — is reported as ErrNotFound so
	// the caller cannot distinguish which, and a code is spendable exactly once.
	ConsumeDeviceInvite(ctx context.Context, secretHash []byte, now int64) (domain.DeviceInvite, error)

	// RevokeDeviceInvite withdraws an invite nobody has used. ErrNotFound when there is none to withdraw: it does not
	// exist, was used, has expired or was withdrawn already.
	RevokeDeviceInvite(ctx context.Context, id string, now int64) error

	CreatePairedDevice(ctx context.Context, device domain.PairedDevice) error
	// ListPairedDevices returns active (non-revoked) devices, oldest first.
	ListPairedDevices(ctx context.Context) ([]domain.PairedDevice, error)
	// RevokeDevice marks a device revoked, clears its refresh hash and deletes its
	// access tokens. ErrNotFound when the device does not exist.
	RevokeDevice(ctx context.Context, id string, now int64) error

	InsertDeviceAccessToken(ctx context.Context, token domain.DeviceAccessToken) error
	// LookupDeviceAccessToken returns an unexpired token whose device is not
	// revoked, or ErrNotFound.
	LookupDeviceAccessToken(ctx context.Context, tokenHash []byte, now int64) (domain.DeviceAccessToken, error)
	// DeviceByRefreshHash returns a non-revoked device whose refresh token matches
	// and has not expired, or ErrNotFound.
	DeviceByRefreshHash(ctx context.Context, refreshHash []byte, now int64) (domain.PairedDevice, error)
	// RotateDeviceRefresh swaps the refresh hash only when the presented old hash
	// still matches a non-revoked device; a replayed token finds nothing and gets
	// ErrConflict.
	RotateDeviceRefresh(ctx context.Context, deviceID string, oldHash, newHash []byte, now, newExpiry int64) error
	// TouchDevice records last activity; best-effort, never a request's gate.
	TouchDevice(ctx context.Context, id string, now int64) error
}
