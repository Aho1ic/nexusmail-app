package http

import (
	"encoding/json"
	"net/http"
	"strconv"

	"nexusmail/internal/domain"
	"nexusmail/internal/platform/cryptobox"
	"nexusmail/internal/ports"
	"nexusmail/internal/service/tempmail"

	"github.com/gin-gonic/gin"
)

type policyResponseJSON struct {
	ID               int64           `json:"id"`
	Name             string          `json:"name"`
	Enabled          bool            `json:"enabled"`
	Position         int             `json:"position"`
	ConditionMode    string          `json:"condition_mode"`
	ConditionsJSON   json.RawMessage `json:"conditions_json"`
	ActionsJSON      json.RawMessage `json:"actions_json"`
	SecretConfigured bool            `json:"secret_configured"`
	StopOnMatch      bool            `json:"stop_on_match"`
	Revision         int             `json:"revision"`
	LastRunAt        *int64          `json:"last_run_at,omitempty"`
	CreatedAt        int64           `json:"created_at"`
	UpdatedAt        int64           `json:"updated_at"`
}

func formatPolicyResponse(p domain.MailPolicy) policyResponseJSON {
	return policyResponseJSON{
		ID:               p.ID,
		Name:             p.Name,
		Enabled:          p.Enabled,
		Position:         p.Position,
		ConditionMode:    p.ConditionMode,
		ConditionsJSON:   json.RawMessage(p.ConditionsJSON),
		ActionsJSON:      json.RawMessage(p.ActionsJSON),
		SecretConfigured: len(p.SecretsCiphertext) > 0,
		StopOnMatch:      p.StopOnMatch,
		Revision:         p.Revision,
		LastRunAt:        p.LastRunAt,
		CreatedAt:        p.CreatedAt,
		UpdatedAt:        p.UpdatedAt,
	}
}

func (s *Server) listGatewayPolicies(c *gin.Context) {
	if s.gateway.PolicyRepo == nil {
		c.JSON(http.StatusOK, []policyResponseJSON{})
		return
	}

	policies, err := s.gateway.PolicyRepo.ListMailPolicies(c.Request.Context())
	if err != nil {
		writeError(c, err)
		return
	}

	resp := make([]policyResponseJSON, 0, len(policies))
	for _, p := range policies {
		resp = append(resp, formatPolicyResponse(p))
	}
	c.JSON(http.StatusOK, resp)
}

// createPolicyJSON is the create body and, through its pointer fields, the patch
// body: StopOnMatch is a pointer so a PATCH that does not mention it leaves it
// alone. As a plain bool an omitted field read as false, and renaming a policy
// quietly turned "stop after this policy" off.
type createPolicyJSON struct {
	Name           string          `json:"name"`
	Enabled        *bool           `json:"enabled"`
	ConditionMode  string          `json:"condition_mode"`
	ConditionsJSON json.RawMessage `json:"conditions_json"`
	ActionsJSON    json.RawMessage `json:"actions_json"`
	StopOnMatch    *bool           `json:"stop_on_match"`
	Secrets        map[string]any  `json:"secrets"`
}

// validConditionMode accepts the two modes the column's CHECK allows. Anything else
// used to reach the database and come back as a redacted 500.
func validConditionMode(c *gin.Context, mode string) bool {
	if mode == "all" || mode == "any" {
		return true
	}
	fail(c, http.StatusBadRequest, "policy_invalid", "condition_mode must be all or any", nil)
	return false
}

func (s *Server) createGatewayPolicy(c *gin.Context) {
	if s.gateway.PolicyRepo == nil {
		writeError(c, ports.Unavailablef("policy repo unavailable"))
		return
	}

	var req createPolicyJSON
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "invalid request body", nil)
		return
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	// condition_mode is optional in MailPolicyInput; "all" is the column default.
	if req.ConditionMode == "" {
		req.ConditionMode = "all"
	}
	if !validConditionMode(c, req.ConditionMode) {
		return
	}

	var sealedSecrets []byte
	if len(req.Secrets) > 0 && s.gateway.Box != nil {
		plain, _ := json.Marshal(req.Secrets)
		var err error
		sealedSecrets, err = s.gateway.Box.Seal(plain)
		if err != nil {
			writeError(c, err)
			return
		}
	}

	conds := "[]"
	if len(req.ConditionsJSON) > 0 {
		conds = string(req.ConditionsJSON)
	}
	acts := "[]"
	if len(req.ActionsJSON) > 0 {
		acts = string(req.ActionsJSON)
	}

	policy := domain.MailPolicy{
		Name:              req.Name,
		Enabled:           enabled,
		ConditionMode:     req.ConditionMode,
		ConditionsJSON:    conds,
		ActionsJSON:       acts,
		SecretsCiphertext: sealedSecrets,
		StopOnMatch:       req.StopOnMatch != nil && *req.StopOnMatch,
	}

	if err := s.gateway.PolicyRepo.CreateMailPolicy(c.Request.Context(), &policy); err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusCreated, formatPolicyResponse(policy))
}

