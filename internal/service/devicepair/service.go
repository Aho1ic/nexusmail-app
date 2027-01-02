// Package devicepair implements self-hosted node ↔ native client pairing (§7.2).
//
// The owner mints a one-time invite from an already-authenticated session; a
// client redeems it with its own public key and receives a short-lived access
// token plus a rotating refresh token, each limited to a closed scope set that
// never includes node administration. The instance master API key is never part
// of this flow, and only hashes of the pairing secret and the tokens are stored.
package devicepair

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

const (
	inviteTTL        = 5 * time.Minute
	accessTokenTTL   = 15 * time.Minute
	refreshTokenTTL  = 30 * 24 * time.Hour
	maxDeviceNameLen = 128
	maxPublicKeyLen  = 1024
	secretBytes      = 32 // 256-bit pairing secret (§7.2.1)
	tokenBytes       = 32
	idBytes          = 16
	apiMajor         = 1
	qrVersion        = 1
)

// grantableScopes is the closed set a device may ever receive through pairing.
// Node administration — domain, policy, share and device management — is
// deliberately absent: §7.2.4 requires those to be approved separately, so no
// invite can grant them however it is crafted.
var grantableScopes = map[string]struct{}{
	"a.read":          {},
	"a.write":         {},
	"a.send":          {},
	"b.read":          {},
	"b.create":        {},
	"sync.ciphertext": {},
}

// defaultScopes is what an invite created without an explicit list grants: read
// across both faces plus ciphertext sync, and nothing that mutates a mailbox. A
// client that needs write/send/create must be given an invite that asks for it.
var defaultScopes = []string{"a.read", "b.read", "sync.ciphertext"}

// Sealer is the subset of the crypto box the service needs to protect the node
// identity private key at rest.
type Sealer interface {
	Seal([]byte) ([]byte, error)
	Open([]byte) ([]byte, error)
}

// Service orchestrates invites, redemption, token lifecycle and the node
// identity. All persistence and atomicity live behind ports.DevicePairRepo.
type Service struct {
	repo   ports.DevicePairRepo
	box    Sealer
	origin string
	instID string
	now    func() int64
}

// New builds the service. origin is the node's public HTTPS URL embedded in the
// QR payload; instanceID identifies this node to a scanning client.
func New(repo ports.DevicePairRepo, box Sealer, origin, instanceID string) *Service {
	return &Service{
		repo:   repo,
		box:    box,
		origin: strings.TrimRight(origin, "/"),
		instID: instanceID,
		now:    func() int64 { return time.Now().UnixMilli() },
	}
}

// Invite is the owner-facing result of minting a pairing invitation. PairingCode
// and QRPayload are shown once and never persisted in the clear.
type Invite struct {
	InviteID    string
	PairingCode string
	QRPayload   string
	ExpiresAt   int64
}

// CreateInvite mints a one-time invite granting canonicalised scopes (or the
// conservative default when none are requested).
func (s *Service) CreateInvite(ctx context.Context, scopes []string) (Invite, error) {
	canon, err := canonicalScopes(scopes)
	if err != nil {
		return Invite{}, err
	}
	secret, err := randText(secretBytes)
	if err != nil {
		return Invite{}, err
	}
	id, err := randText(idBytes)
	if err != nil {
		return Invite{}, err
	}
	now := s.now()
	inv := domain.DeviceInvite{
		ID:         id,
		SecretHash: hashText(secret),
		Scopes:     strings.Join(canon, " "),
		CreatedAt:  now,
		ExpiresAt:  now + inviteTTL.Milliseconds(),
	}
	if err := s.repo.CreateDeviceInvite(ctx, inv); err != nil {
		return Invite{}, err
	}
	qr, err := s.qrPayload(id, secret, canon)
	if err != nil {
		return Invite{}, err
	}
	return Invite{InviteID: id, PairingCode: secret, QRPayload: qr, ExpiresAt: inv.ExpiresAt}, nil
}

