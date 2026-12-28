package internalapi

// The official AI quota: the AI relay (cmd/ai) asks the control plane, which owns accounts, plans and the usage
// ledger, whether an account may make one more AI request, and reports what the request cost afterwards.
//
// What crosses here is who, which feature and how much — never the text of the request or the answer. The relay
// authenticates with its own key and audience, so a gateway or watcher credential is refused, and the relay's
// credential is accepted for these paths only.

// AIAudience is the audience of the relay's credentials.
const AIAudience = "control-ai"

// ScopeAIQuota lets the relay reserve, settle and release quota and read usage.
const ScopeAIQuota = "ai.quota"

// Paths the control plane mounts for the relay. Declared here so both sides agree on them.
const (
	AIReservePath    = "/internal/v1/ai/reserve"
	AISettlePath     = "/internal/v1/ai/settle"
	AIReleasePath    = "/internal/v1/ai/release"
	AIUsagePath      = "/internal/v1/ai/usage"
	AIRouteSpendPath = "/internal/v1/ai/route-spend"
)

// AI features a plan can open. A request names one, and a plan lists the ones it includes.
const (
	AIFeatureTranslate = "translate"
	AIFeatureAssistant = "assistant"
)

// KnownAIFeature reports whether a feature is one the platform implements.
func KnownAIFeature(feature string) bool {
	return feature == AIFeatureTranslate || feature == AIFeatureAssistant
}

// Error codes the control plane answers on the AI paths; the relay passes the first three to the app.
const (
	AIQuotaExceededCode  = "quota_exceeded"
	AIFeatureNotInPlan   = "feature_not_in_plan"
	AIUserGoneCode       = "user_gone"
	AIReservationUnknown = "reservation_unknown"
)

// How a request ended, as the relay reports it and the ledger keeps it.
const (
	// AIOutcomeSuccess: the app got an answer.
	AIOutcomeSuccess = "success"
	// AIOutcomeClientGone: the app hung up before the answer. Once a provider had taken a call the unit is settled, so
	// hanging up and asking again cannot run up a bill the allowance never sees; before that it is released.
	AIOutcomeClientGone = "client_gone"
	// AIOutcomeUpstreamExhausted: no route could answer.
	AIOutcomeUpstreamExhausted = "upstream_exhausted"
)

// AIReserveRequest asks for one unit of an account's daily AI allowance.
type AIReserveRequest struct {
	UserID  string `json:"user_id"`
	Feature string `json:"feature"`
}

// AIQuota is an account's allowance for the day, after the call that returned it.
type AIQuota struct {
	Day       string `json:"day"`
	Used      int    `json:"used"`
	Limit     int    `json:"limit"`
	ResetAtMs int64  `json:"reset_at_ms"`
	// Features the account's plan includes, so the app can show what it may use.
	Features []string `json:"features"`
}

// AIReserveResponse names the reservation to settle or release, and the quota with it counted.
type AIReserveResponse struct {
	ReservationID string  `json:"reservation_id"`
	Quota         AIQuota `json:"quota"`
}

// AIRouteUsage is what one upstream route served for a request. Cost is in millionths of a US dollar.
type AIRouteUsage struct {
	Route        string `json:"route"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	CostMicros   int64  `json:"cost_micros"`
}

// AISettleRequest charges a request's unit and records what it used. A request whose batches moved to another route
// after a failure used more than one, and each route's budget counts its own share.
type AISettleRequest struct {
	ReservationID string         `json:"reservation_id"`
	Usage         []AIRouteUsage `json:"usage"`
	LatencyMs     int64          `json:"latency_ms"`
	// Outcome is AIOutcomeSuccess, which leaving it out means too, or AIOutcomeClientGone.
	Outcome string `json:"outcome,omitempty"`
}

// AISettleResponse reports the spend of each route the request used in the month its reservation was made, so
// the relay keeps to budgets. Month is that UTC month ("2006-01"): a request reserved before a month ended can
// settle after it, and its spend belongs to the month before.
type AISettleResponse struct {
	Month                 string           `json:"month"`
	RouteMonthSpendMicros map[string]int64 `json:"route_month_spend_micros"`
}

// AIReleaseRequest gives a reservation back: the request failed. The control plane counts the ones with a Usage, and past
// a daily number of them each takes a unit all the same.
type AIReleaseRequest struct {
	ReservationID string `json:"reservation_id"`
	// Outcome is why, for the dashboard: "upstream_failure", "upstream_exhausted", "invalid_answer", or "client_gone"
	// for an app that left before any provider had taken a call.
	Outcome string `json:"outcome"`
	// Usage is what the failed calls cost all the same. It goes to the routes' budgets.
	// Refused with AIOutcomeClientGone, which is settled once it has cost something.
	Usage []AIRouteUsage `json:"usage,omitempty"`
}

// AIUsageRequest asks for an account's allowance without reserving any.
type AIUsageRequest struct {
	UserID string `json:"user_id"`
}

// AIRouteSpendResponse is each route's spend this month, read by the relay when it starts.
type AIRouteSpendResponse struct {
	Month string           `json:"month"`
	Spend map[string]int64 `json:"spend_micros"`
}
