package http

import (
	"net/http"
	"strconv"
	"time"

	"nexusmail/internal/ports"
	"nexusmail/internal/service/tempmail"

	"github.com/gin-gonic/gin"
)

func (s *Server) listGatewayShares(c *gin.Context) {
	if s.gateway.ShareRepo == nil {
		c.JSON(http.StatusOK, []any{})
		return
	}

	shares, err := s.gateway.ShareRepo.ListPublicShares(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}
	if shares == nil {
		c.JSON(http.StatusOK, []any{})
		return
	}
	c.JSON(http.StatusOK, shares)
}

type createShareJSON struct {
	Kind     string `json:"kind"`
	TargetID int64  `json:"target_id"`
	TTLHours *int   `json:"ttl_hours"`
}

func (s *Server) createGatewayShare(c *gin.Context) {
	if s.gateway.ShareService == nil {
		writeError(c, ports.Unavailablef("share service unavailable"))
		return
	}

	var req createShareJSON
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "invalid request body", nil)
		return
	}

	res, err := s.gateway.ShareService.CreateShare(c.Request.Context(), tempmail.CreateShareInput{
		Kind:     req.Kind,
		TargetID: req.TargetID,
		TTLHours: req.TTLHours,
	})
	if err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"share":     res.Share,
		"share_url": res.ShareURL,
	})
}

type patchShareJSON struct {
	TTLHours *int `json:"ttl_hours"`
}

func (s *Server) patchGatewayShare(c *gin.Context) {
	if s.gateway.ShareRepo == nil {
		writeError(c, ports.NotFoundf("share_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "id must be a positive integer", nil)
		return
	}

	var req patchShareJSON
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "invalid request body", nil)
		return
	}

	var newExp *int64
	if req.TTLHours != nil && *req.TTLHours > 0 {
		exp := timeNow().UnixMilli() + int64(*req.TTLHours)*3600*1000
		newExp = &exp
	}

	if err := s.gateway.ShareRepo.UpdatePublicShareExpiry(c.Request.Context(), id, newExp); err != nil {
		writeError(c, err)
		return
	}
	// OpenAPI answers with the updated PublicShare, so the client can show the new
	// expiry without refetching every share.
	share, err := tempmail.FindShare(c.Request.Context(), s.gateway.ShareRepo, id)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, share)
}

func (s *Server) deleteGatewayShare(c *gin.Context) {
	if s.gateway.ShareRepo == nil {
		writeError(c, ports.NotFoundf("share_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "id must be a positive integer", nil)
		return
	}

	if err := s.gateway.ShareRepo.DeletePublicShare(c.Request.Context(), id); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) rotateGatewayShare(c *gin.Context) {
	if s.gateway.ShareService == nil {
		writeError(c, ports.NotFoundf("share_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "id must be a positive integer", nil)
		return
	}

	res, err := s.gateway.ShareService.RotateShare(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"share":     res.Share,
		"share_url": res.ShareURL,
	})
}

func timeNow() time.Time {
	return time.Now()
}
