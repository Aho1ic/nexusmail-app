package http

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// Device pairing (§7.2) is served under /api/device/v1 per the device-sync
// contract. The owner mints and manages invites through the same authentication
// the rest of the API uses; redemption is unauthenticated because the client has
// no credential yet, so it is throttled per address and gated solely by the
// one-time pairing secret.

func (s *Server) devicePairEnabled(c *gin.Context) bool {
	if s.gateway.DevicePair == nil {
		fail(c, http.StatusNotFound, "not_found", "device pairing is not enabled", nil)
		return false
	}
	return true
}

type createInviteJSON struct {
	Scopes []string `json:"scopes"`
}

func (s *Server) createDeviceInvite(c *gin.Context) {
	if !s.devicePairEnabled(c) {
		return
	}
	var req createInviteJSON
	// The body is optional: an invite with no scopes grants the conservative
	// default. A present but malformed body is still rejected.
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			fail(c, http.StatusBadRequest, "invalid_request", "request body is not valid JSON", nil)
			return
		}
	}
	invite, err := s.gateway.DevicePair.CreateInvite(c.Request.Context(), req.Scopes)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{
		"invite_id":     invite.InviteID,
		"pairing_code":  invite.PairingCode,
		"qr_payload":    invite.QRPayload,
		"expires_at_ms": invite.ExpiresAt,
	})
}

func (s *Server) revokeDeviceInvite(c *gin.Context) {
	if !s.devicePairEnabled(c) {
		return
	}
	id := c.Param("id")
	if id == "" || len(id) > 128 {
		fail(c, http.StatusBadRequest, "invalid_id", "invite id is required", nil)
		return
	}
	if err := s.gateway.DevicePair.RevokeInvite(c.Request.Context(), id); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

type redeemPairingJSON struct {
	PairingCode     string `json:"pairing_code"`
	DeviceName      string `json:"device_name"`
	DevicePublicKey string `json:"device_public_key"`
}

func (s *Server) redeemDevicePairing(c *gin.Context) {
	if !s.devicePairEnabled(c) {
		return
	}
	// Redemption carries no credential, so brute force against the pairing secret
	// is bounded per address the same way failed logins and API keys are. A valid
	// 256-bit code is unguessable; the throttle covers scripted probing.
	if !s.allowAttempt("devicepair:"+c.ClientIP(), apiKeyRateLimit) {
		fail(c, http.StatusTooManyRequests, "rate_limited", "too many pairing attempts", nil)
		return
	}
	var req redeemPairingJSON
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid_request", "request body is not valid JSON", nil)
		return
	}
	pairing, err := s.gateway.DevicePair.Redeem(c.Request.Context(), req.PairingCode, req.DeviceName, req.DevicePublicKey)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"device_id":           pairing.DeviceID,
		"access_token":        pairing.AccessToken,
		"refresh_token":       pairing.RefreshToken,
		"server_identity_key": pairing.ServerIdentityKey,
	})
}

func (s *Server) listPairedDevices(c *gin.Context) {
	if !s.devicePairEnabled(c) {
		return
	}
	devices, err := s.gateway.DevicePair.ListDevices(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	items := make([]gin.H, 0, len(devices))
	for _, d := range devices {
		items = append(items, gin.H{
			"id":              d.ID,
			"device_name":     d.DeviceName,
			"scopes":          d.Scopes,
			"created_at_ms":   d.CreatedAt,
			"last_seen_at_ms": d.LastSeenAt,
		})
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "server_time_ms": time.Now().UnixMilli()})
}

func (s *Server) revokePairedDevice(c *gin.Context) {
	if !s.devicePairEnabled(c) {
		return
	}
	id := c.Param("id")
	if id == "" || len(id) > 128 {
		fail(c, http.StatusBadRequest, "invalid_id", "device id is required", nil)
		return
	}
	if err := s.gateway.DevicePair.RevokeDevice(c.Request.Context(), id); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
