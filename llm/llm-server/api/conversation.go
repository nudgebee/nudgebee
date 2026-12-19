package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"nudgebee/llm/attachments"
	"nudgebee/llm/knowledge"
	llmruntime "nudgebee/llm/llms/runtime"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/analytics"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

type ConversationGetApiRequest struct {
	ConversationId string `json:"conversation_id"`
	SessionId      string `json:"session_id"`
	AccountId      string `json:"account_id" mapstructure:"required" validate:"required"`
}

type ConversationListApiRequest struct {
	AccountId string                  `json:"account_id" mapstructure:"required" validate:"required"`
	UserId    string                  `json:"user_id"`
	Limit     int                     `json:"limit"`
	Offset    int                     `json:"offset"`
	Title     string                  `json:"title"`
	Source    core.ConversationSource `json:"source"`
}

type ConversationModelListApiRequest struct {
	AccountId string `json:"account_id" mapstructure:"required" validate:"required"`
}

// ModelPricingListApiRequest carries nothing: prices are tenant-scoped and the
// tenant comes from the security context. There is deliberately no account —
// a price applies to every account in the tenant, so scoping the read to one
// would only invite the idea that it could differ between them.
type ModelPricingListApiRequest struct{}

// EvalTestedModelsListApiRequest asks for the eval-tested models one config
// row can use: its provider, its AWS region (Bedrock only) and whether the row
// is the decision slot.
type EvalTestedModelsListApiRequest struct {
	Provider string `json:"provider"`
	Region   string `json:"region"`
	Decision bool   `json:"decision"`
}

// ModelPricingUpsertApiRequest carries the rates a tenant is setting. There is
// deliberately no tenant_id field: taking it from the request body would let a
// caller write another tenant's prices.
type ModelPricingUpsertApiRequest struct {
	Prices []llmruntime.ModelPriceInput `json:"prices"`
}

// The tenant is never taken from the request — it comes from the security
// context, so a caller cannot delete another tenant's override by naming it.
type ModelPricingDeleteApiRequest struct {
	ProviderName string `json:"provider_name"`
	ModelName    string `json:"model_name"`
}

// AiCostReportScheduleUpsertApiRequest carries the UTC hour (0-23) a tenant
// wants their AI Cost Daily Report dispatched at.
type AiCostReportScheduleUpsertApiRequest struct {
	SendHourUTC int `json:"send_hour_utc"`
}

type ConversationReferenceListApiRequest struct {
	AccountId      string `json:"account_id" mapstructure:"required" validate:"required"`
	ConversationId string `json:"conversation_id"`
	MessageId      string `json:"message_id"`
	// MessageIds batches multiple message ids into one call (e.g. the frontend's
	// per-conversation batch fetch). Takes precedence over MessageId when both are set;
	// MessageId stays for existing single-message callers.
	MessageIds []string `json:"message_ids"`
	AgentId    string   `json:"agent_id"`
	Limit      int      `json:"limit"`
}

