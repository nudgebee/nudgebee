package recommendation

import "nudgebee/services/internal/database/models"

type TroubleshootingRecommendationApplyRequest struct {
	AccountId      string         `json:"account_id" mapstructure:"account_id" validate:"required"`
	EventId        string         `json:"event_id" mapstructure:"event_id" validate:"required"`
	Data           any            `json:"data" mapstructure:"data"`
	Provider       string         `json:"provider" mapstructure:"provider"`
	ProviderConfig map[string]any `json:"provider_config" mapstructure:"provider_config"`
}
type TroubleshootingRecommendationApplyResponse struct {
	Data       []any                           `json:"data" mapstructure:"data"`
	Resolution models.RecommendationResolution `json:"resolution" mapstructure:"resolution"`
	Status     models.RecommendationStatus     `json:"status" mapstructure:"status"`
}

type RecommendationApplyRequest struct {
	AccountId        string                                      `json:"account_id" mapstructure:"account_id" validate:"required"`
	RecommendationId string                                      `json:"recommendation_id" mapstructure:"recommendation_id" validate:"required"`
	Data             any                                         `json:"data" mapstructure:"data"`
	Provider         string                                      `json:"provider" mapstructure:"provider"`
	ProviderConfig   map[string]any                              `json:"provider_config" mapstructure:"provider_config"`
	ResolverType     models.RecommendationResolutionResolverType `json:"resolver_type" mapstructure:"resolver_type"`
	ResolverId       string                                      `json:"resolver_id" mapstructure:"resolver_id"`
	// RefreshOpenPRChangePct maps a resource dimension ("cpu", "memory") to the
	// percentage change that makes an already-open pull request's values stale
	// enough to rewrite in place rather than leave alone (#34959).
	//
	// Set by a scheduled auto optimize from its own trigger threshold, so there is
	// one number a user reasons about. Absent — every other caller, including a
	// person clicking "Raise PR" — means the open pull request is left untouched,
	// which is the pre-existing behaviour.
	RefreshOpenPRChangePct map[string]float64 `json:"refresh_open_pr_change_pct" mapstructure:"refresh_open_pr_change_pct"`
}

type RecommendationApplyResponse struct {
	Data       []any                           `json:"data" mapstructure:"data"`
	Resolution models.RecommendationResolution `json:"resolution" mapstructure:"resolution"`
	Status     models.RecommendationStatus     `json:"status" mapstructure:"status"`
	// PRAction says what actually happened to the pull request behind Resolution,
	// so a caller can tell "this run changed something" from "this run was handed
	// back a pull request that was already open".
	//
	// Without it the two are indistinguishable — both return a resolution id — and
	// a scheduled auto optimize re-reporting the same open PRs every hour looks
	// exactly like one raising fresh ones. Empty for non-PR resolutions, and from
	// an older api-server, which reads as "not unchanged" and so preserves the
	// previous behaviour.
	PRAction PRAction `json:"pr_action,omitempty" mapstructure:"pr_action"`
}

// PRAction is what an apply did to the pull request behind a recommendation.
type PRAction string

const (
	// PRActionCreated — this apply raised a new pull request.
	PRActionCreated PRAction = "created"
	// PRActionRefreshed — a pull request was already open and this apply rewrote
	// it with values that had moved (#34959).
	PRActionRefreshed PRAction = "refreshed"
	// PRActionUnchanged — a pull request was already open and this apply left it
	// exactly as it was.
	PRActionUnchanged PRAction = "unchanged"
)

type GenerateRecommendationRequest struct {
	AccountId []string `json:"account_id" mapstructure:"account_id" validate:"required"`
}

type GenerateRecommendationResponse struct {
}

type RecommendationScanImageRequest struct {
	AccountId string `json:"account_id" mapstructure:"account_id" validate:"required"`
	Namespace string `json:"namespace" mapstructure:"namespace" validate:"required"`
	Workload  string `json:"workload" mapstructure:"workload" validate:"required"`
}

type ImageCandidateScanRequest struct {
	AccountId     string `json:"account_id" mapstructure:"account_id" validate:"required"`
	Namespace     string `json:"namespace" mapstructure:"namespace" validate:"required"`
	Workload      string `json:"workload" mapstructure:"workload" validate:"required"`
	Image         string `json:"image" mapstructure:"image" validate:"required"`
	BaselineImage string `json:"baseline_image" mapstructure:"baseline_image"`
}

type RecommendationJobCreateRequest struct {
	AccountId string `json:"account_id" mapstructure:"account_id" validate:"required"`
	JobName   string `json:"job_name" mapstructure:"job_name" validate:"required"`
}

// VerticalRightsizingExecuteRequest asks for a rightsizing scan of one namespace, or of
// named workloads in it. Unlike krr_scan it never covers a whole account.
type VerticalRightsizingExecuteRequest struct {
	AccountId             string   `json:"account_id" mapstructure:"account_id" validate:"required,uuid"`
	Namespace             string   `json:"namespace" mapstructure:"namespace" validate:"required"`
	ResourceNames         []string `json:"resource_names,omitempty" mapstructure:"resource_names"`
	PersistRecommendation bool     `json:"persist_recommendation" mapstructure:"persist_recommendation"`
	BatchByNamespace      bool     `json:"batch_by_namespace" mapstructure:"batch_by_namespace"`
}

type RecommendationJobCreateResponse struct {
	Data []any `json:"data" mapstructure:"data"`
}

type RetryRecommendationResolutionRequest struct {
	ResolutionId string `json:"resolution_id" mapstructure:"resolution_id" validate:"required"`
	AccountId    string `json:"account_id" mapstructure:"account_id" validate:"required"`
}

type RetryRecommendationResolutionResponse struct {
	Resolution models.RecommendationResolution `json:"resolution" mapstructure:"resolution"`
	Status     string                          `json:"status" mapstructure:"status"`
	Message    string                          `json:"message" mapstructure:"message"`
}