func (s *Server) getGatewayPolicy(c *gin.Context) {
	if s.gateway.PolicyRepo == nil {
		writeError(c, ports.NotFoundf("policy_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "id must be a positive integer", nil)
		return
	}

	policy, err := s.gateway.PolicyRepo.GetMailPolicy(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, formatPolicyResponse(policy))
}

func (s *Server) patchGatewayPolicy(c *gin.Context) {
	if s.gateway.PolicyRepo == nil {
		writeError(c, ports.NotFoundf("policy_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "id must be a positive integer", nil)
		return
	}

	ifMatchStr := c.GetHeader("If-Match")
	if ifMatchStr == "" {
		fail(c, http.StatusConflict, "revision_conflict", "If-Match header required", nil)
		return
	}

	expectedRev, err := strconv.Atoi(ifMatchStr)
	if err != nil {
		fail(c, http.StatusConflict, "revision_conflict", "Invalid revision in If-Match header", nil)
		return
	}

	var req createPolicyJSON
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "invalid request body", nil)
		return
	}

	existing, err := s.gateway.PolicyRepo.GetMailPolicy(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}

	if req.Name != "" {
		existing.Name = req.Name
	}
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}
	if req.ConditionMode != "" {
		if !validConditionMode(c, req.ConditionMode) {
			return
		}
		existing.ConditionMode = req.ConditionMode
	}
	if len(req.ConditionsJSON) > 0 {
		existing.ConditionsJSON = string(req.ConditionsJSON)
	}
	if len(req.ActionsJSON) > 0 {
		existing.ActionsJSON = string(req.ActionsJSON)
	}
	if req.StopOnMatch != nil {
		existing.StopOnMatch = *req.StopOnMatch
	}

	if len(req.Secrets) > 0 && s.gateway.Box != nil {
		sealed, sealErr := mergeSealedSecrets(s.gateway.Box, existing.SecretsCiphertext, req.Secrets)
		if sealErr != nil {
			writeError(c, sealErr)
			return
		}
		existing.SecretsCiphertext = sealed
	}

	if err := s.gateway.PolicyRepo.UpdateMailPolicy(c.Request.Context(), &existing, expectedRev); err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, formatPolicyResponse(existing))
}

func (s *Server) deleteGatewayPolicy(c *gin.Context) {
	if s.gateway.PolicyRepo == nil {
		writeError(c, ports.NotFoundf("policy_not_found"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "id must be a positive integer", nil)
		return
	}

	if err := s.gateway.PolicyRepo.DeleteMailPolicy(c.Request.Context(), id); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

type reorderJSON struct {
	IDs []int64 `json:"ids"`
}

func (s *Server) reorderGatewayPolicies(c *gin.Context) {
	if s.gateway.PolicyRepo == nil {
		writeError(c, ports.Unavailablef("policy repo unavailable"))
		return
	}

	var req reorderJSON
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "invalid request body", nil)
		return
	}

	if err := s.gateway.PolicyRepo.ReorderMailPolicies(c.Request.Context(), req.IDs); err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

type testPolicyJSON struct {
	MessageID int64 `json:"message_id"`
}

func (s *Server) testGatewayPolicy(c *gin.Context) {
	if s.gateway.PolicyRepo == nil || s.gateway.MessageRepo == nil {
		writeError(c, ports.Unavailablef("service unavailable"))
		return
	}

	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "id must be a positive integer", nil)
		return
	}

	var req testPolicyJSON
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "invalid_input", "invalid request body", nil)
		return
	}

	policy, err := s.gateway.PolicyRepo.GetMailPolicy(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}

	msg, err := s.gateway.MessageRepo.GetTempMessage(c.Request.Context(), req.MessageID)
	if err != nil {
		writeError(c, err)
		return
	}

	var conditions []tempmail.PolicyCondition
	_ = json.Unmarshal([]byte(policy.ConditionsJSON), &conditions)

	matched, results := tempmail.EvaluateConditions(conditions, policy.ConditionMode, msg)
	c.JSON(http.StatusOK, gin.H{
		"matched": matched,
		"results": results,
	})
}

// mergeSealedSecrets applies PATCH semantics to the sealed secrets blob: keys
// omitted from the submission keep their stored value, an explicit empty string
// clears that key (spec 6.6, the same contract OAuth clients use). Replacing the
// whole map with a partial submission would permanently destroy secrets the
// client can never read back.
func mergeSealedSecrets(box *cryptobox.Box, stored []byte, incoming map[string]any) ([]byte, error) {
	merged := map[string]map[string]string{}
	if len(stored) > 0 {
		if plain, err := box.Open(stored); err == nil {
			_ = json.Unmarshal(plain, &merged)
		}
	}
	for actionID, raw := range incoming {
		rawJSON, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var vals map[string]string
		if err := json.Unmarshal(rawJSON, &vals); err != nil {
			continue
		}
		if merged[actionID] == nil {
			merged[actionID] = map[string]string{}
		}
		for key, val := range vals {
			if val == "" {
				delete(merged[actionID], key)
			} else {
				merged[actionID][key] = val
			}
		}
		if len(merged[actionID]) == 0 {
			delete(merged, actionID)
		}
	}
	plain, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	return box.Seal(plain)
}