// qrPayload serialises the discovery material a client needs to confirm and
// redeem. It carries the origin, instance id, protocol major, invite id, the
// pairing secret and the requested scopes — never the master API key, a mailbox
// credential or an owner cookie (§7.2.2).
func (s *Service) qrPayload(inviteID, pairingCode string, scopes []string) (string, error) {
	b, err := json.Marshal(map[string]any{
		"v":            qrVersion,
		"origin":       s.origin,
		"instance_id":  s.instID,
		"api_major":    apiMajor,
		"invite_id":    inviteID,
		"pairing_code": pairingCode,
		"scopes":       scopes,
	})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Pairing is the client-facing result of redeeming an invite or refreshing.
type Pairing struct {
	DeviceID          string
	AccessToken       string
	RefreshToken      string
	ServerIdentityKey string // base64 of the node's Ed25519 public key
	Scopes            []string
	AccessExpiresAt   int64
	RefreshExpiresAt  int64
}

// Redeem spends an invite and establishes device credentials. The invite is
// consumed atomically; an expired, replayed or revoked code fails before any
// device row is written.
func (s *Service) Redeem(ctx context.Context, pairingCode, deviceName, devicePublicKey string) (Pairing, error) {
	name := strings.TrimSpace(deviceName)
	if name == "" || len(name) > maxDeviceNameLen || !utf8.ValidString(name) {
		return Pairing{}, ports.Invalidf("device_name is required and must be at most %d bytes", maxDeviceNameLen)
	}
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(devicePublicKey))
	if err != nil || len(pub) == 0 || len(pub) > maxPublicKeyLen {
		return Pairing{}, ports.Invalidf("device_public_key must be non-empty base64 of at most %d bytes", maxPublicKeyLen)
	}
	code := strings.TrimSpace(pairingCode)
	if code == "" {
		return Pairing{}, ports.Invalidf("pairing_code is required")
	}
	now := s.now()
	inv, err := s.repo.ConsumeDeviceInvite(ctx, hashText(code), now)
	if err != nil {
		return Pairing{}, err
	}
	identity, err := s.ensureIdentity(ctx)
	if err != nil {
		return Pairing{}, err
	}
	deviceID, err := randText(idBytes)
	if err != nil {
		return Pairing{}, err
	}
	access, err := randText(tokenBytes)
	if err != nil {
		return Pairing{}, err
	}
	refresh, err := randText(tokenBytes)
	if err != nil {
		return Pairing{}, err
	}
	device := domain.PairedDevice{
		ID:               deviceID,
		DeviceName:       name,
		PublicKey:        pub,
		Scopes:           inv.Scopes,
		CreatedAt:        now,
		LastSeenAt:       now,
		RefreshTokenHash: hashText(refresh),
		RefreshExpiresAt: now + refreshTokenTTL.Milliseconds(),
		RefreshRotatedAt: now,
	}
	if err := s.repo.CreatePairedDevice(ctx, device); err != nil {
		return Pairing{}, err
	}
	if err := s.repo.InsertDeviceAccessToken(ctx, domain.DeviceAccessToken{
		TokenHash: hashText(access),
		DeviceID:  deviceID,
		Scopes:    inv.Scopes,
		IssuedAt:  now,
		ExpiresAt: now + accessTokenTTL.Milliseconds(),
	}); err != nil {
		return Pairing{}, err
	}
	return Pairing{
		DeviceID:          deviceID,
		AccessToken:       access,
		RefreshToken:      refresh,
		ServerIdentityKey: base64.StdEncoding.EncodeToString(identity.PublicKey),
		Scopes:            splitScopes(inv.Scopes),
		AccessExpiresAt:   now + accessTokenTTL.Milliseconds(),
		RefreshExpiresAt:  device.RefreshExpiresAt,
	}, nil
}

// Refresh rotates a device's refresh token and issues a new access token. A
// replayed refresh token fails because the rotation is conditioned on the old
// hash still matching, which it no longer does after the first rotation.
func (s *Service) Refresh(ctx context.Context, refreshToken string) (Pairing, error) {
	token := strings.TrimSpace(refreshToken)
	if token == "" {
		return Pairing{}, ports.Invalidf("refresh_token is required")
	}
	now := s.now()
	device, err := s.repo.DeviceByRefreshHash(ctx, hashText(token), now)
	if err != nil {
		return Pairing{}, err
	}
	newRefresh, err := randText(tokenBytes)
	if err != nil {
		return Pairing{}, err
	}
	newExpiry := now + refreshTokenTTL.Milliseconds()
	if err := s.repo.RotateDeviceRefresh(ctx, device.ID, hashText(token), hashText(newRefresh), now, newExpiry); err != nil {
		return Pairing{}, err
	}
	access, err := randText(tokenBytes)
	if err != nil {
		return Pairing{}, err
	}
	if err := s.repo.InsertDeviceAccessToken(ctx, domain.DeviceAccessToken{
		TokenHash: hashText(access),
		DeviceID:  device.ID,
		Scopes:    device.Scopes,
		IssuedAt:  now,
		ExpiresAt: now + accessTokenTTL.Milliseconds(),
	}); err != nil {
		return Pairing{}, err
	}
	identity, err := s.ensureIdentity(ctx)
	if err != nil {
		return Pairing{}, err
	}
	return Pairing{
		DeviceID:          device.ID,
		AccessToken:       access,
		RefreshToken:      newRefresh,
		ServerIdentityKey: base64.StdEncoding.EncodeToString(identity.PublicKey),
		Scopes:            splitScopes(device.Scopes),
		AccessExpiresAt:   now + accessTokenTTL.Milliseconds(),
		RefreshExpiresAt:  newExpiry,
	}, nil
}