func handleConversationApis(r *gin.Engine, tracer trace.Tracer, meter metric.Meter) {
	groupV2 := r.Group("/v1/conversations")

	// What the knowledge base did for one message: which documents were found,
	// which one was used, and in the reader's words why the rest were not.
	groupV2.POST("/ai_list_knowledge_activity", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_list_knowledge_activity")

		requestMap := make(map[string]any)
		if err := c.ShouldBindJSON(&requestMap); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return
		}
		var actionRequest ActionRequest
		if err := common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return
		}

		type knowledgeActivityRequest struct {
			AccountId      string   `json:"account_id" mapstructure:"required" validate:"required"`
			ConversationId string   `json:"conversation_id" mapstructure:"required" validate:"required"`
			MessageIds     []string `json:"message_ids" mapstructure:"required" validate:"required"`
		}
		payload := actionRequest.Input
		if payload["request"] != nil {
			payload, _ = payload["request"].(map[string]any)
		}
		if payload == nil {
			payload = requestMap
		}
		var request knowledgeActivityRequest
		if err := common.DecodeMapToStruct(payload, &request); err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return
		}
		// Authenticate before validating the payload, as every sibling action
		// does: reporting "these fields are required" to a caller we have not
		// authenticated tells them which payloads are well-formed.
		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(401, BuildApiResponse(nil, []error{err}))
			return
		}
		if request.AccountId == "" || request.ConversationId == "" || len(request.MessageIds) == 0 {
			c.JSON(400, BuildApiResponse(nil, []error{
				errors.New("api: account_id, conversation_id and message_ids are required"),
			}))
			return
		}
		// Every id reaches Postgres as a uuid. A malformed one raises "invalid
		// input syntax for type uuid" there, which surfaces as a 500 and a noisy
		// error log for what is a caller mistake.
		if _, err := uuid.Parse(request.ConversationId); err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{errors.New("api: conversation_id is not a valid id")}))
			return
		}
		for _, id := range request.MessageIds {
			if _, err := uuid.Parse(id); err != nil {
				c.JSON(400, BuildApiResponse(nil, []error{errors.New("api: message_ids contains an invalid id")}))
				return
			}
		}
		if !agentContext.GetSecurityContext().CanReadAccountData(request.AccountId, "ai_conversations") {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		// A hidden conversation answers as one with no activity.
		visible, err := core.ConversationVisibleTo(agentContext.GetSecurityContext(), request.ConversationId)
		if err != nil {
			agentContext.GetLogger().Error("knowledge activity: visibility check failed", "error", err,
				"conversation_id", request.ConversationId)
			c.JSON(500, BuildApiResponse(nil, []error{errConversationVisibilityCheck}))
			return
		}
		if !visible {
			c.JSON(200, BuildApiResponse(map[string]knowledge.KnowledgeActivity{}, nil))
			return
		}
		activity, err := knowledge.GetKnowledgeActivity(agentContext, request.AccountId, request.ConversationId, request.MessageIds)
		if err != nil {
			agentContext.GetLogger().Error("knowledge activity: lookup failed", "error", err,
				"conversation_id", request.ConversationId)
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(200, BuildApiResponse(activity, nil))
	})

	// Get model configuration for a conversation
	groupV2.POST("/ai_get_model_config", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_get_model_config")

		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		type ModelConfigRequest struct {
			AccountId      string `json:"account_id" mapstructure:"required" validate:"required"`
			ConversationId string `json:"conversation_id,omitempty"`
		}

		var request ModelConfigRequest
		actionRequestPayload := actionRequest.Input
		if actionRequestPayload["request"] != nil {
			actionRequestPayload = actionRequestPayload["request"].(map[string]any)
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}

		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(401, BuildApiResponse(nil, []error{err}))
			return
		}

		if !agentContext.GetSecurityContext().CanReadAccountData(request.AccountId, "ai_models") {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		logger := agentContext.GetLogger()

		// Get default model (from existing hierarchy)
		defaultProvider := llmruntime.GetLLMProvider(agentContext, request.AccountId, "", false, "")
		defaultModel := llmruntime.GetLLMModelName(agentContext, request.AccountId, defaultProvider, "", false, "")

		response := map[string]any{
			"default": map[string]string{
				"provider": defaultProvider,
				"model":    defaultModel,
			},
			"is_custom": false,
		}

		// If conversation provided, check if it has a custom model set.
		// Blanket mode (provider+model) reported as is_custom=true with a
		// scalar pick; per-tier mode reported as is_custom=true with a map
		// of picks under "tier_overrides". Both modes are mutually exclusive
		// at the conversation row level.
		if request.ConversationId != "" {
			// The overrides below are read by conversation id alone, so the
			// conversation must belong to the account checked above.
			conversation, err := core.GetConversationDao().GetConversation(request.ConversationId)
			if err != nil || conversation.AccountID.String() != request.AccountId {
				c.JSON(404, BuildApiResponse(nil, []error{common.Error{Message: "api: conversation not found"}}))
				return
			}
			if refuseHiddenConversation(c, agentContext.GetSecurityContext(), request.ConversationId) {
				return
			}
			convProvider, convModel, tierOverrides, pinnedSource, err := core.GetConversationOverride(request.ConversationId)
			if err == nil && convProvider != "" && convModel != "" {
				response["current"] = map[string]string{
					"provider": convProvider,
					"model":    convModel,
				}
				response["is_custom"] = true
			} else if err == nil && tierOverrides.HasAny() {
				response["tier_overrides"] = tierOverrides.Picks
				response["is_custom"] = true
				response["current"] = response["default"]
			} else {
				// No custom model, current = default
				response["current"] = response["default"]
			}

			// A pinned config source is orthogonal to the provider/model override
			// above — a conversation can carry either, both, or neither — so it's
			// reported separately. The client matches it against the
			// ai_list_models rows to recover the slot's display name.
			if err == nil && pinnedSource != "" {
				response["config_source"] = pinnedSource
				response["is_custom"] = true
			}

			// Per-conversation composer picks the client shows back on reopen;
			// the server keeps applying them on later turns either way.
			if prevConfig, ok := core.LatestMessageConfig(agentContext, request.ConversationId); ok && prevConfig.InvestigationDepth != "" {
				response["extra_request_config"] = map[string]string{"investigation_depth": prevConfig.InvestigationDepth}
			}
		} else {
			// No conversation, current = default
			response["current"] = response["default"]
		}

		logger.Info("api: model config retrieved",
			"conversation_id", request.ConversationId,
			"is_custom", response["is_custom"],
			"config_source", response["config_source"])

		c.JSON(200, BuildApiResponse(response, nil))
	})

	// bindPricingRequest folds the action-envelope decoding the RPC handlers all
	// repeat — unwrap input.request, decode into the typed request, then build
	// the security context — so the two pricing handlers below read as their
	// authorization and their query, not as 30 lines of boilerplate each.
	//
	// Returns ok=false having already written the response, so callers just
	// return.
	bindPricingRequest := func(c *gin.Context, tracer trace.Tracer, meter metric.Meter, request any) (*security.RequestContext, bool) {
		requestMap := make(map[string]any)
		if err := c.ShouldBindJSON(&requestMap); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return nil, false
		}
		var actionRequest ActionRequest
		if err := common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return nil, false
		}
		payload := actionRequest.Input
		if payload["request"] != nil {
			payload, _ = payload["request"].(map[string]any)
		}
		if payload == nil {
			payload = requestMap
		}
		if err := common.DecodeMapToStruct(payload, request); err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return nil, false
		}
		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(401, BuildApiResponse(nil, []error{err}))
			return nil, false
		}
		return agentContext, true
	}

	// Tenant-supplied model pricing (V843). Both handlers scope authorization
	// to the account the UI is showing, but read the tenant from the security
	// context — a tenant_id in the payload would let a caller price another
	// tenant's models.
	groupV2.POST("/ai_list_model_pricing", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_list_model_pricing")
		var request ModelPricingListApiRequest
		agentContext, ok := bindPricingRequest(c, tracer, meter, &request)
		if !ok {
			return
		}
		sc := agentContext.GetSecurityContext()
		// Rates are reference data — seeing what a model costs is not privileged
		// within a tenant, and account admins already read cost dashboards built
		// from these numbers. Account roles are included to match the grant in
		// actions.yaml; without them those users reach this handler and get a 403
		// on a tab they can see. A tenant-wide ai_models Read or Write grant also
		// reads them. Writing rates stays tenant_admin (or ai_models:Write) only.
		if !sc.IsTenantAdmin() && !sc.IsTenantReadAdmin() && !sc.IsAccountAdmin() && !sc.IsAccountReadAdmin() &&
			!sc.IsSuperAdmin() && !sc.IsSuperAdminReadonly() && !sc.HasTenantWideGrant(moduleAiModels, "Read", "Write") {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		dbManager, err := common.GetDatabaseManager(common.Metastore)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		prices, err := llmruntime.ListModelPricing(dbManager, sc.GetTenantId())
		if err != nil {
			agentContext.GetLogger().Error("api: error listing model pricing", "error", err)
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(200, BuildApiResponse(map[string]any{"prices": prices}, nil))
	})

	groupV2.POST("/ai_list_eval_tested_models", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_list_eval_tested_models")
		var request EvalTestedModelsListApiRequest
		agentContext, ok := bindPricingRequest(c, tracer, meter, &request)
		if !ok {
			return
		}
		// Same audience as ai_list_model_pricing: the people who configure LLMs.
		if agentContext == nil {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}
		sc := agentContext.GetSecurityContext()
		if sc == nil || (!sc.IsTenantAdmin() && !sc.IsTenantReadAdmin() && !sc.IsAccountAdmin() && !sc.IsAccountReadAdmin() &&
			!sc.IsSuperAdmin() && !sc.IsSuperAdminReadonly()) {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}
		if strings.TrimSpace(request.Provider) == "" {
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: "api: provider is required"}}))
			return
		}
		models, err := llmruntime.ListEvalTestedModels(request.Provider, request.Region, request.Decision, time.Now())
		if err != nil {
			agentContext.GetLogger().Error("api: error listing eval-tested models", "error", err)
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(200, BuildApiResponse(map[string]any{"models": models}, nil))
	})

	groupV2.POST("/ai_upsert_model_pricing", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_upsert_model_pricing")
		var request ModelPricingUpsertApiRequest
		agentContext, ok := bindPricingRequest(c, tracer, meter, &request)
		if !ok {
			return
		}
		// A price change applies to every account in the tenant and rewrites
		// what all of them are billed at, so it is a tenant-admin action (or a
		// tenant-wide ai_models:Write grant) — account-level write access, and
		// an account-scoped grant, are not enough.
		if !canChangeModelPricing(agentContext.GetSecurityContext()) {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New("model pricing can only be changed by a tenant admin")}))
			return
		}

		dbManager, err := common.GetDatabaseManager(common.Metastore)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		sc := agentContext.GetSecurityContext()
		if err := llmruntime.UpsertModelPricing(dbManager, sc.GetTenantId(), sc.GetUserId(), request.Prices); err != nil {
			agentContext.GetLogger().Error("api: error saving model pricing", "error", err)
			// Validation failures are the caller's fault, so report them as 400
			// with the message intact rather than a blanket 500.
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(200, BuildApiResponse(map[string]any{"saved": len(request.Prices)}, nil))
	})

	groupV2.POST("/ai_delete_model_pricing", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_delete_model_pricing")
		var request ModelPricingDeleteApiRequest
		agentContext, ok := bindPricingRequest(c, tracer, meter, &request)
		if !ok {
			return
		}
		// Removing an override changes what every account in the tenant is
		// billed at, exactly as setting one does, so it carries the same gate.
		if !canChangeModelPricing(agentContext.GetSecurityContext()) {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New("model pricing can only be changed by a tenant admin")}))
			return
		}

		dbManager, err := common.GetDatabaseManager(common.Metastore)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		sc := agentContext.GetSecurityContext()
		removed, err := llmruntime.DeleteModelPricing(dbManager, sc.GetTenantId(), request.ProviderName, request.ModelName)
		if err != nil {
			agentContext.GetLogger().Error("api: error deleting model pricing", "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(200, BuildApiResponse(map[string]any{"removed": removed}, nil))
	})

	// AI Cost Daily Report per-tenant send hour (UTC-only).
	groupV2.POST("/ai_get_cost_report_schedule", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_get_cost_report_schedule")
		var request struct{}
		agentContext, ok := bindPricingRequest(c, tracer, meter, &request)
		if !ok {
			return
		}
		sc := agentContext.GetSecurityContext()
		// Read-only — seeing the configured hour is not privileged within a
		// tenant, matching the read gate on ai_list_model_pricing; a tenant-wide
		// ai_misc Read or Write grant reads it too.
		if !sc.IsTenantAdmin() && !sc.IsTenantReadAdmin() && !sc.IsSuperAdmin() && !sc.IsSuperAdminReadonly() &&
			!sc.HasTenantWideGrant(moduleAiMisc, "Read", "Write") {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		dbManager, err := common.GetDatabaseManager(common.Metastore)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		sendHourUTC, err := analytics.GetAiCostReportSchedule(dbManager, sc.GetTenantId())
		if err != nil {
			agentContext.GetLogger().Error("api: error reading cost report schedule", "error", err)
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(200, BuildApiResponse(map[string]any{"send_hour_utc": sendHourUTC}, nil))
	})

	groupV2.POST("/ai_upsert_cost_report_schedule", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_upsert_cost_report_schedule")
		var request AiCostReportScheduleUpsertApiRequest
		agentContext, ok := bindPricingRequest(c, tracer, meter, &request)
		if !ok {
			return
		}
		// The report is published once per tenant (every account in it), so
		// changing when it arrives is a tenant-admin action, same gate as
		// model pricing — plus super admins, since the read handler below
		// already grants them visibility and the frontend gear is shown to
		// both roles. A tenant-wide ai_misc:Write grant may change it too.
		sc := agentContext.GetSecurityContext()
		if !sc.IsTenantAdmin() && !sc.IsSuperAdmin() && !sc.HasTenantWideGrant(moduleAiMisc, "Write") {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New("cost report schedule can only be changed by a tenant admin")}))
			return
		}

		dbManager, err := common.GetDatabaseManager(common.Metastore)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		if err := analytics.UpsertAiCostReportSchedule(dbManager, sc.GetTenantId(), sc.GetUserId(), request.SendHourUTC); err != nil {
			agentContext.GetLogger().Error("api: error saving cost report schedule", "error", err)
			// Validation failures (out-of-range hour) are the caller's fault —
			// 400 with the message intact, not a blanket 500.
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(200, BuildApiResponse(map[string]any{"send_hour_utc": request.SendHourUTC}, nil))
	})

	// ai_list_tenant_models lists the models a config saved with no accounts may
	// use as an existing-model fallback: the tenant's tenant-wide integrations and
	// its tenant default. Tenant admins, the same users who can save such a
	// config, and a tenant-wide ai_models Read or Write grant.
	groupV2.POST("/ai_list_tenant_models", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_list_tenant_models")
		var actionRequest ActionRequest
		if err := c.ShouldBindJSON(&actionRequest); err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return
		}
		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(401, BuildApiResponse(nil, []error{err}))
			return
		}
		sc := agentContext.GetSecurityContext()
		if !sc.IsTenantAdmin() && !sc.IsSuperAdmin() && !sc.HasTenantWideGrant(moduleAiModels, "Read", "Write") {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}
		models, err := llmruntime.GetTenantWideConfiguredModels(sc.GetTenantId())
		if err != nil {
			agentContext.GetLogger().Error("api: error listing tenant models", "error", err)
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(200, BuildApiResponse(map[string]any{"models": models}, nil))
	})

	groupV2.POST("/ai_list_models", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_list_models")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		var request ConversationModelListApiRequest
		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		actionRequestPayload := actionRequest.Input
		if actionRequestPayload["request"] != nil {
			actionRequestPayload = actionRequestPayload["request"].(map[string]any)
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(401, BuildApiResponse(nil, []error{err}))
			return
		}

		if !agentContext.GetSecurityContext().CanReadAccountData(request.AccountId, "ai_models") {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		logger := agentContext.GetLogger()

		// Get all configured models (ENV + DB, global + agent-specific)
		models, err := llmruntime.GetAllConfiguredModels(request.AccountId)
		if err != nil {
			logger.Error("api: error listing models", "error", err)
			c.JSON(500, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		// Get the default model (first in resolution order)
		defaultProvider := llmruntime.GetLLMProvider(agentContext, request.AccountId, "", false, "")
		defaultModel := llmruntime.GetLLMModelName(agentContext, request.AccountId, defaultProvider, "", false, "")

		// Build response. image_support advertises the server's image limits
		// so the UI can enforce them client-side instead of guessing. Image
		// support itself is always on — "enabled" is kept for API
		// compatibility with clients already reading it.
		response := map[string]any{
			// models: flat one-row-per-(slot, model) list. Kept for the
			// workflow node picker, which only reads provider/model.
			"models": models,
			// credentials: the same information collapsed into unique
			// destinations, each with the models reachable through it. Only the
			// server can compute this — endpoints and api keys are never
			// serialized — so clients must not attempt their own grouping.
			"credentials": llmruntime.BuildCredentialsFrom(request.AccountId, models),
			"default": map[string]string{
				"provider": defaultProvider,
				"model":    defaultModel,
			},
			"queue_support": map[string]any{
				"enabled":      config.Config.QueuedMessagesEnabled,
				"max_messages": config.Config.MaxQueuedMessagesPerConversation,
			},
			"image_support": map[string]any{
				"enabled":            true,
				"max_per_message":    attachments.GetImageMaxPerMessage(),
				"max_size_mb":        attachments.GetImageMaxSizeMB(),
				"allowed_mime_types": attachments.GetAllowedImageMIMETypes(),
			},
		}

		c.JSON(200, BuildApiResponse(response, nil))
	})

	groupV2.POST("/ai_get_conversations", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_get_conversations")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		var request ConversationGetApiRequest
		actionRequestPayload := actionRequest.Input
		if actionRequestPayload["request"] != nil {
			actionRequestPayload = actionRequestPayload["request"].(map[string]any)
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(401, BuildApiResponse(nil, []error{err}))
			return
		}

		if !agentContext.GetSecurityContext().CanReadAccountData(request.AccountId, "ai_conversations") {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		if request.ConversationId == "" && request.SessionId == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: conversationId or sessionId is required",
				},
			}))
			return
		}

		var conversation *core.ConversationWithMessages

		logger := slog.Default()
		if request.ConversationId != "" {
			logger = logger.With("conversation_id", request.ConversationId)
		} else {
			logger = logger.With("session_id", request.SessionId)
		}

		// Re-initialize context with resolution cache and rebuild agentContext
		ctx := context.WithValue(c.Request.Context(), llmruntime.ContextKeyLLMResolution, llmruntime.NewLLMResolutionCache())
		agentContext, err = BuildContextFromPayload(ctx, c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}
		c.Request = c.Request.WithContext(agentContext.GetContext())

		logger = agentContext.GetLogger()
		if request.ConversationId != "" {
			conversation, err = core.GetConversationDao().GetConversationWithMessages(request.ConversationId, request.AccountId)
		} else {
			conversation, err = core.GetConversationDao().GetLatestConversationBySessionIDWithMessages(request.SessionId, request.AccountId)
		}
		if err == nil {
			err = core.RequireConversationVisible(agentContext.GetSecurityContext(), conversation.ID.String())
		}

		if err != nil {
			logger.Error("api: error getting conversation", "error", err)
			statusCode := 400
			if errors.Is(err, core.ErrConversationNotFound) {
				statusCode = 404
			}
			c.JSON(statusCode, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		// Optionally include model configuration info
		var modelConfig *llmruntime.LLMConfigResolution
		if len(conversation.Messages) > 0 {
			// Get agent name from first message, or use default
			agentName := "llm"
			if conversation.Messages[0].AgentName != nil && *conversation.Messages[0].AgentName != "" {
				agentName = *conversation.Messages[0].AgentName
			}

			// Resolve model config for this conversation
			modelConfig, err = llmruntime.ResolveLLMConfig(agentContext, request.AccountId, agentName, conversation.ID.String())
			if err != nil {
				logger.Warn("api: failed to resolve model config for conversation",
					"conversation_id", conversation.ID.String(),
					"error", err)
				// Don't fail the request, just omit model config
				modelConfig = nil
			}
		}

		// Build response with optional model config
		response := map[string]any{
			"conversation": conversation,
		}
		if modelConfig != nil {
			response["model_config"] = modelConfig
		}

		c.JSON(200, BuildApiResponse(response, nil))
	})

	groupV2.POST("/ai_list_conversations", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_list_conversations")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		var request ConversationListApiRequest
		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		actionRequestPayload := actionRequest.Input
		if actionRequestPayload["request"] != nil {
			actionRequestPayload = actionRequestPayload["request"].(map[string]any)
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		logger := slog.Default()

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(401, BuildApiResponse(nil, []error{err}))
			return
		}

		if !agentContext.GetSecurityContext().CanReadAccountData(request.AccountId, "ai_conversations") {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		if request.Limit == 0 {
			request.Limit = 20
		}

		logger = agentContext.GetLogger()

		conversations, err := core.GetConversationDao().ListConversations(request.AccountId, request.UserId, request.Title, string(request.Source), request.Limit, request.Offset, core.ConversationVisibilityFor(agentContext.GetSecurityContext()))
		if err != nil {
			logger.Error("api: error listing conversations", "error", err)
			c.JSON(500, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		c.JSON(200, BuildApiResponse(conversations, nil))
	})

	groupV2.POST("/ai_list_references", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("ai_list_references")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request ConversationReferenceListApiRequest
		actionRequestPayload := actionRequest.Input
		if actionRequestPayload["request"] != nil {
			actionRequestPayload = actionRequestPayload["request"].(map[string]any)
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}

		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(401, BuildApiResponse(nil, []error{err}))
			return
		}

		if !agentContext.GetSecurityContext().CanReadAccountData(request.AccountId, "ai_conversations") {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		logger := agentContext.GetLogger()

		if request.Limit <= 0 || request.Limit > 100 {
			request.Limit = 100
		}

		messageIds := request.MessageIds
		if len(messageIds) == 0 && request.MessageId != "" {
			messageIds = []string{request.MessageId}
		}

		references, err := core.GetConversationDao().ListAgentReferences(request.AccountId, request.ConversationId, messageIds, request.AgentId, request.Limit)
		if err == nil {
			references, err = visibleReferences(agentContext.GetSecurityContext(), references)
		}
		if err != nil {
			logger.Error("api: error listing references", "error", err)
			c.JSON(500, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}

		c.JSON(200, BuildApiResponse(references, nil))
	})
}

// canChangeModelPricing gates setting and removing tenant model-price
// overrides: a tenant admin, or a tenant-wide ai_models:Write grant.
func canChangeModelPricing(sc *security.SecurityContext) bool {
	return sc.IsTenantAdmin() || sc.HasTenantWideGrant(moduleAiModels, "Write")
}
