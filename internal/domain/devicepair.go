package domain

// DeviceInvite is a one-time pairing invitation created by the node owner. Only
// the SHA-256 of its secret is stored, so a database read never recovers the
// pairing code (§7.2.1). An invite is spendable only while ConsumedAt and
// RevokedAt are both zero and ExpiresAt is still in the future.
type DeviceInvite struct {
	ID         string
	SecretHash []byte
	Scopes     string // space-separated canonical scopes granted on redemption
	CreatedAt  int64
	ExpiresAt  int64
	ConsumedAt int64
	RevokedAt  int64
}

// PairedDevice is a client that redeemed an invite. The refresh token is kept as
// a hash and rotated on every use; RevokedAt is set when the owner removes the
// device, at which point its access tokens are deleted and the refresh hash is
// cleared so neither can be used again.
type PairedDevice struct {
	ID               string
	DeviceName       string
	PublicKey        []byte
	Scopes           string
	CreatedAt        int64
	LastSeenAt       int64
	RevokedAt        int64
	RefreshTokenHash []byte
	RefreshExpiresAt int64
	RefreshRotatedAt int64
}

// DeviceAccessToken is a short-lived bearer token bound to one device. The rows
// are the online revocation list §7.2.6 requires: revoking a device deletes its
// rows, so an already-issued access token stops validating before its own TTL.
type DeviceAccessToken struct {
	TokenHash []byte
	DeviceID  string
	Scopes    string
	IssuedAt  int64
	ExpiresAt int64
}

// NodeIdentity is the server's long-lived signing identity, generated once on
// first use. The private key is sealed under the master key; the public key is
// returned to paired clients so they can pin the node across reconnects (§7.3).
type NodeIdentity struct {
	PublicKey            []byte
	PrivateKeyCiphertext []byte
	CreatedAt            int64
}