// Principal is an authenticated device and the scopes its token carries.
type Principal struct {
	DeviceID string
	Scopes   []string
}

// Has reports whether the principal holds a scope.
func (p Principal) Has(scope string) bool {
	for _, s := range p.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// Authenticate resolves an access token to a principal, failing closed on an
// unknown, expired or revoked token. Last activity is recorded best-effort.
func (s *Service) Authenticate(ctx context.Context, accessToken string) (Principal, error) {
	token := strings.TrimSpace(accessToken)
	if token == "" {
		return Principal{}, ports.Invalidf("access token is required")
	}
	tok, err := s.repo.LookupDeviceAccessToken(ctx, hashText(token), s.now())
	if err != nil {
		return Principal{}, err
	}
	_ = s.repo.TouchDevice(ctx, tok.DeviceID, s.now())
	return Principal{DeviceID: tok.DeviceID, Scopes: splitScopes(tok.Scopes)}, nil
}

// DeviceView is the owner-facing summary of a paired device.
type DeviceView struct {
	ID         string
	DeviceName string
	Scopes     []string
	CreatedAt  int64
	LastSeenAt int64
}

// ListDevices returns the active devices for the owner's device-management view.
func (s *Service) ListDevices(ctx context.Context) ([]DeviceView, error) {
	devices, err := s.repo.ListPairedDevices(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]DeviceView, 0, len(devices))
	for _, d := range devices {
		views = append(views, DeviceView{
			ID:         d.ID,
			DeviceName: d.DeviceName,
			Scopes:     splitScopes(d.Scopes),
			CreatedAt:  d.CreatedAt,
			LastSeenAt: d.LastSeenAt,
		})
	}
	return views, nil
}

// RevokeInvite withdraws an invite nobody has used, such as one whose code was shown to the wrong person. A device that was
// paired with it already stays: RevokeDevice is for that.
func (s *Service) RevokeInvite(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ports.Invalidf("invite id is required")
	}
	return s.repo.RevokeDeviceInvite(ctx, id, s.now())
}

// RevokeDevice removes a device: its access tokens are deleted and its refresh
// token is cleared, so neither survives the call. Other devices are untouched.
func (s *Service) RevokeDevice(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ports.Invalidf("device id is required")
	}
	return s.repo.RevokeDevice(ctx, id, s.now())
}

// ensureIdentity returns the node identity, generating and persisting one on
// first use. The private key is sealed under the master key before storage.
func (s *Service) ensureIdentity(ctx context.Context) (domain.NodeIdentity, error) {
	identity, err := s.repo.GetNodeIdentity(ctx)
	if err == nil {
		return identity, nil
	}
	if !errors.Is(err, ports.ErrNotFound) {
		return domain.NodeIdentity{}, err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return domain.NodeIdentity{}, err
	}
	sealed, err := s.box.Seal(priv)
	if err != nil {
		return domain.NodeIdentity{}, err
	}
	if err := s.repo.CreateNodeIdentity(ctx, domain.NodeIdentity{
		PublicKey:            pub,
		PrivateKeyCiphertext: sealed,
		CreatedAt:            s.now(),
	}); err != nil {
		return domain.NodeIdentity{}, err
	}
	// Re-read rather than trust the local candidate: CreateNodeIdentity ignores a
	// write when a concurrent bootstrap already won, so the stored identity may be
	// the other goroutine's, and every client must pin the same key.
	return s.repo.GetNodeIdentity(ctx)
}

// canonicalScopes validates, de-duplicates and sorts a requested scope list,
// rejecting anything outside the grantable set. An empty request yields the
// conservative default.
func canonicalScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return append([]string(nil), defaultScopes...), nil
	}
	seen := make(map[string]struct{}, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, raw := range scopes {
		scope := strings.TrimSpace(raw)
		if _, ok := grantableScopes[scope]; !ok {
			return nil, ports.Invalidf("scope %q cannot be granted to a paired device", scope)
		}
		if _, dup := seen[scope]; dup {
			continue
		}
		seen[scope] = struct{}{}
		out = append(out, scope)
	}
	sort.Strings(out)
	return out, nil
}

func splitScopes(joined string) []string {
	if strings.TrimSpace(joined) == "" {
		return nil
	}
	return strings.Fields(joined)
}

func randText(size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func hashText(value string) []byte {
	digest := sha256.Sum256([]byte(value))
	return digest[:]
}
