package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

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
	actions, _, _ := tempmail.SplitWebhookHeaderSecrets(p.ActionsJSON)
	return policyResponseJSON{
		ID:               p.ID,
		Name:             p.Name,
		Enabled:          p.Enabled,
		Position:         p.Position,
		ConditionMode:    p.ConditionMode,
		ConditionsJSON:   json.RawMessage(p.ConditionsJSON),
		ActionsJSON:      json.RawMessage(actions),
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

// validConditions refuses conditions the engine could not evaluate and ones left without a value.
func validConditions(c *gin.Context, raw json.RawMessage) bool {
	var conditions []tempmail.PolicyCondition
	if err := json.Unmarshal(raw, &conditions); err != nil {
		fail(c, http.StatusBadRequest, "policy_invalid", "conditions_json must be a list of conditions", nil)
		return false
	}
	for index, condition := range conditions {
		if condition.Blank() {
			fail(c, http.StatusBadRequest, "policy_invalid", fmt.Sprintf("condition %d has no value to match", index+1), nil)
			return false
		}
	}
	return true
}

// secureWebhooks refuses a webhook that would send mail in the clear to a public address; see PlainHTTPWebhook.
func (s *Server) secureWebhooks(c *gin.Context, actions json.RawMessage, stored string) bool {
	host := tempmail.PlainHTTPWebhook(c.Request.Context(), string(actions), stored, s.cfg.PolicyAllowPrivateTargets)
	if host == "" {
		return true
	}
	fail(c, http.StatusBadRequest, "webhook_url_insecure",
		"a webhook to a public address must use https; plain http to a local address needs NEXUSMAIL_POLICY_ALLOW_PRIVATE_TARGETS", gin.H{"host": host})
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

	conds := "[]"
	if len(req.ConditionsJSON) > 0 {
		if !validConditions(c, req.ConditionsJSON) {
			return
		}
		conds = string(req.ConditionsJSON)
	}
	acts := "[]"
	if len(req.ActionsJSON) > 0 {
		if !s.secureWebhooks(c, req.ActionsJSON, "") {
			return
		}
		acts = string(req.ActionsJSON)
	}
	acts, sealedSecrets, ok := s.sealPolicySecrets(c, nil, acts, req.Secrets)
	if !ok {
		return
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
		if !validConditions(c, req.ConditionsJSON) {
			return
		}
		existing.ConditionsJSON = string(req.ConditionsJSON)
	}
	if len(req.ActionsJSON) > 0 {
		if !s.secureWebhooks(c, req.ActionsJSON, existing.ActionsJSON) {
			return
		}
		existing.ActionsJSON = string(req.ActionsJSON)
	}
	if req.StopOnMatch != nil {
		existing.StopOnMatch = *req.StopOnMatch
	}

	// Neither the actions nor the secrets changed (a rename, a toggle): the stored actions and ciphertext stay
	// byte for byte, and are not even opened (review round 3, S11).
	if len(req.ActionsJSON) > 0 || len(req.Secrets) > 0 {
		acts, sealed, ok := s.sealPolicySecrets(c, existing.SecretsCiphertext, existing.ActionsJSON, req.Secrets)
		if !ok {
			return
		}
		existing.ActionsJSON = acts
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

// sealPolicySecrets returns the actions JSON to store and the sealed secrets to
// store with it. Secret header values found inline in actions are moved into the
// sealed map (an inline value is the newest the client sent), the submitted
// secrets are applied with PATCH semantics, and header values whose header is no
// longer a secret header of its action are dropped. ok is false when a response
// has been written.
//
// Without a box (no gateway master key) nothing can be sealed: a request that
// carries a secret is refused rather than storing it in plaintext.
func (s *Server) sealPolicySecrets(c *gin.Context, stored []byte, actions string, incoming map[string]any) (string, []byte, bool) {
	sanitized, inline, changed := tempmail.SplitWebhookHeaderSecrets(actions)
	if s.gateway.Box == nil {
		if changed || len(incoming) > 0 {
			writeError(c, ports.Unavailablef("policy secrets need the master key"))
			return "", nil, false
		}
		return actions, stored, true
	}
	secrets, err := tempmail.OpenPolicySecretsForUpdate(s.gateway.Box, stored)
	if err != nil {
		failUnreadableSecrets(c)
		return "", nil, false
	}
	for actionID, values := range inline {
		if secrets[actionID] == nil {
			secrets[actionID] = map[string]string{}
		}
		for key, value := range values {
			secrets[actionID][key] = value
		}
	}
	applySecretPatch(secrets, incoming)
	tempmail.PruneHeaderSecrets(secrets, sanitized)
	sealed, err := tempmail.SealPolicySecrets(s.gateway.Box, secrets)
	if err != nil {
		writeError(c, err)
		return "", nil, false
	}
	return sanitized, sealed, true
}

// failUnreadableSecrets answers a write that would have sealed over secrets this deployment cannot open. Nothing
// is changed: the stored ciphertext may open again once the right master key is configured, and replacing it
// with only what the request carried would lose the rest for good. A policy whose key is truly gone is deleted
// and created again.
func failUnreadableSecrets(c *gin.Context) {
	fail(c, http.StatusConflict, "policy_secrets_unreadable",
		"the policy's stored secrets cannot be opened with this deployment's key; nothing was changed", nil)
}

// mergeSealedSecrets applies PATCH semantics to the sealed secrets blob: keys
// omitted from the submission keep their stored value, an explicit empty string
// clears that key (spec 6.6, the same contract OAuth clients use). Replacing the
// whole map with a partial submission would permanently destroy secrets the
// client can never read back.
func mergeSealedSecrets(box *cryptobox.Box, stored []byte, incoming map[string]any) ([]byte, error) {
	merged, err := tempmail.OpenPolicySecretsForUpdate(box, stored)
	if err != nil {
		return nil, err
	}
	applySecretPatch(merged, incoming)
	plain, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	return box.Seal(plain)
}

// applySecretPatch merges a submitted secrets map into merged. Per action:
// webhook_secret and bot_token are strings; header_secrets is an object of
// header name -> value, stored under tempmail.HeaderSecretKey. An empty string
// clears that one key; omitted keys are kept. Values of any other shape are
// ignored, as before.
func applySecretPatch(merged map[string]map[string]string, incoming map[string]any) {
	for actionID, raw := range incoming {
		rawJSON, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(rawJSON, &fields); err != nil {
			continue
		}
		values := map[string]string{}
		for key, field := range fields {
			if key == "header_secrets" {
				var headers map[string]string
				if err := json.Unmarshal(field, &headers); err != nil {
					continue
				}
				for name, value := range headers {
					if strings.TrimSpace(name) != "" {
						values[tempmail.HeaderSecretKey(name)] = value
					}
				}
				continue
			}
			var value string
			if err := json.Unmarshal(field, &value); err != nil {
				continue
			}
			values[key] = value
		}
		if merged[actionID] == nil {
			merged[actionID] = map[string]string{}
		}
		for key, value := range values {
			if value == "" {
				delete(merged[actionID], key)
			} else {
				merged[actionID][key] = value
			}
		}
		if len(merged[actionID]) == 0 {
			delete(merged, actionID)
		}
	}
}
